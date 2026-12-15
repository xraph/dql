package exec

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/xraph/dql/dsl"
	"github.com/xraph/dql/expand"
	"github.com/xraph/dql/parser"
	"github.com/xraph/dql/planner"
	"github.com/xraph/dql/processor"
	"github.com/xraph/dql/scope"
	"github.com/xraph/dql/sqlgen"

	"github.com/xraph/dql/pipe"
	"github.com/xraph/dql/sheet"
)

// EngineConfig holds configuration for the query engine.
type EngineConfig struct {
	// ScopeFor maps a caller's partition identifiers to the Scope the planner
	// and generator apply. Supplied by the embedder, because what partitions
	// its data is its own model — see package scope.
	//
	// Required: a nil ScopeFor is refused at construction rather than silently
	// producing SQL that spans every partition.
	ScopeFor func(primary, secondary string) scope.Scope

	DefaultLimit int
	MaxLimit     int
	// PipeDisabled, when true, causes Execute/Explain to reject queries with
	// mode == "pipe". Defaults to false (pipe enabled). Defined as a negative
	// flag so the zero value matches the default-on behaviour.
	PipeDisabled bool
	// PipeMaxStages caps the number of stages in a single pipe query (default 32).
	PipeMaxStages int
	// PipeMaxRows caps the number of rows held in memory between the pushed
	// prefix and the in-memory tail (default 100_000).
	PipeMaxRows int
}

// Engine orchestrates the query execution pipeline:
// parse -> plan -> generate SQL -> execute -> post-process.
type Engine struct {
	db        SQLQuerier
	planner   *planner.Planner
	processor *processor.Processor
	expander  *expand.Expander
	pipeExec  *pipe.Executor
	config    EngineConfig
}

// SetExpander attaches an optional reference expander for _meta enrichment.
func (e *Engine) SetExpander(exp *expand.Expander) { e.expander = exp }

// SetFunctionRegistry wires the function extension's registry into the pipe
// OpContext so the callFunction op can invoke DTL functions.
func (e *Engine) SetFunctionRegistry(reg pipe.FunctionRegistry) {
	if e.pipeExec == nil {
		return
	}
	e.pipeExec.OpContext().Registry = reg
}

// SetAppCaller wires the runtime extension's CallApp into the pipe OpContext
// so the callApp op can invoke managed apps.
func (e *Engine) SetAppCaller(caller pipe.AppCaller) {
	if e.pipeExec == nil {
		return
	}
	e.pipeExec.OpContext().AppCaller = caller
}

// SetFormulaComputer wires the formula extension's Manager into the pipe
// OpContext so compute(kind:formula) can evaluate Excel-style formulas.
func (e *Engine) SetFormulaComputer(c pipe.FormulaComputer) {
	if e.pipeExec == nil {
		return
	}
	e.pipeExec.OpContext().Formula = c
}

// SetExprCompiler wires the host's expression compiler into both the classic
// Processor and the pipe OpContext so expressions are compiled once per stage.
func (e *Engine) SetExprCompiler(c sheet.ExprCompiler) {
	if e.processor != nil {
		e.processor.SetExprCompiler(c)
	}
	if e.pipeExec != nil {
		e.pipeExec.OpContext().ExprCompiler = c
	}
}

// SetSheetFuncs wires the host's own reduce kernels into the pipe OpContext.
//
// Optional, and not a vocabulary: a sheet may already name any aggregate the
// expression language has. Registering a kernel gives that aggregate a typed
// scan instead of a boxed one, and lets it be delegated to the source when it
// names a SQL spelling. See sheet.Registry.
func (e *Engine) SetSheetFuncs(r *sheet.Registry) {
	if e.pipeExec == nil {
		return
	}
	e.pipeExec.OpContext().SheetFuncs = r
}

// SetAlgorithmRegistry wires the algorithm extension's catalog into the pipe
// OpContext so the algo op can resolve algorithms by name.
func (e *Engine) SetAlgorithmRegistry(reg pipe.AlgorithmRegistry) {
	if e.pipeExec == nil {
		return
	}
	e.pipeExec.OpContext().Algorithms = reg
}

// ExecutePipeDetailed runs a pipe-mode query and returns the result along
// with the plan and a row snapshot taken after the last side-effecting op,
// so live subscriptions can replay the safe tail without re-triggering
// external effects. Errors when q.Mode != "pipe".
func (e *Engine) ExecutePipeDetailed(ctx context.Context, q *dsl.QueryDSL, workspaceID, projectID string) (*pipe.ExecResult, error) {
	if !q.IsPipeMode() {
		return nil, fmt.Errorf("ExecutePipeDetailed: query is not in pipe mode")
	}
	if e.config.PipeDisabled {
		return nil, fmt.Errorf("pipe-mode queries are disabled in this engine configuration")
	}
	return e.pipeExec.ExecuteDetailed(ctx, q, workspaceID, projectID)
}

