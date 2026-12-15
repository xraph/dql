package pipe

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"github.com/xraph/dql/dsl"
)

// ParseText converts a textual pipe-mode query into a JSON QueryDSL.
//
// Grammar (informal):
//
//	program  := 'source' IDENT [ '|' stage ]*
//	stage    := where | select | compute | sort | limit | skip
//	          | groupBy | aggregate | distinct | flatten | rename | drop
//	          | tap | callFunction | callApp | pivot | unpivot | nest
//	          | unnestObject | dropNulls | fillNulls | dedupe | sample
//	          | histogram | topPerGroup
//
// Expressions use a backtick-quoted form (`...`) to delimit DTL code so the
// parser can stop scanning at the next top-level '|' without ambiguity.
func ParseText(text string) (*dsl.QueryDSL, error) {
	segments, err := splitTopLevel(text)
	if err != nil {
		return nil, err
	}
	if len(segments) == 0 {
		return nil, fmt.Errorf("textual: empty input")
	}

	q := &dsl.QueryDSL{Mode: "pipe"}

	// First segment must be a `source <ident>`.
	head := strings.TrimSpace(segments[0])
	src, err := parseSource(head)
	if err != nil {
		return nil, err
	}
	q.From = dsl.FromClause{Dataset: src}

	for i := 1; i < len(segments); i++ {
		stage, err := parseStage(strings.TrimSpace(segments[i]))
		if err != nil {
			return nil, fmt.Errorf("stage %d: %w", i, err)
		}
		q.Pipe = append(q.Pipe, stage)
	}
	return q, nil
}

// ParseDiagnostic describes a single parsing problem for one stage.
type ParseDiagnostic struct {
	StageIndex int      `json:"stage"`
	Op         string   `json:"op,omitempty"`
	Message    string   `json:"message"`
	Missing    []string `json:"missing,omitempty"`
}

// ParseResult is what ParseTextLenient returns.
type ParseResult struct {
	Query       *dsl.QueryDSL     `json:"query"`
	Diagnostics []ParseDiagnostic `json:"diagnostics,omitempty"`
}

// ParseTextLenient is like ParseText but never errors on per-stage problems.
func ParseTextLenient(text string) (*ParseResult, error) {
	segments, err := splitTopLevel(text)
	if err != nil {
		return nil, err
	}
	if len(segments) == 0 {
		return nil, fmt.Errorf("textual: empty input")
	}

	q := &dsl.QueryDSL{Mode: "pipe"}
	src, err := parseSource(strings.TrimSpace(segments[0]))
	if err != nil {
		return nil, err
	}
	q.From = dsl.FromClause{Dataset: src}

	out := &ParseResult{Query: q}

	for i := 1; i < len(segments); i++ {
		seg := strings.TrimSpace(segments[i])
		stage, parseErr := parseStage(seg)
		if parseErr == nil {
			q.Pipe = append(q.Pipe, stage)
			continue
		}

		op := firstStageKeyword(seg)
		diag := ParseDiagnostic{
			StageIndex: i - 1,
			Op:         op,
			Message:    parseErr.Error(),
		}

		if op != "" && Known(op) {
			diag.Missing = requiredFields(op)
			placeholder, _ := json.Marshal(map[string]any{"op": op})
			q.Pipe = append(q.Pipe, dsl.PipeStage{Op: op, Config: placeholder})
		}

		out.Diagnostics = append(out.Diagnostics, diag)
	}

	return out, nil
}

func firstStageKeyword(seg string) string {
	tokens := tokenize(seg)
	if len(tokens) == 0 {
		return ""
	}
	first := strings.ToLower(tokens[0].text)
	switch first {
	case "where", "filter":
		return "filter"
	case "select":
		return "project"
	case "groupby", "group_by":
		return "groupBy"
	case "callfunction", "call_function":
		return "callFunction"
	case "callapp", "call_app":
		return "callApp"
	case "unnestobject", "unnest_object":
		return "unnestObject"
	case "dropnulls", "drop_nulls":
		return "dropNulls"
	case "fillnulls", "fill_nulls":
		return "fillNulls"
	case "toppergroup", "top_per_group":
		return "topPerGroup"
	}
	return first
}

func requiredFields(op string) []string {
	for _, m := range Catalog() {
		if m.Name != op {
			continue
		}
		req, ok := m.ConfigSchema["required"].([]string)
		if !ok || len(req) == 0 {
			return nil
		}
		out := make([]string, len(req))
		copy(out, req)
		return out
	}
	return nil
}

