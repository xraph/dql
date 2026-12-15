package qhelp

import (
	"encoding/json"
	"strings"
	"unicode"

	"github.com/xraph/dql/dsl"
)

// EvalSimpleCondition evaluates a simple field-op-value WhereClause against row
// with identical semantics across classic post-processing and pipe filters.
func EvalSimpleCondition(w *dsl.WhereClause, row dsl.Row) bool {
	val, exists := row[w.Field]

	switch w.Op {
	case "is_null":
		return !exists || val == nil
	case "is_not_null":
		return exists && val != nil
	}

	if val == nil {
		return false
	}

	switch w.Op {
	case "==":
		return EqualValues(val, w.Value)
	case "!=":
		return !EqualValues(val, w.Value)
	case ">":
		return CompareValues(val, w.Value) > 0
	case "<":
		return CompareValues(val, w.Value) < 0
	case ">=":
		return CompareValues(val, w.Value) >= 0
	case "<=":
		return CompareValues(val, w.Value) <= 0
	case "between":
		arr, ok := dsl.ToSlice(w.Value)
		if !ok || len(arr) != 2 {
			return false
		}
		return CompareValues(val, arr[0]) >= 0 && CompareValues(val, arr[1]) <= 0
	case "like":
		return MatchLike(FormatScalar(val), FormatScalar(w.Value), false)
	case "not_like":
		return !MatchLike(FormatScalar(val), FormatScalar(w.Value), false)
	case "ilike":
		return MatchLike(FormatScalar(val), FormatScalar(w.Value), true)
	case "not_ilike":
		return !MatchLike(FormatScalar(val), FormatScalar(w.Value), true)
	case "starts_with", "istarts_with":
		return strings.HasPrefix(strings.ToLower(FormatScalar(val)), strings.ToLower(FormatScalar(w.Value)))
	case "ends_with", "iends_with":
		return strings.HasSuffix(strings.ToLower(FormatScalar(val)), strings.ToLower(FormatScalar(w.Value)))
	case "contains", "icontains":
		return strings.Contains(strings.ToLower(FormatScalar(val)), strings.ToLower(FormatScalar(w.Value)))
	case "in":
		return ValueIn(val, w.Value)
	case "not_in":
		return !ValueIn(val, w.Value)
	default:
		return false
	}
}

// ValueIn reports whether val equals any element of list.
func ValueIn(val, list any) bool {
	arr, ok := dsl.ToSlice(list)
	if !ok {
		return false
	}
	for _, item := range arr {
		if EqualValues(val, item) {
			return true
		}
	}
	return false
}

// MatchLike implements anchored SQL LIKE / ILIKE matching with '%' (0+ runes),
// '_' (1 rune), and '\' escape handling. Iterative backtracking guarantees O(N*M)
// worst-case time with zero recursion or regexp allocations.
func MatchLike(s, pattern string, foldCase bool) bool {
	sr := []rune(s)
	type patToken struct {
		ch      rune
		anyMany bool // %
		anyOne  bool // _
	}
	pr := []rune(pattern)
	toks := make([]patToken, 0, len(pr))
	for i := 0; i < len(pr); i++ {
		c := pr[i]
		if c == '\\' && i+1 < len(pr) {
			i++
			toks = append(toks, patToken{ch: pr[i]})
			continue
		}
		switch c {
		case '%':
			if len(toks) > 0 && toks[len(toks)-1].anyMany {
				continue // collapse adjacent %
			}
			toks = append(toks, patToken{anyMany: true})
		case '_':
			toks = append(toks, patToken{anyOne: true})
		default:
			toks = append(toks, patToken{ch: c})
		}
	}

	si, pi := 0, 0
	starIdx, matchIdx := -1, 0
	for si < len(sr) {
		if pi < len(toks) && toks[pi].anyMany {
			starIdx = pi
			matchIdx = si
			pi++
			continue
		}
		if pi < len(toks) && (toks[pi].anyOne || runesEqual(sr[si], toks[pi].ch, foldCase)) {
			si++
			pi++
			continue
		}
		if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			si = matchIdx
			continue
		}
		return false
	}
	for pi < len(toks) && toks[pi].anyMany {
		pi++
	}
	return pi == len(toks)
}

func runesEqual(a, b rune, foldCase bool) bool {
	if a == b {
		return true
	}
	if !foldCase {
		return false
	}
	return unicode.ToLower(a) == unicode.ToLower(b)
}

// ResolveQueryParams substitutes $param references in classic WHERE/HAVING and
// inside pipe stage configs (including nested branch/merge/intersect/except sub-pipes).
func ResolveQueryParams(q *dsl.QueryDSL) {
	if q == nil || len(q.Parameters) == 0 {
		return
	}
	if q.Where != nil {
		ResolveWhereParams(q.Where, q.Parameters, 0)
	}
	if q.Having != nil {
		ResolveWhereParams(q.Having, q.Parameters, 0)
	}
	if len(q.Pipe) > 0 {
		resolvePipeStagesParams(q.Pipe, q.Parameters, 0)
	}
}

