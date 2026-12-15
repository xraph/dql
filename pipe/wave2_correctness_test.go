package pipe

import (
	"context"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/xraph/dql/dsl"
)

func TestWave2_InMemoryGroupByAggregateFusion(t *testing.T) {
	eval := &rowExprEval{}
	classic := &stubClassic{result: dsl.NewQueryResult([]dsl.Row{
		{"host": "h1", "v": 10.0},
		{"host": "h2", "v": 20.0},
		{"host": "h1", "v": 30.0},
	})}
	exec := NewExecutor(classic, &OpContext{Eval: eval}, ExecutorConfig{})

	// compute forces subsequent groupBy + aggregate into the in-memory tail.
	q := &dsl.QueryDSL{
		Mode: "pipe",
		From: dsl.FromClause{Dataset: "metrics"},
		Pipe: []dsl.PipeStage{
			mustStage(t, "compute", map[string]any{"as": "v2", "expr": "v2_expr"}),
			mustStage(t, "groupBy", map[string]any{"keys": []string{"host"}}),
			mustStage(t, "tap", map[string]any{"label": "mid"}),
			mustStage(t, "aggregate", map[string]any{
				"aggs": []map[string]any{
					{"fn": "SUM", "field": "v2", "as": "total"},
					{"fn": "COUNT", "field": "*", "as": "cnt"},
				},
			}),
		},
	}
	res, err := exec.Execute(context.Background(), q, "ws1", "")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(res.Rows) != 2 {
		t.Fatalf("expected 2 grouped rows in-memory, got %d: %+v", len(res.Rows), res.Rows)
	}
	if res.Rows[0]["host"] != "h1" || res.Rows[0]["total"] != 80.0 || res.Rows[0]["cnt"] != 2 {
		t.Fatalf("group h1 wrong: %+v", res.Rows[0])
	}
	if res.Rows[1]["host"] != "h2" || res.Rows[1]["total"] != 40.0 || res.Rows[1]["cnt"] != 1 {
		t.Fatalf("group h2 wrong: %+v", res.Rows[1])
	}

	// Sub-pipe buildOps (inside merge/branch) must also fuse groupBy + aggregate.
	qSub := &dsl.QueryDSL{
		Mode: "pipe",
		From: dsl.FromClause{Dataset: "metrics"},
		Pipe: []dsl.PipeStage{
			mustStage(t, "merge", map[string]any{
				"sources": []any{
					map[string]any{
						"pipe": []any{
							map[string]any{"op": "groupBy", "keys": []string{"host"}},
							map[string]any{"op": "aggregate", "aggs": []map[string]any{{"fn": "SUM", "field": "v", "as": "total"}}},
						},
					},
				},
			}),
		},
	}
	subRes, err := exec.Execute(context.Background(), qSub, "ws1", "")
	if err != nil {
		t.Fatalf("Execute sub-pipe: %v", err)
	}
	if len(subRes.Rows) != 2 || subRes.Rows[0]["host"] != "h1" || subRes.Rows[0]["total"] != 40.0 {
		t.Fatalf("sub-pipe groupBy+aggregate not fused: %+v", subRes.Rows)
	}
}

type capturingClassic struct {
	calls   int
	lastQ   *dsl.QueryDSL
	allRows []dsl.Row
}

func (c *capturingClassic) Execute(_ context.Context, q *dsl.QueryDSL, _, _ string) (*dsl.QueryResult, error) {
	c.calls++
	c.lastQ = q.Clone()
	// Simulate Engine DefaultLimit=100 truncation whenever q.Limit == nil!
	lim := 100
	if q.Limit != nil {
		lim = *q.Limit
	}
	rows := c.allRows
	if len(rows) > lim {
		rows = rows[:lim]
	}
	return dsl.NewQueryResult(rows), nil
}