// splitTopLevel splits on '|' while respecting "..." strings, `...` raw
// expressions, and balanced (), [], {}.
func splitTopLevel(s string) ([]string, error) {
	var out []string
	var b strings.Builder
	depthParen, depthBracket, depthBrace := 0, 0, 0
	inString := false
	inRaw := false
	escape := false

	for _, r := range s {
		if escape {
			b.WriteRune(r)
			escape = false
			continue
		}
		switch {
		case inString:
			b.WriteRune(r)
			switch r {
			case '\\':
				escape = true
			case '"':
				inString = false
			}
		case inRaw:
			b.WriteRune(r)
			if r == '`' {
				inRaw = false
			}
		default:
			switch r {
			case '"':
				inString = true
				b.WriteRune(r)
			case '`':
				inRaw = true
				b.WriteRune(r)
			case '(':
				depthParen++
				b.WriteRune(r)
			case ')':
				depthParen--
				b.WriteRune(r)
			case '[':
				depthBracket++
				b.WriteRune(r)
			case ']':
				depthBracket--
				b.WriteRune(r)
			case '{':
				depthBrace++
				b.WriteRune(r)
			case '}':
				depthBrace--
				b.WriteRune(r)
			case '|':
				if depthParen == 0 && depthBracket == 0 && depthBrace == 0 {
					out = append(out, b.String())
					b.Reset()
				} else {
					b.WriteRune(r)
				}
			default:
				b.WriteRune(r)
			}
		}
	}
	if inString {
		return nil, fmt.Errorf("textual: unterminated string literal")
	}
	if inRaw {
		return nil, fmt.Errorf("textual: unterminated `expression`")
	}
	if depthParen != 0 || depthBracket != 0 || depthBrace != 0 {
		return nil, fmt.Errorf("textual: unbalanced brackets")
	}
	out = append(out, b.String())
	return out, nil
}

func parseSource(seg string) (string, error) {
	tokens := tokenize(seg)
	if len(tokens) < 2 || strings.ToLower(tokens[0].text) != "source" {
		return "", fmt.Errorf("textual: query must start with `source <dataset>`")
	}
	if tokens[1].kind != tokIdent && tokens[1].kind != tokString {
		return "", fmt.Errorf("textual: source expects a dataset name")
	}
	return tokens[1].value(), nil
}

func parseStage(seg string) (dsl.PipeStage, error) {
	tokens := tokenize(seg)
	if len(tokens) == 0 {
		return dsl.PipeStage{}, fmt.Errorf("empty stage")
	}
	first := strings.ToLower(tokens[0].text)
	type stageParser func([]token) (map[string]any, error)
	dispatch := map[string]struct {
		op string
		fn stageParser
	}{
		"where":         {"filter", parseWhere},
		"filter":        {"filter", parseWhere},
		"select":        {"project", parseSelect},
		"compute":       {"compute", parseCompute},
		"sort":          {"sort", parseSort},
		"limit":         {"limit", parseLimit},
		"skip":          {"skip", parseSkip},
		"groupby":       {"groupBy", parseGroupBy},
		"group_by":      {"groupBy", parseGroupBy},
		"aggregate":     {"aggregate", parseAggregate},
		"distinct":      {"distinct", parseDistinct},
		"flatten":       {"flatten", parseFlatten},
		"rename":        {"rename", parseRename},
		"drop":          {"drop", parseDrop},
		"tap":           {"tap", parseTap},
		"callfunction":  {"callFunction", parseCallFunction},
		"call_function": {"callFunction", parseCallFunction},
		"callapp":       {"callApp", parseCallApp},
		"call_app":      {"callApp", parseCallApp},
		"pivot":         {"pivot", parsePivot},
		"unpivot":       {"unpivot", parseUnpivot},
		"nest":          {"nest", parseNest},
		"unnestobject":  {"unnestObject", parseUnnestObject},
		"unnest_object": {"unnestObject", parseUnnestObject},
		"dropnulls":     {"dropNulls", parseDropNulls},
		"drop_nulls":    {"dropNulls", parseDropNulls},
		"fillnulls":     {"fillNulls", parseFillNulls},
		"fill_nulls":    {"fillNulls", parseFillNulls},
		"dedupe":        {"dedupe", parseDedupe},
		"sample":        {"sample", parseSample},
		"histogram":     {"histogram", parseHistogram},
		"toppergroup":   {"topPerGroup", parseTopPerGroup},
		"top_per_group": {"topPerGroup", parseTopPerGroup},
	}
	d, ok := dispatch[first]
	if !ok {
		return dsl.PipeStage{}, fmt.Errorf("unknown stage %q", tokens[0].text)
	}
	cfg, err := d.fn(tokens[1:])
	if err != nil {
		return dsl.PipeStage{}, err
	}
	cfg["op"] = d.op
	raw, err := json.Marshal(cfg)
	if err != nil {
		return dsl.PipeStage{}, err
	}
	return dsl.PipeStage{Op: d.op, Config: raw}, nil
}

// --- Per-stage parsers ---

func parseWhere(toks []token) (map[string]any, error) {
	if len(toks) == 0 {
		return nil, fmt.Errorf("where: predicate required")
	}
	if len(toks) == 1 && toks[0].kind == tokRaw {
		return map[string]any{"where": map[string]any{"expr": toks[0].value()}}, nil
	}
	wp := &whereParser{toks: toks}
	node, err := wp.parseOr()
	if err != nil {
		return nil, fmt.Errorf("where: %w", err)
	}
	if wp.pos < len(wp.toks) {
		return nil, fmt.Errorf("where: unexpected token %q", wp.toks[wp.pos].text)
	}
	return map[string]any{"where": node}, nil
}

type whereParser struct {
	toks  []token
	pos   int
	depth int
}

func (p *whereParser) peek() (token, bool) {
	if p.pos >= len(p.toks) {
		return token{}, false
	}
	return p.toks[p.pos], true
}

