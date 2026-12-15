package processor

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/xraph/dql/dsl"
	"github.com/xraph/dql/internal/qhelp"
	"github.com/xraph/dql/sheet"
)

// ExprEvaluator evaluates DTL expressions against a row of data.
// Defined as an interface to decouple from the function registry.
type ExprEvaluator interface {
	Eval(ctx context.Context, expr string, row map[string]any) (any, error)
}

// Processor handles post-SQL in-memory operations: computed columns,
// expression-based filtering, sorting, and projection.
type Processor struct {
	eval     ExprEvaluator
	compiler sheet.ExprCompiler
}

// NewProcessor creates a processor with the given expression evaluator.
// If eval also implements sheet.ExprCompiler, expressions are automatically
// compiled once per query stage rather than re-parsed per row.
func NewProcessor(eval ExprEvaluator) *Processor {
	p := &Processor{eval: eval}
	if c, ok := eval.(sheet.ExprCompiler); ok {
		p.compiler = c
	}
	return p
}

// SetExprCompiler wires an optional expression compiler so expressions are
// compiled once per query instead of re-parsed on every row.
func (p *Processor) SetExprCompiler(c sheet.ExprCompiler) {
	p.compiler = c
}

type exprSession struct {
	eval     ExprEvaluator
	compiler sheet.ExprCompiler
	cache    map[string]sheet.CompiledExpr
}

func (p *Processor) newExprSession() *exprSession {
	return &exprSession{
		eval:     p.eval,
		compiler: p.compiler,
	}
}

func (s *exprSession) available() bool {
	return s.compiler != nil || s.eval != nil
}

func (s *exprSession) evalRow(ctx context.Context, expr string, row map[string]any) (any, error) {
	if s.compiler != nil {
		if s.cache == nil {
			s.cache = make(map[string]sheet.CompiledExpr, 4)
		}
		ce, ok := s.cache[expr]
		if !ok {
			var err error
			ce, err = s.compiler.Compile(expr)
			if err != nil {
				return nil, err
			}
			s.cache[expr] = ce
		}
		return ce.Eval(ctx, row)
	}
	if s.eval == nil {
		return nil, fmt.Errorf("expression evaluator not available")
	}
	return s.eval.Eval(ctx, expr, row)
}

func (s *exprSession) rowEvalFunc() qhelp.RowEvalFunc {
	if !s.available() {
		return nil
	}
	return s.evalRow
}

// Process applies in-memory operations to raw database rows based on the query plan.
func (p *Processor) Process(ctx context.Context, plan *dsl.QueryPlan, q *dsl.QueryDSL, rows []dsl.Row) (*dsl.QueryResult, error) {
	var err error
	sess := p.newExprSession()

	// 1. Evaluate computed columns
	if len(q.Computed) > 0 {
		rows, err = p.evalComputedColumns(ctx, sess, q.Computed, rows)
		if err != nil {
			return nil, fmt.Errorf("computed columns: %w", err)
		}
	}

	// 2. Expression-based WHERE filtering (not pushed to SQL)
	if q.Where != nil && qhelp.HasExprWhere(q.Where) {
		rows, err = p.filterByExpr(ctx, sess, q.Where, rows)
		if err != nil {
			return nil, fmt.Errorf("expression filter: %w", err)
		}
	}

	// 3. In-memory aggregation (if not pushed to SQL)
	if qhelp.ContainsAny(plan.InMemory, "aggregate") {
		rows, err = p.aggregate(ctx, sess, q, rows)
		if err != nil {
			return nil, fmt.Errorf("aggregation: %w", err)
		}
	}

	// 4. In-memory HAVING filter
	if qhelp.ContainsAny(plan.InMemory, "having") && q.Having != nil {
		rows, err = p.filterByExpr(ctx, sess, q.Having, rows)
		if err != nil {
			return nil, fmt.Errorf("having filter: %w", err)
		}
	}

	// 5. In-memory sort
	if qhelp.ContainsAny(plan.InMemory, "sort") {
		rows, err = p.sortRows(ctx, sess, q.OrderBy, rows)
		if err != nil {
			return nil, fmt.Errorf("sort: %w", err)
		}
	}

	// 6. In-memory pagination
	total := len(rows)
	if qhelp.ContainsAny(plan.InMemory, "paginate") {
		rows = p.paginate(q, rows)
	}

	// 7. Select projection — keep only requested columns (and evaluate SelectField.Expr)
	if len(q.Select) > 0 && len(q.Aggregate) == 0 && !isWildcardSelect(q.Select) {
		rows, err = p.project(ctx, sess, q, rows)
		if err != nil {
			return nil, fmt.Errorf("select projection: %w", err)
		}
	}

	return &dsl.QueryResult{
		Rows:    rows,
		Columns: plan.Columns,
		Total:   &total,
	}, nil
}