func TestWave2_RightSideLimitNullKeysAndInPushdown(t *testing.T) {
	// Build 150 dimension rows (rows 100..149 would be dropped by DefaultLimit=100 if rightQ.Limit == nil).
	dim := make([]dsl.Row, 150)
	for i := range dim {
		dim[i] = dsl.Row{"id": int64(i + 1), "label": i + 1}
	}
	dim = append(dim,
		dsl.Row{"id": nil, "label": "NULL_RIGHT"},
		dsl.Row{"id": "<nil>", "label": "LITERAL_NIL_STRING"},
	)

	cc := &capturingClassic{allRows: dim}
	op, err := lookupFactory(stageJSON(t, map[string]any{
		"op":      "lookup",
		"dataset": "dim",
		"on":      map[string]any{"left": "fk", "right": "id"},
		"select":  []string{"label"},
		"mode":    "left",
	}), &OpContext{Classic: cc})
	if err != nil {
		t.Fatalf("lookupFactory: %v", err)
	}

	ctx := withExecBudget(withScope(context.Background(), "ws1", ""), 5000, 32, 1)
	out, err := op.Apply(ctx, []dsl.Row{
		{"row": 0, "fk": float64(145)}, // int64(145) on right must match float64(145) on left, past row 100!
		{"row": 1, "fk": nil},          // NULL must NOT match NULL_RIGHT or LITERAL_NIL_STRING!
	})
	if err != nil {
		t.Fatalf("lookup Apply: %v", err)
	}
	if cc.lastQ == nil || cc.lastQ.Limit == nil || *cc.lastQ.Limit < 150 {
		t.Fatalf("expected explicit rightQ.Limit >= 150, got %+v", cc.lastQ)
	}
	if cc.lastQ.Where == nil || cc.lastQ.Where.Op != "in" {
		t.Fatalf("expected uncached lookup to push IN filter on rightQ.Where, got %+v", cc.lastQ.Where)
	}
	if out[0]["label"] != 145 {
		t.Fatalf("expected row 145 match across float64/int64, got %+v", out[0])
	}
	if _, hasLabel := out[1]["label"]; hasLabel {
		t.Fatalf("NULL left key must not join NULL or '<nil>' right key, got %+v", out[1])
	}

	// All-null left keys in uncached lookup must skip right-side query altogether.
	callsBefore := cc.calls
	outNullOnly, err := op.Apply(ctx, []dsl.Row{{"row": 0, "fk": nil}})
	if err != nil {
		t.Fatalf("lookup all-null Apply: %v", err)
	}
	if cc.calls != callsBefore {
		t.Fatalf("expected right-side fetch to be skipped when all left keys are nil; calls %d -> %d", callsBefore, cc.calls)
	}
	if len(outNullOnly) != 1 {
		t.Fatalf("expected 1 unmatched row, got %d", len(outNullOnly))
	}
}

func TestWave2_AsofJoin_ForwardExactMatchAndNullKeys(t *testing.T) {
	cc := &capturingClassic{allRows: []dsl.Row{
		{"sym": nil, "ts": "2026-04-25T10:00:00Z", "px": 999.0},
		{"sym": "A", "ts": "2026-04-25T10:00:00Z", "px": 100.0},
		{"sym": "A", "ts": "2026-04-25T10:05:00Z", "px": 105.0},
		{"sym": "A", "ts": "2026-04-25T10:10:00Z", "px": 110.0},
	}}
	op, err := asofJoinFactory(stageJSON(t, map[string]any{
		"op":        "asofJoin",
		"dataset":   "prices",
		"leftTime":  "ts",
		"rightTime": "ts",
		"leftKey":   "sym",
		"rightKey":  "sym",
		"direction": "forward",
		"select":    []string{"px"},
	}), &OpContext{Classic: cc})
	if err != nil {
		t.Fatalf("asofJoinFactory: %v", err)
	}

	ctx := withExecBudget(withScope(context.Background(), "ws1", ""), 5000, 32, 1)
	out, err := op.Apply(ctx, []dsl.Row{
		{"sym": "A", "ts": "2026-04-25T10:05:00Z"}, // exact match at 10:05 must return 105.0, NOT 110.0!
		{"sym": nil, "ts": "2026-04-25T10:00:00Z"}, // NULL key must NOT match NULL key!
	})
	if err != nil {
		t.Fatalf("asofJoin Apply: %v", err)
	}
	if cc.lastQ == nil || cc.lastQ.Limit == nil {
		t.Fatalf("expected explicit rightQ.Limit on asofJoin")
	}
	if out[0]["px"] != 105.0 {
		t.Fatalf("asofJoin forward exact match = %v, want 105.0", out[0]["px"])
	}
	if _, matchedNull := out[1]["px"]; matchedNull {
		t.Fatalf("asofJoin joined NULL == NULL: %+v", out[1])
	}
}