func (p *whereParser) parseOr() (map[string]any, error) {
	p.depth++
	if p.depth > 64 {
		return nil, fmt.Errorf("predicate nesting exceeds maximum depth")
	}
	defer func() { p.depth-- }()

	left, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	terms := []map[string]any{left}
	for {
		tok, ok := p.peek()
		if !ok || strings.ToLower(tok.text) != "or" {
			break
		}
		p.pos++
		right, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		terms = append(terms, right)
	}
	if len(terms) == 1 {
		return terms[0], nil
	}
	return map[string]any{"or": terms}, nil
}

func (p *whereParser) parseAnd() (map[string]any, error) {
	left, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	terms := []map[string]any{left}
	for {
		tok, ok := p.peek()
		if !ok || strings.ToLower(tok.text) != "and" {
			break
		}
		p.pos++
		right, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		terms = append(terms, right)
	}
	if len(terms) == 1 {
		return terms[0], nil
	}
	return map[string]any{"and": terms}, nil
}

func (p *whereParser) parseUnary() (map[string]any, error) {
	tok, ok := p.peek()
	if !ok {
		return nil, fmt.Errorf("expected predicate")
	}
	if strings.ToLower(tok.text) == "not" {
		p.pos++
		sub, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		return map[string]any{"not": sub}, nil
	}
	if tok.kind == tokPunct && tok.text == "(" {
		p.pos++
		sub, err := p.parseOr()
		if err != nil {
			return nil, err
		}
		closeTok, ok := p.peek()
		if !ok || closeTok.text != ")" {
			return nil, fmt.Errorf("expected closing ')'")
		}
		p.pos++
		return sub, nil
	}
	if tok.kind == tokRaw {
		p.pos++
		return map[string]any{"expr": tok.value()}, nil
	}
	return p.parseComparison()
}

func (p *whereParser) parseComparison() (map[string]any, error) {
	if p.pos+1 >= len(p.toks) {
		return nil, fmt.Errorf("expected `field op value`")
	}
	field := p.toks[p.pos].value()
	op := strings.ToLower(p.toks[p.pos+1].text)
	if p.toks[p.pos+1].kind == tokOp {
		op = p.toks[p.pos+1].text
	}
	p.pos += 2

	if op == "is_null" || op == "is_not_null" {
		return map[string]any{"field": field, "op": op}, nil
	}
	if op == "is" {
		next, ok := p.peek()
		if !ok {
			return nil, fmt.Errorf("expected `null` or `not null` after `is`")
		}
		if strings.ToLower(next.text) == "null" {
			p.pos++
			return map[string]any{"field": field, "op": "is_null"}, nil
		}
		if strings.ToLower(next.text) == "not" && p.pos+1 < len(p.toks) && strings.ToLower(p.toks[p.pos+1].text) == "null" {
			p.pos += 2
			return map[string]any{"field": field, "op": "is_not_null"}, nil
		}
	}

	valTok, ok := p.peek()
	if !ok {
		return nil, fmt.Errorf("expected value for %s %s", field, op)
	}
	if (op == "in" || op == "not_in") && valTok.text == "(" {
		p.pos++
		var vals []any
		for {
			cur, ok := p.peek()
			if !ok {
				return nil, fmt.Errorf("unterminated IN (...) list")
			}
			if cur.text == ")" {
				p.pos++
				break
			}
			if cur.text == "," {
				p.pos++
				continue
			}
			v, err := tokenValue(cur)
			if err != nil {
				return nil, err
			}
			vals = append(vals, v)
			p.pos++
		}
		return map[string]any{"field": field, "op": op, "value": vals}, nil
	}

	val, err := tokenValue(valTok)
	if err != nil {
		return nil, err
	}
	p.pos++
	return map[string]any{"field": field, "op": op, "value": val}, nil
}

func parseSelect(toks []token) (map[string]any, error) {
	parts := splitOnComma(toks)
	if len(parts) == 0 {
		return nil, fmt.Errorf("select: at least one field required")
	}
	sel := make([]map[string]any, 0, len(parts))
	for _, p := range parts {
		if len(p) == 0 {
			continue
		}
		f := map[string]any{"field": p[0].value()}
		if len(p) == 3 && strings.ToLower(p[1].text) == "as" {
			f["as"] = p[2].value()
		}
		sel = append(sel, f)
	}
	return map[string]any{"select": sel}, nil
}

func parseCompute(toks []token) (map[string]any, error) {
	if len(toks) < 3 || toks[1].text != "=" {
		return nil, fmt.Errorf("compute: expected `name = expr`")
	}
	as := toks[0].value()
	if len(toks) == 3 && toks[2].kind == tokRaw {
		return map[string]any{"as": as, "expr": toks[2].value()}, nil
	}
	if len(toks) == 3 && (toks[2].kind == tokString || toks[2].kind == tokNumber) {
		v, err := tokenValue(toks[2])
		if err != nil {
			return nil, err
		}
		return map[string]any{"as": as, "expr": fmt.Sprintf("%v", v)}, nil
	}
	return nil, fmt.Errorf("compute: expression must be a backtick-quoted DTL expression")
}

func parseSort(toks []token) (map[string]any, error) {
	parts := splitOnComma(toks)
	by := make([]map[string]any, 0, len(parts))
	for _, p := range parts {
		if len(p) == 0 {
			continue
		}
		key := map[string]any{"field": p[0].value(), "dir": "asc"}
		if len(p) >= 2 {
			d := strings.ToLower(p[1].text)
			if d == "asc" || d == "desc" {
				key["dir"] = d
			}
		}
		by = append(by, key)
	}
	if len(by) == 0 {
		return nil, fmt.Errorf("sort: at least one key required")
	}
	return map[string]any{"by": by}, nil
}

