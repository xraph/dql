package planner

import (
	"context"
	"fmt"
	"strings"

	"github.com/xraph/dql/dsl"
	"github.com/xraph/dql/internal/qhelp"
	"github.com/xraph/dql/scope"
)

// SchemaResolver resolves dataset names to column metadata.
// Defined as an interface to avoid import cycles with the schema package.
type SchemaResolver interface {
	ResolveDataset(ctx context.Context, workspaceID, projectID, name string) (*dsl.DatasetInfo, error)
}

// Planner builds a QueryPlan from a validated QueryDSL by resolving datasets
// and determining which operations to push down to SQL vs compute in-memory.
type Planner struct {
	schema SchemaResolver
	scope  scope.Scope
}

// NewPlanner creates a planner with the given schema resolver and the host's
// partition scope. The scope tells the planner which columns to look for on
// joined tables; it does not decide what they mean.
func NewPlanner(schema SchemaResolver, scope scope.Scope) *Planner {
	return &Planner{schema: schema, scope: scope}
}

// Plan resolves datasets and produces an execution plan using the planner's
// configured scope.
func (p *Planner) Plan(ctx context.Context, q *dsl.QueryDSL, workspaceID string) (*dsl.QueryPlan, error) {
	return p.PlanWithScope(ctx, q, workspaceID, p.scope)
}

