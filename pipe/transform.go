package pipe

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/xraph/dql/dsl"
	"github.com/xraph/dql/sheet"
)

// TransformConfig computes multiple columns in a single stage. Each entry
// is evaluated in declared order against the row map; later entries can
// reference earlier results because the row is updated in place.
//
//	compute: list of computations to apply (required, ≥ 1)
//	drop:    columns removed after compute runs
//	replace: when true, drop every column not produced by `compute`. Useful
//	         for "reshape into exactly these columns" patterns.
//
// Each compute entry has:
//
//	as:   output column (required)
//	expr: DTL expression (mutually exclusive with from)
//	from: shorthand for plain column copy: `from: "src"` ≡ `expr: "src"`
//
// Live-safe: yes. Not pushable.
type TransformConfig struct {
	Compute []TransformEntry `json:"compute"`
	Drop    []string         `json:"drop,omitempty"`
	Replace bool             `json:"replace,omitempty"`
}

// TransformEntry is one column produced by a transform stage.
type TransformEntry struct {
	As   string `json:"as"`
	Expr string `json:"expr,omitempty"`
	From string `json:"from,omitempty"`
}

type transformOp struct {
	cfg      TransformConfig
	eval     ExprEvaluator
	compiled []sheet.CompiledExpr
	produced map[string]struct{}
}

func (o *transformOp) Name() string     { return "transform" }
func (o *transformOp) IsLiveSafe() bool { return true }

func (o *transformOp) Apply(ctx context.Context, in []dsl.Row) ([]dsl.Row, error) {
	for i, row := range in {
		for j, c := range o.cfg.Compute {
			if c.From != "" {
				row[c.As] = row[c.From]
				continue
			}
			var (
				v   any
				err error
			)
			if j < len(o.compiled) && o.compiled[j] != nil {
				v, err = o.compiled[j].Eval(ctx, row)
			} else {
				v, err = o.eval.Eval(ctx, c.Expr, row)
			}
			if err != nil {
				return nil, fmt.Errorf("transform %q row %d: %w", c.As, i, err)
			}
			row[c.As] = v
		}
		if o.cfg.Replace {
			for k := range row {
				if _, keep := o.produced[k]; !keep {
					delete(row, k)
				}
			}
		}
		for _, d := range o.cfg.Drop {
			delete(row, d)
		}
	}
	return in, nil
}

func transformFactory(raw json.RawMessage, octx *OpContext) (Operator, error) {
	var cfg TransformConfig
	if err := decodeConfig(raw, &cfg); err != nil {
		return nil, fmt.Errorf("transform: decode config: %w", err)
	}
	if len(cfg.Compute) == 0 {
		return nil, fmt.Errorf("transform: compute is required and must be non-empty")
	}
	needsEval := false
	for i, c := range cfg.Compute {
		if c.As == "" {
			return nil, fmt.Errorf("transform.compute[%d]: as is required", i)
		}
		if c.Expr == "" && c.From == "" {
			return nil, fmt.Errorf("transform.compute[%d]: either expr or from is required", i)
		}
		if c.Expr != "" && c.From != "" {
			return nil, fmt.Errorf("transform.compute[%d]: expr and from are mutually exclusive", i)
		}
		if c.Expr != "" {
			needsEval = true
		}
	}
	produced := make(map[string]struct{}, len(cfg.Compute))
	for _, c := range cfg.Compute {
		produced[c.As] = struct{}{}
	}
	op := &transformOp{cfg: cfg, produced: produced}
	if needsEval {
		if !hasEvalService(octx) {
			return nil, fmt.Errorf("transform: expression evaluator not available (function extension missing)")
		}
		op.eval = evalOf(octx)
		if comp := compilerOf(octx); comp != nil {
			op.compiled = make([]sheet.CompiledExpr, len(cfg.Compute))
			for i, c := range cfg.Compute {
				if c.Expr == "" {
					continue
				}
				ce, err := comp.Compile(c.Expr)
				if err != nil {
					return nil, fmt.Errorf("transform %q: compile: %w", c.As, err)
				}
				op.compiled[i] = ce
			}
		}
	}
	return op, nil
}

func init() { Register("transform", transformFactory) }