func parseLimit(toks []token) (map[string]any, error) {
	if len(toks) != 1 || toks[0].kind != tokNumber {
		return nil, fmt.Errorf("limit: expected an integer")
	}
	n, _ := strconv.Atoi(toks[0].text)
	return map[string]any{"n": n}, nil
}

func parseSkip(toks []token) (map[string]any, error) {
	if len(toks) != 1 || toks[0].kind != tokNumber {
		return nil, fmt.Errorf("skip: expected an integer")
	}
	n, _ := strconv.Atoi(toks[0].text)
	return map[string]any{"n": n}, nil
}

func parseGroupBy(toks []token) (map[string]any, error) {
	parts := splitOnComma(toks)
	keys := make([]string, 0, len(parts))
	for _, p := range parts {
		if len(p) == 0 {
			continue
		}
		keys = append(keys, p[0].value())
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("groupBy: at least one key required")
	}
	return map[string]any{"keys": keys}, nil
}

func parseAggregate(toks []token) (map[string]any, error) {
	parts := splitOnComma(toks)
	aggs := make([]map[string]any, 0, len(parts))
	for _, p := range parts {
		if len(p) < 4 {
			return nil, fmt.Errorf("aggregate: expected `fn(field) as alias`")
		}
		fn := strings.ToUpper(p[0].text)
		if p[1].text != "(" || p[3].text != ")" {
			return nil, fmt.Errorf("aggregate: expected parentheses around field")
		}
		fieldTok := p[2]
		var field string
		if fieldTok.kind == tokIdent || fieldTok.kind == tokString {
			field = fieldTok.value()
		} else if fieldTok.text == "*" {
			field = "*"
		} else {
			return nil, fmt.Errorf("aggregate: unexpected field token %q", fieldTok.text)
		}
		if len(p) < 6 || strings.ToLower(p[4].text) != "as" {
			return nil, fmt.Errorf("aggregate: missing `as alias`")
		}
		alias := p[5].value()
		aggs = append(aggs, map[string]any{"fn": fn, "field": field, "as": alias})
	}
	if len(aggs) == 0 {
		return nil, fmt.Errorf("aggregate: at least one aggregation required")
	}
	return map[string]any{"aggs": aggs}, nil
}

func parseDistinct(toks []token) (map[string]any, error) {
	if len(toks) == 0 {
		return map[string]any{}, nil
	}
	if strings.ToLower(toks[0].text) != "by" {
		return nil, fmt.Errorf("distinct: expected `by <fields>`")
	}
	parts := splitOnComma(toks[1:])
	keys := make([]string, 0, len(parts))
	for _, p := range parts {
		if len(p) > 0 {
			keys = append(keys, p[0].value())
		}
	}
	return map[string]any{"by": keys}, nil
}

func parseFlatten(toks []token) (map[string]any, error) {
	if len(toks) == 0 {
		return nil, fmt.Errorf("flatten: field required")
	}
	cfg := map[string]any{"field": toks[0].value()}
	if len(toks) >= 3 && strings.ToLower(toks[1].text) == "as" {
		cfg["as"] = toks[2].value()
	}
	return cfg, nil
}

func parseRename(toks []token) (map[string]any, error) {
	parts := splitOnComma(toks)
	m := make(map[string]string, len(parts))
	for _, p := range parts {
		if len(p) < 3 || p[1].text != "->" {
			return nil, fmt.Errorf("rename: expected `from -> to`")
		}
		m[p[0].value()] = p[2].value()
	}
	if len(m) == 0 {
		return nil, fmt.Errorf("rename: at least one mapping required")
	}
	return map[string]any{"map": m}, nil
}

func parseDrop(toks []token) (map[string]any, error) {
	parts := splitOnComma(toks)
	cols := make([]string, 0, len(parts))
	for _, p := range parts {
		if len(p) > 0 {
			cols = append(cols, p[0].value())
		}
	}
	if len(cols) == 0 {
		return nil, fmt.Errorf("drop: at least one column required")
	}
	return map[string]any{"columns": cols}, nil
}

func parseTap(toks []token) (map[string]any, error) {
	cfg := map[string]any{}
	if len(toks) >= 1 {
		cfg["label"] = toks[0].value()
	}
	return cfg, nil
}

func parseCallFunction(toks []token) (map[string]any, error) {
	if len(toks) == 0 {
		return nil, fmt.Errorf("callFunction: name required")
	}
	cfg := map[string]any{"name": toks[0].value()}
	i := 1
	for i < len(toks) {
		switch strings.ToLower(toks[i].text) {
		case "mode":
			if i+1 >= len(toks) {
				return nil, fmt.Errorf("callFunction: mode value missing")
			}
			cfg["mode"] = toks[i+1].text
			i += 2
		case "pure":
			cfg["pure"] = true
			i++
		case "args":
			if i+1 >= len(toks) || toks[i+1].kind != tokJSON {
				return nil, fmt.Errorf("callFunction: args expects a JSON object")
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(toks[i+1].text), &m); err != nil {
				return nil, fmt.Errorf("callFunction: invalid args JSON: %w", err)
			}
			cfg["args"] = m
			i += 2
		case "as":
			if i+1 >= len(toks) {
				return nil, fmt.Errorf("callFunction: as value missing")
			}
			cfg["as"] = toks[i+1].value()
			i += 2
		default:
			return nil, fmt.Errorf("callFunction: unexpected token %q", toks[i].text)
		}
	}
	return cfg, nil
}