// ReExecutePipeFromStage runs the live-safe tail of a pipe plan starting
// from the given primed snapshot. Intended for live-subscription replay.
func (e *Engine) ReExecutePipeFromStage(ctx context.Context, plan *pipe.PipePlan, primedAt int, primedRows []dsl.Row, primedOutputs map[string][]dsl.Row, workspaceID, projectID string) (*dsl.QueryResult, error) {
	return e.pipeExec.ExecuteFromStage(ctx, plan, primedAt, primedRows, primedOutputs, workspaceID, projectID)
}

// PlanPipeOnly builds the pipe plan without executing anything. Used by the
// routing layer to split an app-source pipe into pushed prefix + tail.
func (e *Engine) PlanPipeOnly(q *dsl.QueryDSL) (*pipe.PipePlan, error) {
	if e.config.PipeDisabled {
		return nil, fmt.Errorf("pipe-mode queries are disabled in this engine configuration")
	}
	return pipe.PlanPipe(q, e.pipeExec.OpContext())
}

// ExecutePipeDetailedOnRows runs a planned pipe's tail over an externally
// sourced prefix result (app sources).
func (e *Engine) ExecutePipeDetailedOnRows(ctx context.Context, q *dsl.QueryDSL, plan *pipe.PipePlan, prefix *dsl.QueryResult, workspaceID, projectID string) (*pipe.ExecResult, error) {
	if e.config.PipeDisabled {
		return nil, fmt.Errorf("pipe-mode queries are disabled in this engine configuration")
	}
	return e.pipeExec.ExecuteDetailedOnRows(ctx, q, plan, prefix, workspaceID, projectID)
}

// PipeRowCap exposes the max intermediate row count so callers shaping a
// pushed prefix can apply the same ceiling the executor enforces.
func (e *Engine) PipeRowCap() int { return e.config.PipeMaxRows }

// NewEngine creates a query engine with all dependencies.
func NewEngine(db SQLQuerier, schema planner.SchemaResolver, eval processor.ExprEvaluator, config EngineConfig) *Engine {
	if config.DefaultLimit <= 0 {
		config.DefaultLimit = 100
	}
	if config.MaxLimit <= 0 {
		config.MaxLimit = 10000
	}
	if config.ScopeFor == nil {
		// Refused rather than defaulted. An unscoped default would silently
		// return rows from every partition; an embedder that genuinely wants
		// that passes a ScopeFor returning scope.Scope{}.
		panic("dql/exec: EngineConfig.ScopeFor is required — return scope.Scope{} to run unpartitioned")
	}

	eng := &Engine{
		db:        db,
		planner:   planner.NewPlanner(schema, config.ScopeFor("", "")),
		processor: processor.NewProcessor(eval),
		config:    config,
	}
	eng.pipeExec = pipe.NewExecutor(
		&classicEngineAdapter{eng: eng},
		&pipe.OpContext{Eval: pipeEvalAdapter{eval: eval}},
		pipe.ExecutorConfig{MaxStages: config.PipeMaxStages, MaxRows: config.PipeMaxRows},
	)
	if c, ok := eval.(sheet.ExprCompiler); ok {
		eng.SetExprCompiler(c)
	}
	return eng
}

// classicEngineAdapter exposes the classic Execute path to the pipe executor.
type classicEngineAdapter struct{ eng *Engine }

func (a *classicEngineAdapter) Execute(ctx context.Context, q *dsl.QueryDSL, workspaceID, projectID string) (*dsl.QueryResult, error) {
	return a.eng.executeClassicWithOpts(ctx, q, workspaceID, projectID, false, a.eng.pipeMaxLimit())
}

func (e *Engine) pipeMaxLimit() int {
	maxLim := e.config.MaxLimit
	if e.config.PipeMaxRows > maxLim {
		maxLim = e.config.PipeMaxRows
	}
	if e.config.PipeMaxRows <= 0 && 100000 > maxLim {
		maxLim = 100000
	}
	return maxLim
}

// pipeEvalAdapter is a zero-value-safe adapter: when eval is nil, Eval returns
// a clear error at call time rather than panicking.
type pipeEvalAdapter struct{ eval processor.ExprEvaluator }

func (a pipeEvalAdapter) Eval(ctx context.Context, expr string, row map[string]any) (any, error) {
	if a.eval == nil {
		return nil, fmt.Errorf("expression evaluator not available (function extension missing)")
	}
	return a.eval.Eval(ctx, expr, row)
}

