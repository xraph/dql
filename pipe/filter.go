package pipe

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/xraph/dql/dsl"
	"github.com/xraph/dql/internal/qhelp"
	"github.com/xraph/dql/sheet"
)

// FilterConfig is the JSON body of a filter stage.
type FilterConfig struct {
	Where *dsl.WhereClause `json:"where"`
}

type filterOp struct {
	cfg      FilterConfig
	eval     ExprEvaluator
	compiled map[string]sheet.CompiledExpr
}

func (o *filterOp) Name() string     { return "filter" }
func (o *filterOp) IsLiveSafe() bool { return true }

func (o *filterOp) Apply(ctx context.Context, in []dsl.Row) ([]dsl.Row, error) {
	if o.cfg.Where == nil {
		return in, nil
	}
	out := make([]dsl.Row, 0, len(in))
	for _, row := range in {
		ok, err := evalWhereCompiled(ctx, o.cfg.Where, row, o.eval, o.compiled)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, row)
		}
	}
	return out, nil
}

func filterFactory(raw json.RawMessage, octx *OpContext) (Operator, error) {
	var cfg FilterConfig
	if err := decodeConfig(raw, &cfg); err != nil {
		return nil, fmt.Errorf("filter: decode config: %w", err)
	}
	if cfg.Where == nil {
		return nil, fmt.Errorf("filter: where is required")
	}
	if err := qhelp.CheckWhereDepth(cfg.Where); err != nil {
		return nil, fmt.Errorf("filter: %w", err)
	}
	var compiled map[string]sheet.CompiledExpr
	if qhelp.HasExprWhere(cfg.Where) {
		if !hasEvalService(octx) {
			return nil, fmt.Errorf("filter: expression evaluator not available (function extension missing)")
		}
		if c := compilerOf(octx); c != nil {
			var err error
			compiled, err = compileWhereExprs(cfg.Where, c)
			if err != nil {
				return nil, fmt.Errorf("filter: compile: %w", err)
			}
		}
	}
	return &filterOp{cfg: cfg, eval: evalOf(octx), compiled: compiled}, nil
}

func init() { Register("filter", filterFactory) }

// hasExpr reports whether a WHERE tree contains any DTL expression nodes.
func hasExpr(w *dsl.WhereClause) bool {
	return qhelp.HasExprWhere(w)
}

func evalOf(octx *OpContext) ExprEvaluator {
	if octx == nil {
		return nil
	}
	return octx.Eval
}