// PlanWithScope resolves datasets and produces an execution plan using sc for
// join partition scoping. Callers whose ScopeFor depends on per-request
// identifiers (such as projectID) pass that request's scope here so conditional
// join-scoped columns are honoured.
func (p *Planner) PlanWithScope(ctx context.Context, q *dsl.QueryDSL, workspaceID string, sc scope.Scope) (*dsl.QueryPlan, error) {
	if err := qhelp.CheckWhereDepth(q.Where); err != nil {
		return nil, err
	}
	if err := qhelp.CheckWhereDepth(q.Having); err != nil {
		return nil, err
	}

	// Work on a deep copy so planning (e.g. _is_current injection on versioned
	// datasets) never mutates caller-owned QueryDSL instances.
	q = q.Clone()
	projectID := q.ProjectID

	// Resolve primary dataset
	info, err := p.schema.ResolveDataset(ctx, workspaceID, projectID, q.From.Dataset)
	if err != nil {
		return nil, fmt.Errorf("resolve dataset %q: %w", q.From.Dataset, err)
	}

	// Build column lookup for pushdown decisions
	rawColumns := make(map[string]bool, len(info.Columns))
	for _, col := range info.Columns {
		if col.IsRaw() {
			rawColumns[col.Name] = true
		}
	}

	// Build set of computed column names
	computedNames := make(map[string]bool, len(q.Computed))
	for _, c := range q.Computed {
		computedNames[c.Name] = true
	}

	plan := &dsl.QueryPlan{
		Dataset:     info,
		DatasetName: info.Name,
		TableName:   info.TableName,
	}

	// Determine which SELECT columns to push
	plan.PushedSelect = p.planSelect(q, rawColumns, computedNames)

	// For versioned datasets, auto-inject _is_current = true filter unless
	// the query already references version columns (user wants historical data).
	// Only inject when the _is_current column actually exists in the schema.
	if info.Versioned && rawColumns["_is_current"] && !referencesVersionColumn(q.Where) {
		isCurrentFilter := dsl.WhereClause{
			Field: "_is_current",
			Op:    "==",
			Value: true,
		}
		if q.Where != nil {
			q.Where = &dsl.WhereClause{
				And: []dsl.WhereClause{isCurrentFilter, *q.Where},
			}
		} else {
			q.Where = &isCurrentFilter
		}
	}

	// Determine which WHERE conditions to push vs keep in-memory
	if q.Where != nil {
		pushed, inMem := p.splitWhere(q.Where, rawColumns, computedNames)
		plan.PushedWhere = pushed
		if inMem {
			plan.InMemory = append(plan.InMemory, "filter_expr")
		}
	}

	// Plan JOINs — all dataset joins are pushed to SQL.
	// Track active table/alias names so multi-hop joins (A -> B -> C where C joins
	// on "b.id") resolve the left qualifier instead of hardcoding plan.TableName.
	aliasToSQL := map[string]string{
		q.From.Dataset: info.TableName,
		info.TableName: info.TableName,
	}
	for _, j := range q.Join {
		joinInfo, joinErr := p.schema.ResolveDataset(ctx, workspaceID, projectID, j.Dataset)
		if joinErr != nil {
			return nil, fmt.Errorf("resolve join dataset %q: %w", j.Dataset, joinErr)
		}

		alias := j.Alias
		if alias == "" {
			alias = joinInfo.TableName
		}

		onLeftTable := plan.TableName
		if idx := strings.LastIndex(j.On.Left, "."); idx != -1 {
			if resolved, ok := aliasToSQL[j.On.Left[:idx]]; ok {
				onLeftTable = resolved
			}
		}

		// Parse the on-columns: strip alias prefixes for SQL generation
		onLeft := stripAlias(j.On.Left)
		onRight := stripAlias(j.On.Right)

		// Record which of the host's join-scoping columns this table actually
		// carries. Without these predicates, out-of-scope rows in the joined
		// table could match.
		var joinScopeCols []string
		for _, scol := range sc.JoinScoped() {
			for _, col := range joinInfo.Columns {
				if col.Name == scol.Name {
					joinScopeCols = append(joinScopeCols, scol.Name)
					break
				}
			}
		}

		plan.Joins = append(plan.Joins, dsl.JoinPlan{
			TableName:    joinInfo.TableName,
			Alias:        alias,
			OnLeftTable:  onLeftTable,
			OnLeft:       onLeft,
			OnRight:      onRight,
			Type:         j.Type,
			ScopeColumns: joinScopeCols,
		})

		aliasToSQL[alias] = alias
		aliasToSQL[j.Dataset] = alias
		aliasToSQL[joinInfo.TableName] = alias

		// Add join table's raw columns to the known set
		for _, col := range joinInfo.Columns {
			if col.IsRaw() {
				rawColumns[alias+"."+col.Name] = true
				rawColumns[col.Name] = true // allow unqualified access too
			}
		}
	}

	// Plan GROUP BY — push if all group columns are raw
	allGroupRaw := true
	for _, g := range q.GroupBy {
		if !rawColumns[g] || computedNames[g] {
			allGroupRaw = false
			break
		}
	}

	// Plan aggregates — push all-or-nothing. Partially pushing SUM while keeping
	// MEDIAN or COUNT(*) in-memory would cause in-memory aggregation to run over
	// pre-grouped summary rows instead of raw rows.
	hasInMemoryFilter := qhelp.ContainsAny(plan.InMemory, "filter_expr")
	hasInMemoryAggs := false
	if len(q.Aggregate) > 0 {
		canPushAllAggs := allGroupRaw && !hasInMemoryFilter
		if canPushAllAggs {
			for _, agg := range q.Aggregate {
				if !isPushableRawAgg(agg, rawColumns, computedNames) {
					canPushAllAggs = false
					break
				}
			}
		}
		if canPushAllAggs {
			if len(q.GroupBy) > 0 {
				plan.PushedGroup = q.GroupBy
			}
			plan.PushedAggs = append(plan.PushedAggs, q.Aggregate...)
		} else {
			hasInMemoryAggs = true
			plan.InMemory = append(plan.InMemory, "aggregate")
		}
	} else if len(q.GroupBy) > 0 && allGroupRaw && !hasInMemoryFilter {
		plan.PushedGroup = q.GroupBy
	}

	// Plan HAVING — push only when GROUP BY / aggregates were pushed to SQL and
	// HAVING contains no DTL expressions.
	if q.Having != nil {
		plan.HasHaving = true
		if !hasInMemoryAggs && allGroupRaw && !hasInMemoryFilter && !qhelp.HasExprWhere(q.Having) {
			plan.PushedHaving = q.Having
		} else {
			plan.InMemory = append(plan.InMemory, "having")
		}
	}

	// Plan ORDER BY — push if ordering by raw columns and not after in-memory aggregation
	hasInMemorySort := false
	if len(q.OrderBy) > 0 && hasInMemoryAggs {
		hasInMemorySort = true
	} else {
		for _, o := range q.OrderBy {
			if o.Expr == "" && o.Field != "" && rawColumns[o.Field] && !computedNames[o.Field] {
				plan.PushedOrder = append(plan.PushedOrder, o)
			} else {
				hasInMemorySort = true
			}
		}
	}
	if hasInMemorySort {
		plan.PushedOrder = nil
		plan.InMemory = append(plan.InMemory, "sort")
	}

	// Plan computed columns and SELECT expressions (always in-memory)
	if len(q.Computed) > 0 {
		plan.InMemory = append(plan.InMemory, "computed_columns")
	}
	for _, s := range q.Select {
		if s.Expr != "" {
			plan.InMemory = append(plan.InMemory, "select_expr")
			break
		}
	}

	// Plan LIMIT/OFFSET — push only if no in-memory ops that change row count
	hasRowChangingOps := qhelp.ContainsAny(plan.InMemory, "filter_expr", "aggregate", "having")
	if !hasRowChangingOps {
		plan.PushedLimit = q.Limit
		plan.PushedOffset = q.Offset
	} else {
		if q.Limit != nil || q.Offset != nil {
			plan.InMemory = append(plan.InMemory, "paginate")
		}
	}

	// Build result column info
	plan.Columns = p.buildColumnInfo(q, info, rawColumns, computedNames)

	return plan, nil
}

