package pipe

import (
	"context"
	"testing"

	"github.com/xraph/dql/dsl"
)

func TestWave3_DropNulls_SQLPushdown(t *testing.T) {
	// 1. dropNulls with explicit columns (default any=true) pushes AND of IS NOT NULL.
	qAny := &dsl.QueryDSL{
		Mode: "pipe",
		From: dsl.FromClause{Dataset: "events"},
		Pipe: []dsl.PipeStage{
			mustStage(t, "dropNulls", map[string]any{"columns": []string{"host", "region"}}),
			mustStage(t, "limit", map[string]any{"n": 5}),
		},
	}
	planAny, err := PlanPipe(qAny, nil)
	if err != nil {
		t.Fatalf("PlanPipe any=true: %v", err)
	}
	if len(planAny.InMemoryOps) != 0 {
		t.Fatalf("expected dropNulls + limit to fully push to SQL, got tail: %v", planAny.InMemoryStages)
	}
	if planAny.PushedDSL.Where == nil || len(planAny.PushedDSL.Where.And) != 2 {
		t.Fatalf("expected pushed AND of 2 is_not_null predicates, got %+v", planAny.PushedDSL.Where)
	}

	// 2. dropNulls with any=false pushes OR of IS NOT NULL.
	falseVal := false
	qAll := &dsl.QueryDSL{
		Mode: "pipe",
		From: dsl.FromClause{Dataset: "events"},
		Pipe: []dsl.PipeStage{
			mustStage(t, "dropNulls", map[string]any{"columns": []string{"a", "b"}, "any": falseVal}),
		},
	}
	planAll, err := PlanPipe(qAll, nil)
	if err != nil {
		t.Fatalf("PlanPipe any=false: %v", err)
	}
	if len(planAll.InMemoryOps) != 0 || planAll.PushedDSL.Where == nil || len(planAll.PushedDSL.Where.Or) != 2 {
		t.Fatalf("expected pushed OR of 2 is_not_null predicates, got tail=%v where=%+v", planAll.InMemoryStages, planAll.PushedDSL.Where)
	}

	// 3. dropNulls without columns (schema-dependent) stays in memory.
	qEmpty := &dsl.QueryDSL{
		Mode: "pipe",
		From: dsl.FromClause{Dataset: "events"},
		Pipe: []dsl.PipeStage{
			mustStage(t, "dropNulls", map[string]any{}),
		},
	}
	planEmpty, err := PlanPipe(qEmpty, nil)
	if err != nil {
		t.Fatalf("PlanPipe empty columns: %v", err)
	}
	if len(planEmpty.InMemoryOps) != 1 {
		t.Fatalf("expected schema-less dropNulls(columns=[]) to stay in memory, got %v", planEmpty.PushedStages)
	}
}

func TestWave3_Textual_CompoundWhereAndExtraStages(t *testing.T) {
	src := `source events
		| where level == "ERROR" and status >= 500 or env == "prod"
		| drop_nulls host, region
		| fill_nulls latency with 0
		| dedupe by host keep last
		| top_per_group 3 by host orderBy status desc
		| sample 10 seed 42
		| histogram status bins 5`

	q, err := ParseText(src)
	if err != nil {
		t.Fatalf("ParseText failed: %v", err)
	}
	wantOps := []string{"filter", "dropNulls", "fillNulls", "dedupe", "topPerGroup", "sample", "histogram"}
	if len(q.Pipe) != len(wantOps) {
		t.Fatalf("got %d stages, want %d", len(q.Pipe), len(wantOps))
	}
	for i, w := range wantOps {
		if q.Pipe[i].Op != w {
			t.Fatalf("stage %d op = %q, want %q", i, q.Pipe[i].Op, w)
		}
	}

	// Validate every generated stage builds cleanly!
	if errs := ValidateShape(q.Pipe); len(errs) > 0 {
		t.Fatalf("ValidateShape errors on textual query: %v", errs)
	}

	// Verify compound WHERE precedence: OR at top with AND on left!
	var fc FilterConfig
	if err := decodeConfig(q.Pipe[0].Config, &fc); err != nil {
		t.Fatalf("decode filter config: %v", err)
	}
	if fc.Where == nil || len(fc.Where.Or) != 2 || len(fc.Where.Or[0].And) != 2 {
		t.Fatalf("compound WHERE precedence wrong: %+v", fc.Where)
	}

	// Verify camelCase stage aliases also parse cleanly.
	camel := `source events | dropNulls host | fillNulls x method zero | topPerGroup 2 by host orderBy ts desc`
	if _, err := ParseText(camel); err != nil {
		t.Fatalf("camelCase textual ops failed: %v", err)
	}

	// Execute end-to-end over rows to verify runtime compatibility.
	classic := &stubClassic{result: dsl.NewQueryResult([]dsl.Row{
		{"level": "ERROR", "status": 502, "env": "dev", "host": "h1", "region": "us", "latency": nil},
		{"level": "INFO", "status": 200, "env": "prod", "host": "h2", "region": "eu", "latency": 12.0},
	})}
	exec := NewExecutor(classic, &OpContext{}, ExecutorConfig{})
	if _, err := exec.Execute(context.Background(), q, "ws1", ""); err != nil {
		t.Fatalf("Execute textual query failed: %v", err)
	}
}

func TestWave3_WindowRank_TypedOrderKeyNoNilCollision(t *testing.T) {
	op, err := Build(mustStage(t, "window", map[string]any{
		"fn":      "dense_rank",
		"orderBy": []map[string]any{{"field": "label", "dir": "asc"}},
		"as":      "rnk",
	}), nil)
	if err != nil {
		t.Fatalf("Build window failed: %v", err)
	}
	rows := []dsl.Row{
		{"id": 1, "label": "<nil>"},
		{"id": 2, "label": nil},
	}
	out, err := op.Apply(context.Background(), rows)
	if err != nil {
		t.Fatalf("window Apply failed: %v", err)
	}
	if out[0]["rnk"] == out[1]["rnk"] {
		t.Fatalf("expected '<nil>' string and SQL NULL not to tie in dense_rank, both got rank %v", out[0]["rnk"])
	}
}