func (p *Processor) evalComputedColumns(ctx context.Context, sess *exprSession, computed []dsl.ComputedColumn, rows []dsl.Row) ([]dsl.Row, error) {
	if !sess.available() {
		return nil, fmt.Errorf("expression evaluator not available")
	}

	for i, row := range rows {
		for _, c := range computed {
			val, err := sess.evalRow(ctx, c.Expr, row)
			if err != nil {
				return nil, fmt.Errorf("row %d, column %q: %w", i, c.Name, err)
			}
			row[c.Name] = val
		}
	}
	return rows, nil
}

func (p *Processor) filterByExpr(ctx context.Context, sess *exprSession, w *dsl.WhereClause, rows []dsl.Row) ([]dsl.Row, error) {
	if w == nil {
		return rows, nil
	}
	if err := qhelp.CheckWhereDepth(w); err != nil {
		return nil, err
	}

	result := make([]dsl.Row, 0, len(rows))
	for _, row := range rows {
		match, err := p.evalWhereExprDepth(ctx, sess, w, row, 0)
		if err != nil {
			return nil, err
		}
		if match {
			result = append(result, row)
		}
	}
	return result, nil
}

func (p *Processor) evalWhereExprDepth(ctx context.Context, sess *exprSession, w *dsl.WhereClause, row dsl.Row, depth int) (bool, error) {
	if w == nil {
		return true, nil
	}
	if depth > qhelp.MaxWhereDepth {
		return false, fmt.Errorf("where clause exceeds maximum nesting depth (%d)", qhelp.MaxWhereDepth)
	}

	if w.IsExpr() {
		val, err := sess.evalRow(ctx, w.Expr, row)
		if err != nil {
			return false, err
		}
		return toBool(val), nil
	}

	if w.IsSimple() {
		return evalSimpleCondition(w, row), nil
	}

	if len(w.And) > 0 {
		for i := range w.And {
			match, err := p.evalWhereExprDepth(ctx, sess, &w.And[i], row, depth+1)
			if err != nil {
				return false, err
			}
			if !match {
				return false, nil
			}
		}
		return true, nil
	}

	if len(w.Or) > 0 {
		for i := range w.Or {
			match, err := p.evalWhereExprDepth(ctx, sess, &w.Or[i], row, depth+1)
			if err != nil {
				return false, err
			}
			if match {
				return true, nil
			}
		}
		return false, nil
	}

	if w.Not != nil {
		match, err := p.evalWhereExprDepth(ctx, sess, w.Not, row, depth+1)
		if err != nil {
			return false, err
		}
		return !match, nil
	}

	return true, nil
}

func evalSimpleCondition(w *dsl.WhereClause, row dsl.Row) bool {
	return qhelp.EvalSimpleCondition(w, row)
}

