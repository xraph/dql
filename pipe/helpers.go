package pipe

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/xraph/dql/dsl"
	"github.com/xraph/dql/internal/qhelp"
	"github.com/xraph/dql/sheet"
)

func compilerOf(octx *OpContext) sheet.ExprCompiler {
	if octx == nil {
		return nil
	}
	if octx.ExprCompiler != nil {
		return octx.ExprCompiler
	}
	if c, ok := octx.Eval.(sheet.ExprCompiler); ok {
		return c
	}
	return nil
}

func hasEvalService(octx *OpContext) bool {
	return octx != nil && (octx.Eval != nil || compilerOf(octx) != nil)
}

func compileWhereExprs(w *dsl.WhereClause, c sheet.ExprCompiler) (map[string]sheet.CompiledExpr, error) {
	if w == nil || c == nil {
		return nil, nil
	}
	out := make(map[string]sheet.CompiledExpr)
	if err := compileWhereExprsInto(w, c, out, 0); err != nil {
		return nil, err
	}
	return out, nil
}

func compileWhereExprsInto(w *dsl.WhereClause, c sheet.ExprCompiler, out map[string]sheet.CompiledExpr, depth int) error {
	if w == nil || depth > qhelp.MaxWhereDepth {
		return nil
	}
	if w.IsExpr() {
		if _, exists := out[w.Expr]; !exists {
			ce, err := c.Compile(w.Expr)
			if err != nil {
				return err
			}
			out[w.Expr] = ce
		}
	}
	for i := range w.And {
		if err := compileWhereExprsInto(&w.And[i], c, out, depth+1); err != nil {
			return err
		}
	}
	for i := range w.Or {
		if err := compileWhereExprsInto(&w.Or[i], c, out, depth+1); err != nil {
			return err
		}
	}
	if w.Not != nil {
		return compileWhereExprsInto(w.Not, c, out, depth+1)
	}
	return nil
}

func evalWhereCompiled(ctx context.Context, w *dsl.WhereClause, row dsl.Row, eval ExprEvaluator, compiled map[string]sheet.CompiledExpr) (bool, error) {
	return evalWhereCompiledDepth(ctx, w, row, eval, compiled, 0)
}

func evalWhereCompiledDepth(ctx context.Context, w *dsl.WhereClause, row dsl.Row, eval ExprEvaluator, compiled map[string]sheet.CompiledExpr, depth int) (bool, error) {
	if w == nil {
		return true, nil
	}
	if depth > qhelp.MaxWhereDepth {
		return false, fmt.Errorf("where clause exceeds maximum nesting depth (%d)", qhelp.MaxWhereDepth)
	}
	if w.IsExpr() {
		if ce, ok := compiled[w.Expr]; ok && ce != nil {
			val, err := ce.Eval(ctx, row)
			if err != nil {
				return false, err
			}
			return toBool(val), nil
		}
		if eval == nil {
			return false, fmt.Errorf("expression evaluator not available")
		}
		val, err := eval.Eval(ctx, w.Expr, row)
		if err != nil {
			return false, err
		}
		return toBool(val), nil
	}
	if w.IsSimple() {
		return evalSimple(w, row), nil
	}
	if len(w.And) > 0 {
		for i := range w.And {
			ok, err := evalWhereCompiledDepth(ctx, &w.And[i], row, eval, compiled, depth+1)
			if err != nil {
				return false, err
			}
			if !ok {
				return false, nil
			}
		}
		return true, nil
	}
	if len(w.Or) > 0 {
		for i := range w.Or {
			ok, err := evalWhereCompiledDepth(ctx, &w.Or[i], row, eval, compiled, depth+1)
			if err != nil {
				return false, err
			}
			if ok {
				return true, nil
			}
		}
		return false, nil
	}
	if w.Not != nil {
		ok, err := evalWhereCompiledDepth(ctx, w.Not, row, eval, compiled, depth+1)
		if err != nil {
			return false, err
		}
		return !ok, nil
	}
	return true, nil
}

func evalSimple(w *dsl.WhereClause, row dsl.Row) bool {
	return qhelp.EvalSimpleCondition(w, row)
}

func compareValues(a, b any) int {
	return qhelp.CompareValues(a, b)
}

func toFloat(v any) float64 {
	return qhelp.ToFloat(v)
}

func toBool(v any) bool {
	return qhelp.ToBool(v)
}