func parseCallApp(toks []token) (map[string]any, error) {
	if len(toks) == 0 {
		return nil, fmt.Errorf("callApp: appId required")
	}
	cfg := map[string]any{"appId": toks[0].value()}
	i := 1
	if i < len(toks) && toks[i].text == "." && i+1 < len(toks) {
		cfg["method"] = toks[i+1].value()
		i += 2
	}
	if i < len(toks) && toks[i].kind == tokJSON {
		var m map[string]any
		if err := json.Unmarshal([]byte(toks[i].text), &m); err != nil {
			return nil, fmt.Errorf("callApp: invalid payload JSON: %w", err)
		}
		cfg["payload"] = m
		i++
	}
	if i < len(toks) && strings.ToLower(toks[i].text) == "as" {
		if i+1 >= len(toks) {
			return nil, fmt.Errorf("callApp: as value missing")
		}
		cfg["as"] = toks[i+1].value()
	}
	return cfg, nil
}

func parsePivot(toks []token) (map[string]any, error) {
	forIdx := indexOfKeyword(toks, "for")
	if forIdx < 0 {
		return nil, fmt.Errorf("pivot: expected `for <rowKey1>[, <rowKey2>...]`")
	}

	head := toks[:forIdx]
	tail := toks[forIdx+1:]

	headParts := splitOnComma(head)
	if len(headParts) < 2 {
		return nil, fmt.Errorf("pivot: expected `<columnKey>, <agg>(<valueField>) for ...`")
	}
	if len(headParts) > 2 {
		return nil, fmt.Errorf("pivot: too many comma-separated parts before `for`")
	}
	if len(headParts[0]) != 1 {
		return nil, fmt.Errorf("pivot: columnKey must be a single identifier")
	}
	columnKey := headParts[0][0].value()

	cfg := map[string]any{"columnKey": columnKey}
	valueExpr := headParts[1]
	switch {
	case len(valueExpr) == 1:
		cfg["valueField"] = valueExpr[0].value()
	case len(valueExpr) >= 4 && valueExpr[1].text == "(" && valueExpr[len(valueExpr)-1].text == ")":
		fn := strings.ToLower(valueExpr[0].text)
		inner := valueExpr[2 : len(valueExpr)-1]
		if len(inner) != 1 {
			return nil, fmt.Errorf("pivot: aggregate body must be a single field")
		}
		cfg["aggregate"] = fn
		cfg["valueField"] = inner[0].value()
	default:
		return nil, fmt.Errorf("pivot: expected `<valueField>` or `<agg>(<valueField>)`")
	}

	tailParts := splitOnComma(tail)
	rowKeys := make([]string, 0, len(tailParts))
	for _, p := range tailParts {
		if len(p) == 0 {
			continue
		}
		rowKeys = append(rowKeys, p[0].value())
	}
	if len(rowKeys) == 0 {
		return nil, fmt.Errorf("pivot: at least one rowKey required after `for`")
	}
	cfg["rowKeys"] = rowKeys

	return cfg, nil
}

func parseUnpivot(toks []token) (map[string]any, error) {
	toIdx := indexOfKeyword(toks, "to")
	if toIdx < 0 {
		return nil, fmt.Errorf("unpivot: expected `<col>, <col>, ... to (<nameAs>, <valueAs>)`")
	}

	valueParts := splitOnComma(toks[:toIdx])
	valueCols := make([]string, 0, len(valueParts))
	for _, p := range valueParts {
		if len(p) == 0 {
			continue
		}
		valueCols = append(valueCols, p[0].value())
	}
	if len(valueCols) == 0 {
		return nil, fmt.Errorf("unpivot: at least one value column required before `to`")
	}

	tail := toks[toIdx+1:]
	if len(tail) < 5 || tail[0].text != "(" || tail[len(tail)-1].text != ")" {
		return nil, fmt.Errorf("unpivot: expected `to (<nameAs>, <valueAs>)`")
	}
	inner := tail[1 : len(tail)-1]
	innerParts := splitOnComma(inner)
	if len(innerParts) != 2 || len(innerParts[0]) != 1 || len(innerParts[1]) != 1 {
		return nil, fmt.Errorf("unpivot: `to (...)` expects exactly two identifiers")
	}

	return map[string]any{
		"valueCols": valueCols,
		"nameAs":    innerParts[0][0].value(),
		"valueAs":   innerParts[1][0].value(),
	}, nil
}

