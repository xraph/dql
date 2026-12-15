package exec

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/xraph/dql/dsl"
	"github.com/xraph/dql/scope"
	"github.com/xraph/dql/sheet"
)

type countingExprEngine struct {
	rawEvalCalls     atomic.Int64
	compileCalls     atomic.Int64
	compiledRunCalls atomic.Int64
}

func (c *countingExprEngine) Eval(_ context.Context, expr string, row map[string]any) (any, error) {
	c.rawEvalCalls.Add(1)
	return evalTestExpr(expr, row)
}

func (c *countingExprEngine) FreeIdentifiers(_ string) ([]string, error) {
	return nil, nil
}

func (c *countingExprEngine) Compile(expr string) (sheet.CompiledExpr, error) {
	c.compileCalls.Add(1)
	return compiledFn(func(_ context.Context, args map[string]any) (any, error) {
		c.compiledRunCalls.Add(1)
		return evalTestExpr(expr, args)
	}), nil
}

type compiledFn func(ctx context.Context, args map[string]any) (any, error)

func (f compiledFn) Eval(ctx context.Context, args map[string]any) (any, error) {
	return f(ctx, args)
}

func evalTestExpr(expr string, row map[string]any) (any, error) {
	switch expr {
	case "revenue - cost":
		r, _ := row["revenue"].(float64)
		c, _ := row["cost"].(float64)
		return r - c, nil
	case "profit > 15":
		p, _ := row["profit"].(float64)
		return p > 15, nil
	case "profit * 2":
		p, _ := row["profit"].(float64)
		return p * 2, nil
	case "-profit":
		p, _ := row["profit"].(float64)
		return -p, nil
	case "revenue > 25":
		r, _ := row["revenue"].(float64)
		return r > 25, nil
	case "sum_p":
		s, _ := row["sp"].(float64)
		return s, nil
	default:
		return nil, fmt.Errorf("unknown expr %q", expr)
	}
}

func TestWave3_PrecompiledExpressions_ClassicAndPipe(t *testing.T) {
	rows := srcRows(50) // 50 rows

	// 1. Classic mode: auto-wired ExprCompiler compiles each expression ONCE across 50 rows.
	ceClassic := &countingExprEngine{}
	engClassic := NewEngine(&pagingQuerier{allRows: rows}, streamSchema{}, ceClassic, EngineConfig{
		ScopeFor: func(ws, _ string) scope.Scope {
			return scope.Scope{{Name: "workspace_id", Value: ws, Required: true}}
		},
	})
	res, err := engClassic.Execute(context.Background(), &dsl.QueryDSL{
		From:     dsl.FromClause{Dataset: "sales"},
		Computed: []dsl.ComputedColumn{{Name: "profit", Expr: "revenue - cost"}},
		Where:    &dsl.WhereClause{Expr: "profit > 15"},
		Select:   []dsl.SelectField{{Field: "id"}, {Expr: "profit * 2", As: "p2"}},
		OrderBy:  []dsl.OrderByClause{{Expr: "-profit", Dir: "asc"}},
	}, "ws1", "")
	if err != nil {
		t.Fatalf("Classic Execute: %v", err)
	}
	if len(res.Rows) == 0 {
		t.Fatal("expected filtered rows in classic mode")
	}
	if ceClassic.rawEvalCalls.Load() != 0 {
		t.Fatalf("expected 0 uncompiled Eval calls in classic mode, got %d", ceClassic.rawEvalCalls.Load())
	}
	if got := ceClassic.compileCalls.Load(); got != 4 {
		t.Fatalf("expected exactly 4 Compile calls (1 per unique clause) across 50 rows, got %d", got)
	}

	// 2. Pipe mode: compute, transform, filter(expr), branch, and aggregate(EXPR) compile once per stage.
	cePipe := &countingExprEngine{}
	engPipe := NewEngine(&pagingQuerier{allRows: rows}, streamSchema{}, nopEval{}, EngineConfig{
		ScopeFor: func(ws, _ string) scope.Scope {
			return scope.Scope{{Name: "workspace_id", Value: ws, Required: true}}
		},
	})
	engPipe.SetExprCompiler(cePipe)

	pipeQ := sheetPipe(t, `[
		{"op": "compute", "as": "profit", "expr": "revenue - cost"},
		{"op": "filter", "where": {"expr": "profit > 15"}},
		{"op": "transform", "compute": [{"as": "p2", "expr": "profit * 2"}]},
		{"op": "branch", "when": "revenue > 25", "then": [{"op": "tap"}]},
		{"op": "aggregate", "aggs": [
			{"fn": "SUM", "field": "p2", "as": "sp"},
			{"fn": "EXPR", "expr": "sum_p", "as": "final"}
		]}
	]`)
	pipeRes, err := engPipe.Execute(context.Background(), pipeQ, "ws1", "")
	if err != nil {
		t.Fatalf("Pipe Execute: %v", err)
	}
	if len(pipeRes.Rows) != 1 || pipeRes.Rows[0]["final"] == nil {
		t.Fatalf("unexpected pipe result: %+v", pipeRes.Rows)
	}
	if got := cePipe.compileCalls.Load(); got != 5 {
		t.Fatalf("expected 5 Compile calls across 50-row pipe, got %d", got)
	}
	if cePipe.compiledRunCalls.Load() < 50 {
		t.Fatalf("expected compiled expressions to execute across rows, got %d calls", cePipe.compiledRunCalls.Load())
	}
}