// planSelect determines which columns to SELECT in the SQL query.
// We need all raw columns referenced in WHERE, ORDER BY, computed expressions,
// aggregates, and the final SELECT list.
func (p *Planner) planSelect(q *dsl.QueryDSL, rawColumns, computedNames map[string]bool) []string {
	// Any DTL expression in computed columns, SELECT, ORDER BY, WHERE, HAVING, or
	// aggregates may read arbitrary raw columns from the row, so fetch SELECT *.
	if hasRowExprs(q) {
		return nil
	}

	needed := make(map[string]bool)

	// Columns from SELECT — wildcard means select all
	for _, s := range q.Select {
		if s.Field == "*" {
			return nil // SELECT * — no column restriction
		}
		if s.Field != "" && rawColumns[s.Field] && !computedNames[s.Field] {
			needed[s.Field] = true
		}
	}

	// Columns from GROUP BY
	for _, g := range q.GroupBy {
		if rawColumns[g] {
			needed[g] = true
		}
	}

	// Columns from aggregate fields
	for _, a := range q.Aggregate {
		if a.Field != "" && a.Field != "*" && rawColumns[a.Field] {
			needed[a.Field] = true
		}
	}

	// Columns from ORDER BY
	for _, o := range q.OrderBy {
		if o.Field != "" && rawColumns[o.Field] && !computedNames[o.Field] {
			needed[o.Field] = true
		}
	}

	// Also select all if the select list is empty (user wants everything)
	if len(q.Select) == 0 && len(q.Aggregate) == 0 {
		return nil
	}

	if len(needed) == 0 && len(q.Aggregate) > 0 {
		// e.g. COUNT(*) without GROUP BY — PushedAggs handles the SELECT list;
		// if aggregates fall back to in-memory, SELECT * keeps row count intact.
		return nil
	}

	result := make([]string, 0, len(needed))
	for col := range needed {
		result = append(result, col)
	}
	return result
}

func isPushableRawAgg(agg dsl.AggregateClause, rawColumns, computedNames map[string]bool) bool {
	if !agg.IsPushable() {
		return false
	}
	if strings.EqualFold(agg.Fn, "COUNT") && (agg.Field == "" || agg.Field == "*") {
		return true
	}
	return agg.Field != "" && rawColumns[agg.Field] && !computedNames[agg.Field]
}

func hasRowExprs(q *dsl.QueryDSL) bool {
	if len(q.Computed) > 0 || qhelp.HasExprWhere(q.Where) || qhelp.HasExprWhere(q.Having) {
		return true
	}
	for _, s := range q.Select {
		if s.Expr != "" {
			return true
		}
	}
	for _, o := range q.OrderBy {
		if o.Expr != "" {
			return true
		}
	}
	for _, a := range q.Aggregate {
		if a.Expr != "" {
			return true
		}
		fn := strings.ToUpper(a.Fn)
		if fn == "COUNTIF" || fn == "SUMIF" || fn == "EXPR" {
			return true
		}
	}
	return false
}