func (p *Processor) aggregate(ctx context.Context, sess *exprSession, q *dsl.QueryDSL, rows []dsl.Row) ([]dsl.Row, error) {
	evalFn := sess.rowEvalFunc()
	if len(q.GroupBy) == 0 && len(q.Aggregate) > 0 {
		result := make(dsl.Row, len(q.Aggregate))
		for _, agg := range q.Aggregate {
			val, err := qhelp.ComputeAggregate(ctx, agg, rows, result, evalFn)
			if err != nil {
				return nil, err
			}
			result[agg.As] = val
		}
		return []dsl.Row{result}, nil
	}

	groups := make(map[string][]dsl.Row)
	groupOrder := make([]string, 0)
	for _, row := range rows {
		key := groupKey(q.GroupBy, row)
		if _, exists := groups[key]; !exists {
			groupOrder = append(groupOrder, key)
		}
		groups[key] = append(groups[key], row)
	}

	result := make([]dsl.Row, 0, len(groups))
	for _, key := range groupOrder {
		groupRows := groups[key]
		outRow := make(dsl.Row, len(q.GroupBy)+len(q.Aggregate))

		for _, col := range q.GroupBy {
			outRow[col] = groupRows[0][col]
		}

		for _, agg := range q.Aggregate {
			val, err := qhelp.ComputeAggregate(ctx, agg, groupRows, outRow, evalFn)
			if err != nil {
				return nil, err
			}
			outRow[agg.As] = val
		}

		result = append(result, outRow)
	}

	return result, nil
}

func computeAggregate(agg dsl.AggregateClause, rows []dsl.Row) any {
	v, _ := qhelp.ComputeAggregate(context.Background(), agg, rows, nil, nil)
	return v
}

func (p *Processor) sortRows(ctx context.Context, sess *exprSession, orderBy []dsl.OrderByClause, rows []dsl.Row) ([]dsl.Row, error) {
	if len(orderBy) == 0 || len(rows) <= 1 {
		return rows, nil
	}

	w := len(orderBy)
	desc := make([]bool, w)
	hasExpr := false
	for j, o := range orderBy {
		desc[j] = strings.EqualFold(o.Dir, "desc")
		if o.Expr != "" {
			hasExpr = true
		}
	}

	// Fast path: plain field sorting runs in-place without materializing key matrices.
	if !hasExpr {
		sort.SliceStable(rows, func(i, k int) bool {
			for j, o := range orderBy {
				cmp := compareValues(rows[i][o.Field], rows[k][o.Field])
				if cmp == 0 {
					continue
				}
				if desc[j] {
					return cmp > 0
				}
				return cmp < 0
			}
			return false
		})
		return rows, nil
	}

	flat := make([]any, len(rows)*w)
	keys := make([][]any, len(rows))

	for i, row := range rows {
		rk := flat[i*w : (i+1)*w : (i+1)*w]
		for j, o := range orderBy {
			if o.Expr != "" {
				if !sess.available() {
					return nil, fmt.Errorf("order_by[%d]: expression evaluator not available", j)
				}
				v, err := sess.evalRow(ctx, o.Expr, row)
				if err != nil {
					return nil, fmt.Errorf("order_by[%d] row %d: %w", j, i, err)
				}
				rk[j] = v
			} else if o.Field != "" {
				rk[j] = row[o.Field]
			}
		}
		keys[i] = rk
	}

	perm := make([]int, len(rows))
	for i := range perm {
		perm[i] = i
	}
	sort.Slice(perm, func(a, b int) bool {
		ia, ib := perm[a], perm[b]
		for j := 0; j < w; j++ {
			cmp := compareValues(keys[ia][j], keys[ib][j])
			if cmp == 0 {
				continue
			}
			if desc[j] {
				return cmp > 0
			}
			return cmp < 0
		}
		return ia < ib
	})

	out := make([]dsl.Row, len(rows))
	for i, idx := range perm {
		out[i] = rows[idx]
	}
	return out, nil
}

func (p *Processor) paginate(q *dsl.QueryDSL, rows []dsl.Row) []dsl.Row {
	offset := 0
	if q.Offset != nil {
		offset = *q.Offset
	}
	if offset > len(rows) {
		return nil
	}
	rows = rows[offset:]

	if q.Limit != nil && *q.Limit < len(rows) {
		rows = rows[:*q.Limit]
	}

	return rows
}

func isWildcardSelect(sel []dsl.SelectField) bool {
	for _, s := range sel {
		if s.Field == "*" {
			return true
		}
	}
	return false
}