func parseNest(toks []token) (map[string]any, error) {
	if len(toks) == 0 || strings.ToLower(toks[0].text) != "by" {
		return nil, fmt.Errorf("nest: expected `by <key1>[, <key2>...] into <field>`")
	}
	intoIdx := indexOfKeyword(toks, "into")
	if intoIdx < 0 {
		return nil, fmt.Errorf("nest: missing `into <field>`")
	}

	keyParts := splitOnComma(toks[1:intoIdx])
	by := make([]string, 0, len(keyParts))
	for _, p := range keyParts {
		if len(p) == 0 {
			continue
		}
		by = append(by, p[0].value())
	}
	if len(by) == 0 {
		return nil, fmt.Errorf("nest: at least one `by` key required")
	}

	rest := toks[intoIdx+1:]
	if len(rest) == 0 {
		return nil, fmt.Errorf("nest: missing field name after `into`")
	}
	cfg := map[string]any{
		"by":   by,
		"into": rest[0].value(),
	}

	rest = rest[1:]
	if len(rest) > 0 {
		if strings.ToLower(rest[0].text) != "include" {
			return nil, fmt.Errorf("nest: unexpected token %q after into-field", rest[0].text)
		}
		incParts := splitOnComma(rest[1:])
		include := make([]string, 0, len(incParts))
		for _, p := range incParts {
			if len(p) == 0 {
				continue
			}
			include = append(include, p[0].value())
		}
		if len(include) == 0 {
			return nil, fmt.Errorf("nest: `include` requires at least one column")
		}
		cfg["include"] = include
	}

	return cfg, nil
}

func parseUnnestObject(toks []token) (map[string]any, error) {
	if len(toks) == 0 {
		return nil, fmt.Errorf("unnestObject: field is required")
	}
	cfg := map[string]any{"field": toks[0].value()}
	i := 1
	for i < len(toks) {
		switch strings.ToLower(toks[i].text) {
		case "prefix":
			if i+1 >= len(toks) {
				return nil, fmt.Errorf("unnestObject: prefix value missing")
			}
			cfg["prefix"] = toks[i+1].value()
			i += 2
		case "drop":
			cfg["drop"] = true
			i++
		default:
			return nil, fmt.Errorf("unnestObject: unexpected token %q", toks[i].text)
		}
	}
	return cfg, nil
}

// parseDropNulls accepts:
//
//	dropNulls
//	dropNulls <col1>[, <col2>...] [any|all]
func parseDropNulls(toks []token) (map[string]any, error) {
	cfg := map[string]any{}
	if len(toks) == 0 {
		return cfg, nil
	}
	end := len(toks)
	last := strings.ToLower(toks[end-1].text)
	if last == "any" && end > 1 {
		cfg["any"] = true
		end--
	} else if last == "all" && end > 1 {
		cfg["any"] = false
		end--
	}
	parts := splitOnComma(toks[:end])
	cols := make([]string, 0, len(parts))
	for _, p := range parts {
		for _, tok := range p {
			cols = append(cols, tok.value())
		}
	}
	if len(cols) > 0 {
		cfg["columns"] = cols
	}
	return cfg, nil
}

// parseFillNulls accepts:
//
//	fillNulls <col1>[, <col2>...] with <value>
//	fillNulls <col1>[, <col2>...] method <zero|lastValue|nextValue|mean|value> [value <v>]
func parseFillNulls(toks []token) (map[string]any, error) {
	if len(toks) == 0 {
		return nil, fmt.Errorf("fillNulls: columns and fill strategy required")
	}
	withIdx := indexOfKeyword(toks, "with")
	methodIdx := indexOfKeyword(toks, "method")
	splitIdx := withIdx
	if splitIdx < 0 || (methodIdx >= 0 && methodIdx < splitIdx) {
		splitIdx = methodIdx
	}
	if splitIdx <= 0 {
		return nil, fmt.Errorf("fillNulls: expected `<col>[, <col>...] with <value>` or `method <name>`")
	}
	colParts := splitOnComma(toks[:splitIdx])
	cols := make([]string, 0, len(colParts))
	for _, p := range colParts {
		if len(p) > 0 {
			cols = append(cols, p[0].value())
		}
	}
	if len(cols) == 0 {
		return nil, fmt.Errorf("fillNulls: at least one column required")
	}
	cfg := map[string]any{"columns": cols}
	rest := toks[splitIdx:]
	if strings.ToLower(rest[0].text) == "with" {
		if len(rest) != 2 {
			return nil, fmt.Errorf("fillNulls: expected single value after `with`")
		}
		v, err := tokenValue(rest[1])
		if err != nil {
			return nil, fmt.Errorf("fillNulls: %w", err)
		}
		cfg["method"] = "value"
		cfg["value"] = v
		return cfg, nil
	}
	if len(rest) < 2 {
		return nil, fmt.Errorf("fillNulls: missing method name")
	}
	cfg["method"] = rest[1].value()
	if len(rest) > 2 {
		if len(rest) != 4 || strings.ToLower(rest[2].text) != "value" {
			return nil, fmt.Errorf("fillNulls: unexpected tokens after method")
		}
		v, err := tokenValue(rest[3])
		if err != nil {
			return nil, fmt.Errorf("fillNulls: %w", err)
		}
		cfg["value"] = v
	}
	return cfg, nil
}

// parseDedupe accepts:
//
//	dedupe [by] <col1>[, <col2>...] [keep first|last]
func parseDedupe(toks []token) (map[string]any, error) {
	if len(toks) == 0 {
		return nil, fmt.Errorf("dedupe: `by <col1>[, <col2>...]` required")
	}
	if strings.ToLower(toks[0].text) == "by" {
		toks = toks[1:]
	}
	keepIdx := indexOfKeyword(toks, "keep")
	colToks := toks
	var keep string
	if keepIdx >= 0 {
		if keepIdx+1 >= len(toks) {
			return nil, fmt.Errorf("dedupe: missing value after `keep`")
		}
		keep = strings.ToLower(toks[keepIdx+1].value())
		if keep != "first" && keep != "last" {
			return nil, fmt.Errorf("dedupe: keep must be first or last")
		}
		colToks = toks[:keepIdx]
	}
	parts := splitOnComma(colToks)
	by := make([]string, 0, len(parts))
	for _, p := range parts {
		if len(p) > 0 {
			by = append(by, p[0].value())
		}
	}
	if len(by) == 0 {
		return nil, fmt.Errorf("dedupe: at least one key column required")
	}
	cfg := map[string]any{"by": by}
	if keep != "" {
		cfg["keep"] = keep
	}
	return cfg, nil
}