// ResolveWhereParams recursively replaces $param values inside w.
func ResolveWhereParams(w *dsl.WhereClause, params map[string]any, depth int) {
	if w == nil || depth > MaxWhereDepth {
		return
	}
	if w.Value != nil {
		w.Value = resolveParamValue(w.Value, params)
	}
	for i := range w.And {
		ResolveWhereParams(&w.And[i], params, depth+1)
	}
	for i := range w.Or {
		ResolveWhereParams(&w.Or[i], params, depth+1)
	}
	if w.Not != nil {
		ResolveWhereParams(w.Not, params, depth+1)
	}
}

func resolveParamValue(val any, params map[string]any) any {
	switch v := val.(type) {
	case string:
		if strings.HasPrefix(v, "$") && len(v) > 1 {
			if sub, ok := params[v]; ok {
				return sub
			}
			if sub, ok := params[v[1:]]; ok {
				return sub
			}
		}
		return val
	case []any:
		out := make([]any, len(v))
		for i, elem := range v {
			out[i] = resolveParamValue(elem, params)
		}
		return out
	default:
		return val
	}
}

const maxParamSubPipeDepth = 16

func resolvePipeStagesParams(stages []dsl.PipeStage, params map[string]any, depth int) bool {
	if depth > maxParamSubPipeDepth {
		return false
	}
	anyChanged := false
	for i := range stages {
		if len(stages[i].Config) == 0 {
			continue
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(stages[i].Config, &raw); err != nil {
			continue
		}
		stageChanged := false

		// Embedded "where" on filter, lookup, asofJoin, crossJoin.
		if wBytes, ok := raw["where"]; ok && len(wBytes) > 0 && string(wBytes) != "null" {
			var wc dsl.WhereClause
			if err := json.Unmarshal(wBytes, &wc); err == nil {
				ResolveWhereParams(&wc, params, 0)
				if updated, err := json.Marshal(&wc); err == nil {
					raw["where"] = updated
					stageChanged = true
				}
			}
		}

		// Nested sub-pipes on branch ("then", "else").
		for _, field := range []string{"then", "else"} {
			if subBytes, ok := raw[field]; ok && len(subBytes) > 0 && string(subBytes) != "null" {
				var sub []dsl.PipeStage
				if err := json.Unmarshal(subBytes, &sub); err == nil {
					if resolvePipeStagesParams(sub, params, depth+1) {
						if updated, err := json.Marshal(sub); err == nil {
							raw[field] = updated
							stageChanged = true
						}
					}
				}
			}
		}

		// Nested sub-pipes on merge / intersect ("sources": [{"pipe": [...]}]).
		if srcBytes, ok := raw["sources"]; ok && len(srcBytes) > 0 && string(srcBytes) != "null" {
			var sources []map[string]json.RawMessage
			if err := json.Unmarshal(srcBytes, &sources); err == nil {
				srcChanged := false
				for si := range sources {
					if pBytes, ok := sources[si]["pipe"]; ok {
						var sub []dsl.PipeStage
						if err := json.Unmarshal(pBytes, &sub); err == nil {
							if resolvePipeStagesParams(sub, params, depth+1) {
								if updated, err := json.Marshal(sub); err == nil {
									sources[si]["pipe"] = updated
									srcChanged = true
								}
							}
						}
					}
				}
				if srcChanged {
					if updated, err := json.Marshal(sources); err == nil {
						raw["sources"] = updated
						stageChanged = true
					}
				}
			}
		}

		// Nested sub-pipes on except ("left": {"pipe": [...]}, "right": {"pipe": [...]}).
		for _, side := range []string{"left", "right"} {
			if sideBytes, ok := raw[side]; ok && len(sideBytes) > 0 && string(sideBytes) != "null" {
				var sideObj map[string]json.RawMessage
				if err := json.Unmarshal(sideBytes, &sideObj); err == nil {
					if pBytes, ok := sideObj["pipe"]; ok {
						var sub []dsl.PipeStage
						if err := json.Unmarshal(pBytes, &sub); err == nil {
							if resolvePipeStagesParams(sub, params, depth+1) {
								if updated, err := json.Marshal(sub); err == nil {
									sideObj["pipe"] = updated
									if updatedSide, err := json.Marshal(sideObj); err == nil {
										raw[side] = updatedSide
										stageChanged = true
									}
								}
							}
						}
					}
				}
			}
		}

		if stageChanged {
			if updatedCfg, err := json.Marshal(raw); err == nil {
				stages[i].Config = updatedCfg
				anyChanged = true
			}
		}
	}
	return anyChanged
}