func isNumeric(v any) bool {
	return qhelp.IsNumeric(v)
}

func groupKey(groupBy []string, row dsl.Row) string {
	return qhelp.GroupKey(groupBy, row)
}

// orderSpec is a precompiled OrderBy list.
//
// Sorting rows through a comparator that reads fields straight out of the row
// map costs two map lookups per comparison, and a comparison sort calls the
// comparator O(n log n) times. Profiling `window` at 10k rows put
// runtime.mapaccess1_faststr plus string hashing at ~35% of total time, with a
// further 4.7% in strings.ToLower re-lowering a constant direction on every
// comparison.
//
// orderSpec lifts both out: directions resolve once at build time, and keys
// reads each row's sort fields once, making field access O(n) instead of
// O(n log n).
type orderSpec struct {
	fields []string
	desc   []bool
}

// newOrderSpec precompiles order. Clauses with no field are dropped here rather
// than skipped on every comparison, matching the old rowsLess behaviour of
// ignoring them.
func newOrderSpec(order []dsl.OrderByClause) orderSpec {
	s := orderSpec{
		fields: make([]string, 0, len(order)),
		desc:   make([]bool, 0, len(order)),
	}
	for _, ob := range order {
		if ob.Field == "" {
			continue
		}
		s.fields = append(s.fields, ob.Field)
		s.desc = append(s.desc, strings.EqualFold(ob.Dir, "desc"))
	}
	return s
}

// empty reports whether this spec would order nothing. Callers skip sorting
// entirely, which matches the old behaviour: a comparator that always returned
// false left a stable sort's input untouched.
func (s orderSpec) empty() bool { return len(s.fields) == 0 }

// keys reads the sort fields out of every row once. One flat backing array
// keeps this to two allocations rather than one per row.
func (s orderSpec) keys(rows []dsl.Row) [][]any {
	w := len(s.fields)
	if w == 0 {
		return nil
	}
	flat := make([]any, len(rows)*w)
	out := make([][]any, len(rows))
	for i, r := range rows {
		k := flat[i*w : (i+1)*w : (i+1)*w]
		for j, f := range s.fields {
			k[j] = r[f]
		}
		out[i] = k
	}
	return out
}

// compare orders two pre-extracted key tuples, returning a value with the same
// sign convention as compareValues.
func (s orderSpec) compare(a, b []any) int {
	for j := range s.fields {
		c := compareValues(a[j], b[j])
		if c == 0 {
			continue
		}
		if s.desc[j] {
			return -c
		}
		return c
	}
	return 0
}

// sortPerm returns the row indices ordered by this spec. Ties fall back to the
// original index, which makes an unstable sort.Slice produce exactly what
// sort.SliceStable did — without SliceStable's symMerge rotations, whose swap
// count carries an extra log factor.
func (s orderSpec) sortPerm(keys [][]any, n int) []int {
	perm := newPerm(n)
	sort.Slice(perm, func(a, b int) bool {
		ia, ib := perm[a], perm[b]
		if c := s.compare(keys[ia], keys[ib]); c != 0 {
			return c < 0
		}
		return ia < ib
	})
	return perm
}

func newPerm(n int) []int {
	perm := make([]int, n)
	for i := range perm {
		perm[i] = i
	}
	return perm
}

// sortPermRows orders whole rows by this spec, extracting keys itself.
//
// The single-field case gets a flat []any rather than the general [][]any.
// That matters: a slice-of-slices costs a 24-byte header per row, which was the
// largest single component of the extra memory this approach introduces, and
// ordering by one field is overwhelmingly the common case.
//
// Callers that sort index subsets of a larger set (window, fillNulls) cannot
// use this — they extract keys once for every row and sort per group.
func (s orderSpec) sortPermRows(rows []dsl.Row) []int {
	perm := newPerm(len(rows))
	if len(s.fields) == 1 {
		field, desc := s.fields[0], s.desc[0]
		keys := make([]any, len(rows))
		for i, r := range rows {
			keys[i] = r[field]
		}
		sort.Slice(perm, func(a, b int) bool {
			ia, ib := perm[a], perm[b]
			c := compareValues(keys[ia], keys[ib])
			if c == 0 {
				return ia < ib
			}
			if desc {
				return c > 0
			}
			return c < 0
		})
		return perm
	}
	return s.sortPerm(s.keys(rows), len(rows))
}