// parseSample accepts:
//
//	sample <n> [seed <s64>] [method <random|systematic>]
//	sample ratio <r> [seed <s64>] [method <random|systematic>]
func parseSample(toks []token) (map[string]any, error) {
	if len(toks) == 0 {
		return nil, fmt.Errorf("sample: count or `ratio <f>` required")
	}
	cfg := map[string]any{}
	i := 0
	if strings.ToLower(toks[0].text) == "ratio" {
		if len(toks) < 2 || toks[1].kind != tokNumber {
			return nil, fmt.Errorf("sample: ratio expects a number")
		}
		r, err := strconv.ParseFloat(toks[1].text, 64)
		if err != nil {
			return nil, fmt.Errorf("sample: invalid ratio: %w", err)
		}
		cfg["ratio"] = r
		i = 2
	} else {
		if toks[0].kind != tokNumber {
			return nil, fmt.Errorf("sample: expected integer sample size")
		}
		n, err := strconv.Atoi(toks[0].text)
		if err != nil {
			return nil, fmt.Errorf("sample: invalid count: %w", err)
		}
		cfg["n"] = n
		i = 1
	}
	for i < len(toks) {
		switch strings.ToLower(toks[i].text) {
		case "seed":
			if i+1 >= len(toks) || toks[i+1].kind != tokNumber {
				return nil, fmt.Errorf("sample: seed expects an integer")
			}
			seed, err := strconv.ParseInt(toks[i+1].text, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("sample: invalid seed: %w", err)
			}
			cfg["seed"] = seed
			i += 2
		case "method":
			if i+1 >= len(toks) {
				return nil, fmt.Errorf("sample: method value missing")
			}
			cfg["method"] = toks[i+1].value()
			i += 2
		default:
			return nil, fmt.Errorf("sample: unexpected token %q", toks[i].text)
		}
	}
	return cfg, nil
}

// parseHistogram accepts:
//
//	histogram <field> bins <N> [min <lo>] [max <hi>]
//	histogram <field>, <N>
func parseHistogram(toks []token) (map[string]any, error) {
	if len(toks) < 2 {
		return nil, fmt.Errorf("histogram: expected `<field> bins <N>`")
	}
	cfg := map[string]any{"field": toks[0].value()}
	i := 1
	if toks[i].text == "," {
		i++
		if i >= len(toks) || toks[i].kind != tokNumber {
			return nil, fmt.Errorf("histogram: expected integer bin count")
		}
		bins, err := strconv.Atoi(toks[i].text)
		if err != nil {
			return nil, fmt.Errorf("histogram: invalid bins: %w", err)
		}
		cfg["bins"] = bins
		i++
	}
	for i < len(toks) {
		switch strings.ToLower(toks[i].text) {
		case "bins":
			if i+1 >= len(toks) || toks[i+1].kind != tokNumber {
				return nil, fmt.Errorf("histogram: bins expects an integer")
			}
			bins, err := strconv.Atoi(toks[i+1].text)
			if err != nil {
				return nil, fmt.Errorf("histogram: invalid bins: %w", err)
			}
			cfg["bins"] = bins
			i += 2
		case "min", "max":
			kw := strings.ToLower(toks[i].text)
			if i+1 >= len(toks) || toks[i+1].kind != tokNumber {
				return nil, fmt.Errorf("histogram: %s expects a number", kw)
			}
			f, err := strconv.ParseFloat(toks[i+1].text, 64)
			if err != nil {
				return nil, fmt.Errorf("histogram: invalid %s: %w", kw, err)
			}
			cfg[kw] = f
			i += 2
		default:
			return nil, fmt.Errorf("histogram: unexpected token %q", toks[i].text)
		}
	}
	if _, ok := cfg["bins"]; !ok {
		return nil, fmt.Errorf("histogram: bins count required")
	}
	return cfg, nil
}