func TestWave2_PipeFilter_BetweenAndLikeParity(t *testing.T) {
	rows := []dsl.Row{
		{"name": "foobar", "n": 15},
		{"name": "barfoo", "n": 25},
		{"name": "Foobar", "n": 5},
	}

	// 1. Anchored case-sensitive LIKE: "foo%" matches ONLY "foobar" (not "barfoo", not "Foobar").
	opLike, err := filterFactory(stageJSON(t, map[string]any{
		"op":    "filter",
		"where": map[string]any{"field": "name", "op": "like", "value": "foo%"},
	}), nil)
	if err != nil {
		t.Fatalf("filterFactory like: %v", err)
	}
	gotLike, err := opLike.Apply(context.Background(), rows)
	if err != nil {
		t.Fatalf("Apply like: %v", err)
	}
	if len(gotLike) != 1 || gotLike[0]["name"] != "foobar" {
		t.Fatalf("anchored LIKE 'foo%%' wrong: %+v", gotLike)
	}

	// 2. ILIKE: "foo%" matches "foobar" and "Foobar", not "barfoo".
	opILike, err := filterFactory(stageJSON(t, map[string]any{
		"op":    "filter",
		"where": map[string]any{"field": "name", "op": "ilike", "value": "foo%"},
	}), nil)
	if err != nil {
		t.Fatalf("filterFactory ilike: %v", err)
	}
	gotILike, err := opILike.Apply(context.Background(), rows)
	if err != nil {
		t.Fatalf("Apply ilike: %v", err)
	}
	if len(gotILike) != 2 {
		t.Fatalf("anchored ILIKE 'foo%%' expected 2 rows, got: %+v", gotILike)
	}

	// 3. BETWEEN inclusive [5, 15] -> "foobar"(15) and "Foobar"(5).
	opBetween, err := filterFactory(stageJSON(t, map[string]any{
		"op":    "filter",
		"where": map[string]any{"field": "n", "op": "between", "value": []any{5, 15}},
	}), nil)
	if err != nil {
		t.Fatalf("filterFactory between: %v", err)
	}
	gotBetween, err := opBetween.Apply(context.Background(), rows)
	if err != nil {
		t.Fatalf("Apply between: %v", err)
	}
	if len(gotBetween) != 2 {
		t.Fatalf("BETWEEN [5,15] expected 2 rows, got: %+v", gotBetween)
	}
}

func TestWave2_PipeAll16Aggregates(t *testing.T) {
	t1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	rows := []dsl.Row{
		{"v": 10.0, "s": "beta", "ts": t2, "tag": "x"},
		{"v": nil, "s": nil, "ts": nil, "tag": nil},
		{"v": 20.0, "s": "alpha", "ts": t1, "tag": "x"},
		{"v": 30.0, "s": "gamma", "ts": t2, "tag": "y"},
	}
	eval := &rowExprEval{}
	op, err := aggregateFactory(stageJSON(t, map[string]any{
		"op": "aggregate",
		"aggs": []map[string]any{
			{"fn": "COUNT", "field": "v", "as": "cnt"},
			{"fn": "COUNT_DISTINCT", "field": "tag", "as": "cd"},
			{"fn": "SUM", "field": "v", "as": "sum"},
			{"fn": "AVG", "field": "v", "as": "avg"},
			{"fn": "MIN", "field": "v", "as": "min_v"},
			{"fn": "MAX", "field": "v", "as": "max_v"},
			{"fn": "MIN", "field": "s", "as": "min_s"},
			{"fn": "MAX", "field": "s", "as": "max_s"},
			{"fn": "MIN", "field": "ts", "as": "min_ts"},
			{"fn": "MEDIAN", "field": "v", "as": "med"},
			{"fn": "PERCENTILE", "field": "v", "args": []any{0.5}, "as": "p50"},
			{"fn": "VARIANCE", "field": "v", "as": "var"},
			{"fn": "STDEV", "field": "v", "as": "sd"},
			{"fn": "FIRST", "field": "s", "as": "first_s"},
			{"fn": "LAST", "field": "s", "as": "last_s"},
			{"fn": "ARRAY_AGG", "field": "tag", "as": "arr"},
			{"fn": "STRING_AGG", "field": "tag", "args": []any{"|"}, "as": "str"},
			{"fn": "COUNTIF", "expr": "gt15", "as": "cif"},
			{"fn": "SUMIF", "field": "v", "expr": "gt15", "as": "sif"},
			{"fn": "EXPR", "expr": "sum_plus_cnt", "as": "derived"},
		},
	}), &OpContext{Eval: eval})
	if err != nil {
		t.Fatalf("aggregateFactory: %v", err)
	}

	out, err := op.Apply(context.Background(), rows)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	r := out[0]
	if r["cnt"] != 3 || r["cd"] != 2 || r["sum"] != 60.0 || r["avg"] != 20.0 {
		t.Fatalf("basic aggs wrong: %+v", r)
	}
	if r["min_v"] != 10.0 || r["max_v"] != 30.0 {
		t.Fatalf("NULL corrupted numeric min/max: min=%v max=%v", r["min_v"], r["max_v"])
	}
	if r["min_s"] != "alpha" || r["max_s"] != "gamma" {
		t.Fatalf("string min/max wrong: min=%v max=%v", r["min_s"], r["max_s"])
	}
	if !t1.Equal(r["min_ts"].(time.Time)) {
		t.Fatalf("time min wrong: %v", r["min_ts"])
	}
	if r["med"] != 20.0 || r["p50"] != 20.0 {
		t.Fatalf("median/percentile wrong: med=%v p50=%v", r["med"], r["p50"])
	}
	if r["var"] != 100.0 || math.Abs(r["sd"].(float64)-10.0) > 1e-9 {
		t.Fatalf("variance/stdev wrong: var=%v sd=%v", r["var"], r["sd"])
	}
	if r["first_s"] != "beta" || r["last_s"] != "gamma" {
		t.Fatalf("first/last wrong: first=%v last=%v", r["first_s"], r["last_s"])
	}
	if !reflect.DeepEqual(r["arr"], []any{"x", "x", "y"}) || r["str"] != "x|x|y" {
		t.Fatalf("array_agg/string_agg wrong: arr=%v str=%v", r["arr"], r["str"])
	}
	if r["cif"] != 2 || r["sif"] != 50.0 || r["derived"] != 63.0 {
		t.Fatalf("countif/sumif/expr wrong: cif=%v sif=%v derived=%v", r["cif"], r["sif"], r["derived"])
	}
}