// Execute runs a query and returns the result.
func (e *Engine) Execute(ctx context.Context, q *dsl.QueryDSL, workspaceID, projectID string) (*dsl.QueryResult, error) {
	if q.IsPipeMode() {
		if e.config.PipeDisabled {
			return nil, fmt.Errorf("pipe-mode queries are disabled in this engine configuration")
		}
		return e.pipeExec.Execute(ctx, q, workspaceID, projectID)
	}
	return e.executeClassic(ctx, q, workspaceID, projectID)
}

// executeClassic runs the classic (non-pipe) path end-to-end.
func (e *Engine) executeClassic(ctx context.Context, q *dsl.QueryDSL, workspaceID, projectID string) (*dsl.QueryResult, error) {
	return e.executeClassicWithOpts(ctx, q, workspaceID, projectID, true, e.config.MaxLimit)
}

func (e *Engine) executeClassicWithOpts(ctx context.Context, q *dsl.QueryDSL, workspaceID, projectID string, probeHasMore bool, maxLimit int) (*dsl.QueryResult, error) {
	start := time.Now()

	// Clone before mutating defaults/normalizers so callers can safely share or
	// reuse *dsl.QueryDSL across concurrent requests.
	q = q.Clone()
	parser.ResolveParameters(q)

	// Apply defaults and normalize
	e.applyDefaultsWithMax(q, maxLimit)
	parser.NormalizeAggregateFns(q)
	parser.NormalizeOrderDir(q)

	sc := e.config.ScopeFor(workspaceID, projectID)

	// Build execution plan
	plan, err := e.planner.PlanWithScope(ctx, q, workspaceID, sc)
	if err != nil {
		return nil, fmt.Errorf("plan: %w", err)
	}

	// Probe limit+1 on SQL-pushed pagination so HasMore accurately detects
	// whether more rows exist past the page without issuing a second COUNT query.
	sqlPushedLimit := 0
	probing := false
	if plan.PushedLimit != nil && *plan.PushedLimit > 0 {
		sqlPushedLimit = *plan.PushedLimit
		if probeHasMore {
			probe := sqlPushedLimit + 1
			plan.PushedLimit = &probe
			probing = true
		}
	}

	// Generate SQL
	sqlStr, params, err := sqlgen.GenerateSQL(plan, sc)
	if err != nil {
		return nil, fmt.Errorf("generate SQL: %w", err)
	}
	if probing {
		// Restore plan.PushedLimit to the logical limit after generating SQL.
		orig := sqlPushedLimit
		plan.PushedLimit = &orig
	}

	// Execute SQL
	rows, rowsScanned, err := e.executeSQL(ctx, sqlStr, params)
	if err != nil {
		return nil, fmt.Errorf("execute SQL: %w", err)
	}

	hasMoreFromProbe := false
	if probing && len(rows) > sqlPushedLimit {
		hasMoreFromProbe = true
		rows = rows[:sqlPushedLimit]
	}

	// Post-process (computed columns, in-memory filtering, sorting, pagination)
	result, err := e.processor.Process(ctx, plan, q, rows)
	if err != nil {
		return nil, fmt.Errorf("process: %w", err)
	}

	// Enrich reference columns with _meta (opt-in via "expand" in the DSL)
	if q.Expand != nil && e.expander != nil {
		if err := e.expander.Expand(ctx, result, q.Expand, plan.Dataset); err != nil {
			return nil, fmt.Errorf("expand: %w", err)
		}
	}

	// Build stats
	result.Stats = dsl.QueryStats{
		ExecutionMs:  time.Since(start).Milliseconds(),
		RowsScanned:  rowsScanned,
		RowsReturned: len(result.Rows),
		Sources:      []string{plan.TableName},
	}

	// Populate pagination metadata from query limit/offset
	if q.Limit != nil && *q.Limit > 0 {
		limit := *q.Limit
		offset := 0
		if q.Offset != nil {
			offset = *q.Offset
		}
		page := (offset / limit) + 1
		result.Page = &page
		result.PageSize = &limit

		if sqlPushedLimit > 0 && probeHasMore {
			result.HasMore = hasMoreFromProbe
			switch {
			case hasMoreFromProbe:
				// True total exceeds offset+limit and was not counted in SQL;
				// leave Total nil rather than falsely reporting len(page).
				result.Total = nil
			case offset == 0:
				t := len(result.Rows)
				result.Total = &t
			case len(result.Rows) > 0:
				// Final non-empty page with no more rows: exact total is known.
				t := offset + len(result.Rows)
				result.Total = &t
			default:
				// Empty page at offset > 0: offset may exceed true total.
				result.Total = nil
			}
		} else {
			if result.Total == nil {
				t := len(result.Rows)
				result.Total = &t
			}
			result.HasMore = offset+limit < *result.Total
		}
	} else if result.Total == nil {
		t := len(result.Rows)
		result.Total = &t
	}

	return result, nil
}