func (p *Processor) project(ctx context.Context, sess *exprSession, q *dsl.QueryDSL, rows []dsl.Row) ([]dsl.Row, error) {
	if isWildcardSelect(q.Select) {
		return rows, nil
	}

	type projSpec struct {
		from string
		expr string
		to   string
	}
	specs := make([]projSpec, 0, len(q.Select)+len(q.Computed))
	for _, s := range q.Select {
		to := s.OutputName()
		if s.Expr != "" {
			if !sess.available() {
				return nil, fmt.Errorf("select %q: expression evaluator not available", to)
			}
			specs = append(specs, projSpec{expr: s.Expr, to: to})
			continue
		}
		from := s.Field
		if from == "" {
			from = s.As
		}
		specs = append(specs, projSpec{from: from, to: to})
	}

	for _, c := range q.Computed {
		found := false
		for _, sp := range specs {
			if sp.from == c.Name || sp.to == c.Name {
				found = true
				break
			}
		}
		if !found {
			specs = append(specs, projSpec{from: c.Name, to: c.Name})
		}
	}

	result := make([]dsl.Row, 0, len(rows))
	for i, row := range rows {
		out := make(dsl.Row, len(specs))
		for _, sp := range specs {
			if sp.expr != "" {
				v, err := sess.evalRow(ctx, sp.expr, row)
				if err != nil {
					return nil, fmt.Errorf("row %d, select %q: %w", i, sp.to, err)
				}
				out[sp.to] = v
				continue
			}
			if v, ok := row[sp.from]; ok {
				out[sp.to] = v
			}
		}
		result = append(result, out)
	}
	return result, nil
}

func groupKey(groupBy []string, row dsl.Row) string { return qhelp.GroupKey(groupBy, row) }
func toFloat(v any) float64                         { return qhelp.ToFloat(v) }
func toBool(v any) bool                             { return qhelp.ToBool(v) }
func compareValues(a, b any) int                    { return qhelp.CompareValues(a, b) }
func isNumeric(v any) bool                          { return qhelp.IsNumeric(v) }
func valueIn(val, list any) bool                    { return qhelp.ValueIn(val, list) }

// FilterRows applies a full WHERE tree (simple/AND/OR/NOT/expr) in memory.
func (p *Processor) FilterRows(ctx context.Context, w *dsl.WhereClause, rows []dsl.Row) ([]dsl.Row, error) {
	return p.filterByExpr(ctx, p.newExprSession(), w, rows)
}

// ProcessInMemory runs the classic post-source pipeline entirely in memory
// over rows that did not come from SQL (app sources).
func (p *Processor) ProcessInMemory(ctx context.Context, q *dsl.QueryDSL, rows []dsl.Row, applyWhere bool) (*dsl.QueryResult, error) {
	var err error
	sess := p.newExprSession()

	if len(q.Computed) > 0 {
		if rows, err = p.evalComputedColumns(ctx, sess, q.Computed, rows); err != nil {
			return nil, fmt.Errorf("computed columns: %w", err)
		}
	}
	if applyWhere && q.Where != nil {
		if rows, err = p.filterByExpr(ctx, sess, q.Where, rows); err != nil {
			return nil, fmt.Errorf("where filter: %w", err)
		}
	}
	if len(q.Aggregate) > 0 {
		if rows, err = p.aggregate(ctx, sess, q, rows); err != nil {
			return nil, fmt.Errorf("aggregation: %w", err)
		}
	}
	if q.Having != nil {
		if rows, err = p.filterByExpr(ctx, sess, q.Having, rows); err != nil {
			return nil, fmt.Errorf("having filter: %w", err)
		}
	}
	rows, err = p.sortRows(ctx, sess, q.OrderBy, rows)
	if err != nil {
		return nil, fmt.Errorf("sort: %w", err)
	}

	total := len(rows)
	rows = p.paginate(q, rows)

	if len(q.Select) > 0 && len(q.Aggregate) == 0 && !isWildcardSelect(q.Select) {
		rows, err = p.project(ctx, sess, q, rows)
		if err != nil {
			return nil, fmt.Errorf("select projection: %w", err)
		}
	}

	return &dsl.QueryResult{Rows: rows, Total: &total}, nil
}