func TestWave2_CallAppScopeAndSampleLiveSafety(t *testing.T) {
	// 1. callApp includes workspace_id and project_id from context when set.
	app := &stubAppCaller{response: map[string]any{}}
	op, err := callAppFactory(stageJSON(t, map[string]any{
		"op":    "callApp",
		"appId": "enricher",
	}), &OpContext{AppCaller: app})
	if err != nil {
		t.Fatalf("callAppFactory: %v", err)
	}
	_, err = op.Apply(withScope(context.Background(), "ws_acme", "proj_9"), []dsl.Row{{"id": 1}})
	if err != nil {
		t.Fatalf("callApp Apply: %v", err)
	}
	if app.lastPayload["workspace_id"] != "ws_acme" || app.lastPayload["project_id"] != "proj_9" {
		t.Fatalf("callApp payload missing workspace_id/project_id: %+v", app.lastPayload)
	}

	// 2. sample IsLiveSafe() is false when unseeded random, true when seeded or systematic.
	unseeded, _ := sampleFactory(stageJSON(t, map[string]any{"op": "sample", "n": 2}), nil)
	if unseeded.IsLiveSafe() {
		t.Fatal("unseeded random sample must NOT be live-safe")
	}
	seeded, _ := sampleFactory(stageJSON(t, map[string]any{"op": "sample", "n": 2, "seed": 7}), nil)
	if !seeded.IsLiveSafe() {
		t.Fatal("seeded sample must be live-safe")
	}
	systematic, _ := sampleFactory(stageJSON(t, map[string]any{"op": "sample", "n": 2, "method": "systematic"}), nil)
	if !systematic.IsLiveSafe() {
		t.Fatal("systematic sample must be live-safe")
	}
}

type rowExprEval struct{}

func (rowExprEval) Eval(_ context.Context, expr string, row map[string]any) (any, error) {
	switch expr {
	case "v2_expr":
		if f, ok := row["v"].(float64); ok {
			return f * 2, nil
		}
		return 0.0, nil
	case "gt15":
		f, ok := row["v"].(float64)
		return ok && f > 15, nil
	case "sum_plus_cnt":
		s, _ := row["sum"].(float64)
		c, _ := row["cnt"].(int)
		return s + float64(c), nil
	default:
		return row[expr], nil
	}
}
