package pipe

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/xraph/dql/dsl"
	"github.com/xraph/dql/internal/qhelp"
	"github.com/xraph/dql/sheet"
)

// GroupByConfig records the grouping keys for the immediately-following
// aggregate stage. On its own groupBy is a pass-through — it reshapes no rows.
// The pipe executor pairs each groupBy with the next aggregate.
type GroupByConfig struct {
	Keys []string `json:"keys"`
}

type groupByOp struct {
	keys []string
}

func (o *groupByOp) Name() string     { return "groupBy" }
func (o *groupByOp) IsLiveSafe() bool { return true }

// Keys returns the configured grouping keys.
func (o *groupByOp) Keys() []string { return o.keys }

// Apply is a pass-through. The downstream aggregate op consumes the keys via
// the planner's stage fusion logic (see planner.go).
func (o *groupByOp) Apply(_ context.Context, in []dsl.Row) ([]dsl.Row, error) {
	return in, nil
}

func groupByFactory(raw json.RawMessage, _ *OpContext) (Operator, error) {
	var cfg GroupByConfig
	if err := decodeConfig(raw, &cfg); err != nil {
		return nil, fmt.Errorf("groupBy: decode config: %w", err)
	}
	if len(cfg.Keys) == 0 {
		return nil, fmt.Errorf("groupBy: keys is required and must be non-empty")
	}
	return &groupByOp{keys: cfg.Keys}, nil
}

// AggregateConfig folds groups into aggregated rows. When no prior groupBy op
// has set keys, aggregation collapses the input to a single row.
type AggregateConfig struct {
	Keys []string              `json:"keys,omitempty"`
	Aggs []dsl.AggregateClause `json:"aggs"`
}

type aggregateOp struct {
	cfg      AggregateConfig
	eval     ExprEvaluator
	compiled map[string]sheet.CompiledExpr
}

func (o *aggregateOp) Name() string     { return "aggregate" }
func (o *aggregateOp) IsLiveSafe() bool { return true }

// WithKeys returns a clone of the op with the given keys attached. Used by the
// planner when a preceding groupBy supplies the keys.
func (o *aggregateOp) WithKeys(keys []string) *aggregateOp {
	clone := *o
	clone.cfg.Keys = append([]string(nil), keys...)
	return &clone
}

func (o *aggregateOp) rowEvalFunc() qhelp.RowEvalFunc {
	if len(o.compiled) == 0 && o.eval == nil {
		return nil
	}
	return func(ctx context.Context, expr string, row map[string]any) (any, error) {
		if ce, ok := o.compiled[expr]; ok && ce != nil {
			return ce.Eval(ctx, row)
		}
		if o.eval == nil {
			return nil, fmt.Errorf("expression evaluator not available")
		}
		return o.eval.Eval(ctx, expr, row)
	}
}

func (o *aggregateOp) Apply(ctx context.Context, in []dsl.Row) ([]dsl.Row, error) {
	evalFn := o.rowEvalFunc()
	if len(o.cfg.Keys) == 0 {
		result := make(dsl.Row, len(o.cfg.Aggs))
		for _, agg := range o.cfg.Aggs {
			val, err := qhelp.ComputeAggregate(ctx, agg, in, result, evalFn)
			if err != nil {
				return nil, fmt.Errorf("aggregate %s: %w", agg.As, err)
			}
			result[agg.As] = val
		}
		return []dsl.Row{result}, nil
	}

	groups := make(map[string][]dsl.Row)
	order := make([]string, 0)
	for _, row := range in {
		k := groupKey(o.cfg.Keys, row)
		if _, seen := groups[k]; !seen {
			order = append(order, k)
		}
		groups[k] = append(groups[k], row)
	}
	out := make([]dsl.Row, 0, len(groups))
	for _, k := range order {
		gr := groups[k]
		row := make(dsl.Row, len(o.cfg.Keys)+len(o.cfg.Aggs))
		for _, key := range o.cfg.Keys {
			row[key] = gr[0][key]
		}
		for _, agg := range o.cfg.Aggs {
			val, err := qhelp.ComputeAggregate(ctx, agg, gr, row, evalFn)
			if err != nil {
				return nil, fmt.Errorf("aggregate %s: %w", agg.As, err)
			}
			row[agg.As] = val
		}
		out = append(out, row)
	}
	return out, nil
}

func aggregateFactory(raw json.RawMessage, octx *OpContext) (Operator, error) {
	var cfg AggregateConfig
	if err := decodeConfig(raw, &cfg); err != nil {
		return nil, fmt.Errorf("aggregate: decode config: %w", err)
	}
	if len(cfg.Aggs) == 0 {
		return nil, fmt.Errorf("aggregate: aggs is required and must be non-empty")
	}
	needsEval := false
	for i, a := range cfg.Aggs {
		if a.Fn == "" {
			return nil, fmt.Errorf("aggregate.aggs[%d]: fn is required", i)
		}
		fn := strings.ToUpper(a.Fn)
		if !dsl.ValidAggregateFns[fn] {
			return nil, fmt.Errorf("aggregate.aggs[%d]: unknown function %q", i, a.Fn)
		}
		if a.As == "" {
			return nil, fmt.Errorf("aggregate.aggs[%d]: as is required", i)
		}
		if fn == "EXPR" && a.Expr == "" {
			return nil, fmt.Errorf("aggregate.aggs[%d]: expr is required for EXPR", i)
		}
		if fn == "EXPR" || ((fn == "COUNTIF" || fn == "SUMIF") && (a.Expr != "" || len(a.Args) > 0)) {
			needsEval = true
		}
		cfg.Aggs[i].Fn = fn
	}
	if needsEval && !hasEvalService(octx) {
		return nil, fmt.Errorf("aggregate: expression evaluator not available")
	}
	var compiled map[string]sheet.CompiledExpr
	if needsEval {
		if comp := compilerOf(octx); comp != nil {
			compiled = make(map[string]sheet.CompiledExpr, len(cfg.Aggs))
			for i, a := range cfg.Aggs {
				expr := a.Expr
				if expr == "" && (a.Fn == "COUNTIF" || a.Fn == "SUMIF") && len(a.Args) > 0 {
					expr, _ = a.Args[0].(string)
				}
				if expr == "" {
					continue
				}
				if _, seen := compiled[expr]; !seen {
					ce, err := comp.Compile(expr)
					if err != nil {
						return nil, fmt.Errorf("aggregate.aggs[%d]: compile: %w", i, err)
					}
					compiled[expr] = ce
				}
			}
		}
	}
	return &aggregateOp{cfg: cfg, eval: evalOf(octx), compiled: compiled}, nil
}

func init() {
	Register("groupBy", groupByFactory)
	Register("aggregate", aggregateFactory)
}