// parseTopPerGroup accepts:
//
//	topPerGroup <n> [by <partKey1>[, <partKey2>...]] orderBy <sortField> [asc|desc][, ...]
func parseTopPerGroup(toks []token) (map[string]any, error) {
	if len(toks) < 3 || toks[0].kind != tokNumber {
		return nil, fmt.Errorf("topPerGroup: expected `<n> [by <partitionKeys>] orderBy <field> [asc|desc]`")
	}
	n, err := strconv.Atoi(toks[0].text)
	if err != nil || n <= 0 {
		return nil, fmt.Errorf("topPerGroup: n must be a positive integer")
	}
	rest := toks[1:]
	orderIdx := indexOfKeyword(rest, "orderby")
	if orderIdx < 0 {
		orderIdx = indexOfKeyword(rest, "order_by")
	}
	if orderIdx < 0 {
		return nil, fmt.Errorf("topPerGroup: missing `orderBy <field> [asc|desc]`")
	}

	cfg := map[string]any{"n": n}
	if orderIdx > 0 {
		partToks := rest[:orderIdx]
		if strings.ToLower(partToks[0].text) != "by" {
			return nil, fmt.Errorf("topPerGroup: expected `by <partitionKeys>` before `orderBy`")
		}
		partParts := splitOnComma(partToks[1:])
		partBy := make([]string, 0, len(partParts))
		for _, p := range partParts {
			if len(p) > 0 {
				partBy = append(partBy, p[0].value())
			}
		}
		if len(partBy) == 0 {
			return nil, fmt.Errorf("topPerGroup: at least one partition key required after `by`")
		}
		cfg["partitionBy"] = partBy
	}

	sortCfg, err := parseSort(rest[orderIdx+1:])
	if err != nil {
		return nil, fmt.Errorf("topPerGroup: %w", err)
	}
	cfg["by"] = sortCfg["by"]
	return cfg, nil
}

func indexOfKeyword(toks []token, kw string) int {
	depth := 0
	for i, t := range toks {
		if t.kind == tokPunct {
			switch t.text {
			case "(":
				depth++
			case ")":
				if depth > 0 {
					depth--
				}
			}
			continue
		}
		if depth == 0 && strings.ToLower(t.text) == kw {
			return i
		}
	}
	return -1
}

// --- Token plumbing ---

type tokenKind int

const (
	tokIdent tokenKind = iota
	tokString
	tokNumber
	tokRaw  // backtick-quoted DTL expression
	tokJSON // {...}
	tokOp
	tokPunct
)

type token struct {
	kind tokenKind
	text string
}

func (t token) value() string {
	switch t.kind {
	case tokString:
		return strings.Trim(t.text, "\"")
	case tokRaw:
		return strings.Trim(t.text, "`")
	default:
		return t.text
	}
}

func tokenValue(t token) (any, error) {
	switch t.kind {
	case tokString:
		return strings.Trim(t.text, "\""), nil
	case tokNumber:
		if strings.Contains(t.text, ".") {
			return strconv.ParseFloat(t.text, 64)
		}
		return strconv.Atoi(t.text)
	case tokIdent:
		switch strings.ToLower(t.text) {
		case "true":
			return true, nil
		case "false":
			return false, nil
		case "null":
			return nil, nil
		}
		return t.text, nil
	default:
		return t.text, nil
	}
}

func tokenize(s string) []token {
	var out []token
	r := []rune(s)
	i := 0
	for i < len(r) {
		c := r[i]
		switch {
		case unicode.IsSpace(c):
			i++
		case c == '"':
			j := i + 1
			for j < len(r) && r[j] != '"' {
				if r[j] == '\\' && j+1 < len(r) {
					j += 2
					continue
				}
				j++
			}
			if j < len(r) {
				j++
			}
			out = append(out, token{kind: tokString, text: string(r[i:j])})
			i = j
		case c == '`':
			j := i + 1
			for j < len(r) && r[j] != '`' {
				j++
			}
			if j < len(r) {
				j++
			}
			out = append(out, token{kind: tokRaw, text: string(r[i:j])})
			i = j
		case c == '{':
			depth := 1
			j := i + 1
			for j < len(r) && depth > 0 {
				switch r[j] {
				case '{':
					depth++
				case '}':
					depth--
				}
				j++
			}
			out = append(out, token{kind: tokJSON, text: string(r[i:j])})
			i = j
		case unicode.IsDigit(c) || (c == '-' && i+1 < len(r) && unicode.IsDigit(r[i+1])):
			j := i
			if c == '-' {
				j++
			}
			for j < len(r) && (unicode.IsDigit(r[j]) || r[j] == '.') {
				j++
			}
			out = append(out, token{kind: tokNumber, text: string(r[i:j])})
			i = j
		case unicode.IsLetter(c) || c == '_':
			j := i
			for j < len(r) && (unicode.IsLetter(r[j]) || unicode.IsDigit(r[j]) || r[j] == '_' || r[j] == ':' || r[j] == '.') {
				j++
			}
			if j == i {
				j = i + 1
			}
			out = append(out, token{kind: tokIdent, text: string(r[i:j])})
			i = j
		case c == '=' || c == '!' || c == '<' || c == '>':
			if i+1 < len(r) && r[i+1] == '=' {
				out = append(out, token{kind: tokOp, text: string(r[i : i+2])})
				i += 2
			} else {
				out = append(out, token{kind: tokOp, text: string(r[i : i+1])})
				i++
			}
		case c == '-':
			if i+1 < len(r) && r[i+1] == '>' {
				out = append(out, token{kind: tokPunct, text: "->"})
				i += 2
			} else {
				out = append(out, token{kind: tokOp, text: "-"})
				i++
			}
		case c == ',' || c == '(' || c == ')' || c == '*' || c == '.':
			out = append(out, token{kind: tokPunct, text: string(c)})
			i++
		default:
			out = append(out, token{kind: tokPunct, text: string(c)})
			i++
		}
	}
	return out
}

func splitOnComma(toks []token) [][]token {
	var out [][]token
	var cur []token
	for _, t := range toks {
		if t.kind == tokPunct && t.text == "," {
			out = append(out, cur)
			cur = nil
		} else {
			cur = append(cur, t)
		}
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}
