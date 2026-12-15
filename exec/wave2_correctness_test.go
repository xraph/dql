package exec

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/xraph/dql/dsl"
	"github.com/xraph/dql/parser"
	"github.com/xraph/dql/scope"
)

// pagingQuerier honours LIMIT and OFFSET placeholders from sqlgen so pagination
// behaviour matches a real PostgreSQL cursor.
type pagingQuerier struct {
	allRows []map[string]any
	sqls    []string
	params  [][]any
}

func (q *pagingQuerier) Query(_ context.Context, sqlStr string, args ...any) (SQLRows, error) {
	q.sqls = append(q.sqls, sqlStr)
	q.params = append(q.params, args)

	rows := q.allRows
	if idx := strings.Index(sqlStr, "OFFSET $"); idx >= 0 {
		var n int
		if _, err := fmt.Sscanf(sqlStr[idx+len("OFFSET $"):], "%d", &n); err == nil && n-1 < len(args) {
			if off, ok := args[n-1].(int); ok {
				if off >= len(rows) {
					rows = nil
				} else {
					rows = rows[off:]
				}
			}
		}
	}
	if idx := strings.Index(sqlStr, "LIMIT $"); idx >= 0 {
		var n int
		if _, err := fmt.Sscanf(sqlStr[idx+len("LIMIT $"):], "%d", &n); err == nil && n-1 < len(args) {
			if lim, ok := args[n-1].(int); ok && lim < len(rows) {
				rows = rows[:lim]
			}
		}
	}
	return &streamRows{rows: rows}, nil
}

func TestWave2_SQLPushedPagination_HasMoreAndTotal(t *testing.T) {
	pq := &pagingQuerier{allRows: srcRows(6)}
	eng := NewEngine(pq, streamSchema{}, nopEval{}, EngineConfig{
		DefaultLimit: 100,
		MaxLimit:     1000,
		ScopeFor: func(ws, _ string) scope.Scope {
			return scope.Scope{{Name: "workspace_id", Value: ws, Required: true}}
		},
	})

	// Page 1: limit=4, offset=0 over 6 rows -> 4 rows returned, HasMore=true, Total=nil (not lying Total=4!).
	lim := 4
	off0 := 0
	res1, err := eng.Execute(context.Background(), &dsl.QueryDSL{
		From:   dsl.FromClause{Dataset: "sales"},
		Limit:  &lim,
		Offset: &off0,
	}, "ws1", "")
	if err != nil {
		t.Fatalf("Execute page 1: %v", err)
	}
	if len(res1.Rows) != 4 {
		t.Fatalf("page 1 len(Rows) = %d, want 4 (probe row must be trimmed)", len(res1.Rows))
	}
	if !res1.HasMore {
		t.Fatal("page 1 HasMore = false, want true when more rows exist in SQL")
	}
	if res1.Total != nil && *res1.Total <= 4 {
		t.Fatalf("page 1 Total must not claim %d when HasMore is true", *res1.Total)
	}

	// Page 2 (final page): limit=4, offset=4 over 6 rows -> 2 rows returned, HasMore=false, Total=6.
	off4 := 4
	res2, err := eng.Execute(context.Background(), &dsl.QueryDSL{
		From:   dsl.FromClause{Dataset: "sales"},
		Limit:  &lim,
		Offset: &off4,
	}, "ws1", "")
	if err != nil {
		t.Fatalf("Execute page 2: %v", err)
	}
	if len(res2.Rows) != 2 {
		t.Fatalf("page 2 len(Rows) = %d, want 2", len(res2.Rows))
	}
	if res2.HasMore {
		t.Fatal("page 2 HasMore = true, want false on final page")
	}
	if res2.Total == nil || *res2.Total != 6 {
		t.Fatalf("page 2 Total = %v, want 6", res2.Total)
	}

	// Explain must NOT mutate PushedLimit to limit+1.
	plan, err := eng.Explain(context.Background(), &dsl.QueryDSL{
		From:  dsl.FromClause{Dataset: "sales"},
		Limit: &lim,
	}, "ws1", "")
	if err != nil {
		t.Fatalf("Explain: %v", err)
	}
	if plan.PushedLimit == nil || *plan.PushedLimit != 4 {
		t.Fatalf("Explain PushedLimit = %v, want 4", plan.PushedLimit)
	}
}

func TestWave2_PipeMode_ParameterResolutionEndToEnd(t *testing.T) {
	raw := []byte(`{
		"mode": "pipe",
		"from": "sales",
		"parameters": {"$minRev": 25},
		"pipe": [
			{"op": "tap"},
			{"op": "filter", "where": {"field": "revenue", "op": ">=", "value": "$minRev"}}
		]
	}`)
	q, errs := parser.Parse(raw)
	if len(errs) > 0 {
		t.Fatalf("Parse errors: %v", errs)
	}
	pq := &pagingQuerier{allRows: srcRows(4)} // revenue: 10, 20, 30, 40
	eng := NewEngine(pq, streamSchema{}, nopEval{}, EngineConfig{
		ScopeFor: func(ws, _ string) scope.Scope {
			return scope.Scope{{Name: "workspace_id", Value: ws, Required: true}}
		},
	})
	res, err := eng.Execute(context.Background(), q, "ws1", "")
	if err != nil {
		t.Fatalf("Execute pipe with $param: %v", err)
	}
	if len(res.Rows) != 2 {
		t.Fatalf("expected 2 rows with revenue >= 25, got %d: %+v", len(res.Rows), res.Rows)
	}
}