// splitWhere separates a WHERE clause into pushable (SQL) and in-memory parts.
// Returns the pushable clause (may be nil) and whether in-memory filtering is needed.
func (p *Planner) splitWhere(w *dsl.WhereClause, rawColumns, computedNames map[string]bool) (*dsl.WhereClause, bool) {
	if w == nil {
		return nil, false
	}

	// DTL expression → always in-memory
	if w.IsExpr() {
		return nil, true
	}

	// Simple condition
	if w.IsSimple() {
		// If field references a computed column, can't push
		if computedNames[w.Field] {
			return nil, true
		}
		// If field is a raw column, push to SQL
		if rawColumns[w.Field] || w.Field == "workspace_id" || w.Field == "project_id" {
			return w, false
		}
		// Unknown column — still push and let DB report the error
		return w, false
	}

	// AND compound: push as much as possible
	if len(w.And) > 0 {
		var pushed []dsl.WhereClause
		needsInMem := false
		for i := range w.And {
			p, inMem := p.splitWhere(&w.And[i], rawColumns, computedNames)
			if p != nil {
				pushed = append(pushed, *p)
			}
			if inMem {
				needsInMem = true
			}
		}
		var result *dsl.WhereClause
		if len(pushed) > 0 {
			result = &dsl.WhereClause{And: pushed}
		}
		return result, needsInMem
	}

	// OR compound: can only push if ALL conditions are pushable
	if len(w.Or) > 0 {
		var pushed []dsl.WhereClause
		for i := range w.Or {
			p, inMem := p.splitWhere(&w.Or[i], rawColumns, computedNames)
			if inMem || p == nil {
				// Can't partially push OR — keep entire thing in-memory
				return nil, true
			}
			pushed = append(pushed, *p)
		}
		return &dsl.WhereClause{Or: pushed}, false
	}

	// NOT
	if w.Not != nil {
		p, inMem := p.splitWhere(w.Not, rawColumns, computedNames)
		if inMem || p == nil {
			return nil, true
		}
		return &dsl.WhereClause{Not: p}, false
	}

	return w, false
}

// buildColumnInfo constructs the expected result columns.
func (p *Planner) buildColumnInfo(q *dsl.QueryDSL, info *dsl.DatasetInfo, rawColumns, computedNames map[string]bool) []dsl.ColumnInfo {
	var cols []dsl.ColumnInfo

	// If we have aggregates, output is: group_by columns + aggregate aliases
	if len(q.Aggregate) > 0 {
		for _, g := range q.GroupBy {
			colType := "string"
			for _, cm := range info.Columns {
				if cm.Name == g {
					colType = cm.Type
					break
				}
			}
			cols = append(cols, dsl.ColumnInfo{Name: g, Type: colType, Source: "raw"})
		}
		for _, a := range q.Aggregate {
			cols = append(cols, dsl.ColumnInfo{Name: a.As, Type: "number", Source: "aggregate"})
		}
		return cols
	}

	// Otherwise build from SELECT list (or all raw columns if no select)
	if len(q.Select) > 0 {
		for _, s := range q.Select {
			name := s.OutputName()
			source := "raw"
			colType := "any"
			if s.Expr != "" {
				source = "computed"
			} else if computedNames[s.Field] {
				source = "computed"
			} else {
				for _, cm := range info.Columns {
					if cm.Name == s.Field {
						colType = cm.Type
						break
					}
				}
			}
			cols = append(cols, dsl.ColumnInfo{Name: name, Type: colType, Source: source})
		}
	} else {
		// SELECT * — all raw columns
		for _, cm := range info.Columns {
			if cm.IsRaw() {
				cols = append(cols, dsl.ColumnInfo{Name: cm.Name, Type: cm.Type, Source: "raw"})
			}
		}
	}

	// Add computed columns
	for _, c := range q.Computed {
		cols = append(cols, dsl.ColumnInfo{Name: c.Name, Type: "any", Source: "computed"})
	}

	return cols
}

// --- Helpers ---

// stripAlias removes a "alias." prefix from a column reference.
// e.g., "meta.id" → "id", "sensor_id" → "sensor_id"
func stripAlias(ref string) string {
	if idx := strings.LastIndex(ref, "."); idx != -1 {
		return ref[idx+1:]
	}
	return ref
}

// referencesVersionColumn checks whether a WHERE clause tree references
// any version-tracking columns (_version, _is_current). If so, the user
// is explicitly querying historical data and we should not auto-inject
// the _is_current filter.
func referencesVersionColumn(w *dsl.WhereClause) bool {
	return referencesVersionColumnDepth(w, 0)
}

func referencesVersionColumnDepth(w *dsl.WhereClause, depth int) bool {
	if w == nil || depth > qhelp.MaxWhereDepth {
		return false
	}
	if w.Field == "_version" || w.Field == "_is_current" ||
		w.Field == "_committed_at" || w.Field == "_committed_by" {
		return true
	}
	for i := range w.And {
		if referencesVersionColumnDepth(&w.And[i], depth+1) {
			return true
		}
	}
	for i := range w.Or {
		if referencesVersionColumnDepth(&w.Or[i], depth+1) {
			return true
		}
	}
	if w.Not != nil && referencesVersionColumnDepth(w.Not, depth+1) {
		return true
	}
	return false
}