// Explain returns the query plan without executing.
func (e *Engine) Explain(ctx context.Context, q *dsl.QueryDSL, workspaceID, projectID string) (*dsl.QueryPlan, error) {
	if q.IsPipeMode() {
		if e.config.PipeDisabled {
			return nil, fmt.Errorf("pipe-mode queries are disabled in this engine configuration")
		}
		return e.pipeExec.Explain(ctx, q, workspaceID, projectID, e.explainClassic)
	}
	return e.explainClassic(ctx, q, workspaceID, projectID)
}

// explainClassic produces a QueryPlan for a non-pipe DSL.
func (e *Engine) explainClassic(ctx context.Context, q *dsl.QueryDSL, workspaceID, projectID string) (*dsl.QueryPlan, error) {
	// Clone before mutating defaults/normalizers so callers can safely reuse q.
	q = q.Clone()

	// Apply defaults and normalize
	e.applyDefaults(q)
	parser.NormalizeAggregateFns(q)
	parser.NormalizeOrderDir(q)

	sc := e.config.ScopeFor(workspaceID, projectID)

	// Build execution plan
	plan, err := e.planner.PlanWithScope(ctx, q, workspaceID, sc)
	if err != nil {
		return nil, fmt.Errorf("plan: %w", err)
	}

	// Generate SQL (for display only, not executed)
	_, _, err = sqlgen.GenerateSQL(plan, sc)
	if err != nil {
		return nil, fmt.Errorf("generate SQL: %w", err)
	}

	return plan, nil
}

// applyDefaults sets default values for limit/offset if not specified.
func (e *Engine) applyDefaults(q *dsl.QueryDSL) {
	e.applyDefaultsWithMax(q, e.config.MaxLimit)
}

func (e *Engine) applyDefaultsWithMax(q *dsl.QueryDSL, maxLimit int) {
	if q.Limit == nil {
		limit := e.config.DefaultLimit
		q.Limit = &limit
	}
	if maxLimit > 0 && *q.Limit > maxLimit {
		*q.Limit = maxLimit
	}
	if q.Offset == nil {
		offset := 0
		q.Offset = &offset
	}
}

// executeSQL runs the generated SQL and scans results into a slice of maps.
func (e *Engine) executeSQL(ctx context.Context, sqlStr string, params []any) ([]dsl.Row, int64, error) {
	sqlRows, err := e.db.Query(ctx, sqlStr, params...)
	if err != nil {
		return nil, 0, fmt.Errorf("query: %w", err)
	}
	defer func() { _ = sqlRows.Close() }()

	columns, err := sqlRows.Columns()
	if err != nil {
		return nil, 0, fmt.Errorf("get columns: %w", err)
	}

	var rows []dsl.Row
	var scanned int64
	scanner := newRowScanner(len(columns))

	for sqlRows.Next() {
		scanned++
		row, err := scanner.scan(sqlRows, columns)
		if err != nil {
			return nil, scanned, err
		}
		rows = append(rows, row)
	}

	if err := sqlRows.Err(); err != nil {
		return nil, scanned, fmt.Errorf("iterate rows: %w", err)
	}

	return rows, scanned, nil
}

// rowScanner reuses the destination value and pointer slices across rows so
// scanning N rows allocates only the output row maps instead of 2 extra slices
// per row.
type rowScanner struct {
	values []any
	ptrs   []any
}

func newRowScanner(numCols int) rowScanner {
	vals := make([]any, numCols)
	ptrs := make([]any, numCols)
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	return rowScanner{values: vals, ptrs: ptrs}
}

func (rs *rowScanner) scan(sqlRows SQLRows, columns []string) (dsl.Row, error) {
	for i := range rs.values {
		rs.values[i] = nil
	}
	if err := sqlRows.Scan(rs.ptrs...); err != nil {
		return nil, fmt.Errorf("scan row: %w", err)
	}
	row := make(dsl.Row, len(columns))
	for i, col := range columns {
		row[col] = convertValue(rs.values[i])
	}
	return row, nil
}

// convertValue converts a scanned SQL value to a Go-friendly type.
func convertValue(v any) any {
	if v == nil {
		return nil
	}

	switch val := v.(type) {
	case []byte:
		// Try to parse as JSON
		var jsonVal any
		if err := json.Unmarshal(val, &jsonVal); err == nil {
			return jsonVal
		}
		return string(val)
	case time.Time:
		return val.Format(time.RFC3339)
	default:
		return val
	}
}
