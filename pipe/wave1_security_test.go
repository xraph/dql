package pipe

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/xraph/dql/dsl"
)

type tenantScopedClassic struct {
	calls int
	data  map[string][]dsl.Row // "ws/proj" -> rows
}

func (c *tenantScopedClassic) Execute(_ context.Context, _ *dsl.QueryDSL, ws, proj string) (*dsl.QueryResult, error) {
	c.calls++
	rows := c.data[ws+"/"+proj]
	// Clone top-level slice so each fetch simulates fresh DB scan.
	cp := make([]dsl.Row, len(rows))
	copy(cp, rows)
	return dsl.NewQueryResult(cp), nil
}

func TestWave1_LookupCache_IsolatesWorkspacesAndProjects(t *testing.T) {
	classic := &tenantScopedClassic{
		data: map[string][]dsl.Row{
			"ws_a/p1": {{"id": "s1", "secret": "alpha-p1"}},
			"ws_b/p1": {{"id": "s1", "secret": "bravo-p1"}},
			"ws_a/p2": {{"id": "s1", "secret": "alpha-p2"}},
		},
	}
	op, err := lookupFactory(stageJSON(t, map[string]any{
		"op":         "lookup",
		"dataset":    "sites",
		"on":         map[string]any{"left": "site", "right": "id"},
		"select":     []string{"secret"},
		"cacheTtlMs": 60000,
	}), &OpContext{Classic: classic})
	if err != nil {
		t.Fatalf("lookupFactory: %v", err)
	}

	outA1, err := op.Apply(withScope(context.Background(), "ws_a", "p1"), []dsl.Row{{"site": "s1"}})
	if err != nil {
		t.Fatalf("Apply ws_a/p1: %v", err)
	}
	if outA1[0]["secret"] != "alpha-p1" {
		t.Fatalf("ws_a/p1 secret = %v, want alpha-p1", outA1[0]["secret"])
	}

	// Different workspace with same project MUST NOT hit ws_a's cache.
	outB1, err := op.Apply(withScope(context.Background(), "ws_b", "p1"), []dsl.Row{{"site": "s1"}})
	if err != nil {
		t.Fatalf("Apply ws_b/p1: %v", err)
	}
	if outB1[0]["secret"] != "bravo-p1" {
		t.Fatalf("cross-workspace cache leak: got %v, want bravo-p1", outB1[0]["secret"])
	}

	// Same workspace, different project MUST NOT hit p1's cache.
	outA2, err := op.Apply(withScope(context.Background(), "ws_a", "p2"), []dsl.Row{{"site": "s1"}})
	if err != nil {
		t.Fatalf("Apply ws_a/p2: %v", err)
	}
	if outA2[0]["secret"] != "alpha-p2" {
		t.Fatalf("cross-project cache leak: got %v, want alpha-p2", outA2[0]["secret"])
	}

	// Repeat ws_a/p1 MUST hit cache without an extra fetch.
	callsBefore := classic.calls
	outA1Again, err := op.Apply(withScope(context.Background(), "ws_a", "p1"), []dsl.Row{{"site": "s1"}})
	if err != nil {
		t.Fatalf("Apply ws_a/p1 repeat: %v", err)
	}
	if classic.calls != callsBefore {
		t.Fatalf("expected cache hit for ws_a/p1, calls went %d -> %d", callsBefore, classic.calls)
	}
	if outA1Again[0]["secret"] != "alpha-p1" {
		t.Fatalf("ws_a/p1 repeat secret = %v, want alpha-p1", outA1Again[0]["secret"])
	}
}

func TestWave1_LookupCache_ImmutableAgainstDownstreamMutation(t *testing.T) {
	classic := &countingClassic{
		result: dsl.NewQueryResult([]dsl.Row{
			{
				"id":   "a",
				"name": "Alpha",
				"meta": map[string]any{"tier": "gold"},
				"tags": []any{"t1"},
			},
		}),
	}
	op, err := lookupFactory(stageJSON(t, map[string]any{
		"op":         "lookup",
		"dataset":    "sites",
		"on":         map[string]any{"left": "site", "right": "id"},
		"cacheTtlMs": 60000,
	}), &OpContext{Classic: classic})
	if err != nil {
		t.Fatalf("lookupFactory: %v", err)
	}

	ctx := withScope(context.Background(), "ws1", "p1")
	out1, err := op.Apply(ctx, []dsl.Row{{"site": "a"}})
	if err != nil {
		t.Fatalf("Apply 1: %v", err)
	}
	// Downstream stage mutates output row and nested values in place.
	out1[0]["name"] = "CORRUPTED"
	out1[0]["meta"].(map[string]any)["tier"] = "hacked"
	out1[0]["tags"].([]any)[0] = "pwned"

	out2, err := op.Apply(ctx, []dsl.Row{{"site": "a"}})
	if err != nil {
		t.Fatalf("Apply 2: %v", err)
	}
	if out2[0]["name"] != "Alpha" {
		t.Fatalf("cached scalar corrupted: %v", out2[0]["name"])
	}
	if out2[0]["meta"].(map[string]any)["tier"] != "gold" {
		t.Fatalf("cached nested map corrupted: %v", out2[0]["meta"])
	}
	if out2[0]["tags"].([]any)[0] != "t1" {
		t.Fatalf("cached nested slice corrupted: %v", out2[0]["tags"])
	}
}

func TestWave1_Lookup_LeftJoinAsPrefixPopulatesNullsOnUnmatched(t *testing.T) {
	right := &stubClassic{result: dsl.NewQueryResult([]dsl.Row{
		{"id": "a", "name": "Alpha", "region": "us"},
	})}
	op, err := lookupFactory(stageJSON(t, map[string]any{
		"op":      "lookup",
		"dataset": "sites",
		"on":      map[string]any{"left": "site", "right": "id"},
		"as":      "site",
		"select":  []string{"name", "region"},
		"mode":    "left",
	}), &OpContext{Classic: right})
	if err != nil {
		t.Fatalf("lookupFactory: %v", err)
	}
	unmatched := dsl.Row{"x": 2, "site": "missing"}
	out, err := op.Apply(withScope(context.Background(), "ws1", ""), []dsl.Row{unmatched})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(out) != 1 {
		t.Fatalf("len(out) = %d, want 1", len(out))
	}
	if v, present := out[0]["site_name"]; !present || v != nil {
		t.Fatalf("expected site_name present and nil on unmatched row, got present=%v val=%v", present, v)
	}
	if v, present := out[0]["site_region"]; !present || v != nil {
		t.Fatalf("expected site_region present and nil on unmatched row, got present=%v val=%v", present, v)
	}
	if _, leaked := unmatched["site_name"]; leaked {
		t.Fatalf("unmatched input row was mutated in place")
	}
}

func TestWave1_ParseInterval_RejectsNonPositiveAndOverflowDaysWeeks(t *testing.T) {
	for _, bad := range []string{"0d", "-1d", "0w", "-2w", "999999999999d", "999999999999w", "1x2d"} {
		t.Run(bad, func(t *testing.T) {
			if dur, err := parseInterval(bad); err == nil {
				t.Fatalf("parseInterval(%q) = %v, expected error", bad, dur)
			}
		})
	}
}

func TestWave1_Gapfill_EnforcesMaxRowsAndContextCancel(t *testing.T) {
	classic := &stubClassic{result: dsl.NewQueryResult([]dsl.Row{
		{"ts": "2026-01-01T00:00:00Z", "v": 1.0},
	})}
	exec := NewExecutor(classic, &OpContext{}, ExecutorConfig{MaxStages: 8, MaxRows: 20})
	q := &dsl.QueryDSL{
		Mode: "pipe",
		From: dsl.FromClause{Dataset: "metrics"},
		Pipe: []dsl.PipeStage{
			wave1Stage(t, map[string]any{
				"op": "merge",
				"sources": []any{
					map[string]any{
						"pipe": []any{
							map[string]any{
								"op":       "gapfill",
								"field":    "ts",
								"interval": "1s",
								"from":     "2026-01-01T00:00:00Z",
								"to":       "2026-01-02T00:00:00Z", // 86,401 rows >> MaxRows(20)
							},
							map[string]any{"op": "limit", "n": 1},
						},
					},
				},
			}),
		},
	}
	_, err := exec.Execute(context.Background(), q, "ws1", "")
	if err == nil {
		t.Fatal("expected gapfill to fail when synthetic rows exceed MaxRows")
	}

	// Context cancellation check inside gapfill loop.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	op, err := gapfillFactory(stageJSON(t, map[string]any{
		"op":       "gapfill",
		"field":    "ts",
		"interval": "1s",
		"from":     "2026-01-01T00:00:00Z",
		"to":       "2026-01-02T00:00:00Z",
	}), nil)
	if err != nil {
		t.Fatalf("gapfillFactory: %v", err)
	}
	if _, err := op.Apply(ctx, []dsl.Row{{"ts": "2026-01-01T00:00:00Z", "v": 1.0}}); err == nil {
		t.Fatal("expected gapfill to honour canceled context")
	}
}

func TestWave1_Histogram_CapsBinsAndHandlesConstantData(t *testing.T) {
	if _, err := histogramFactory(stageJSON(t, map[string]any{
		"op":    "histogram",
		"field": "v",
		"bins":  10001,
	}), nil); err == nil {
		t.Fatal("expected histogramFactory to reject bins > 10000")
	}

	// Constant-value dataset (min == max) must succeed instead of erroring.
	op, err := histogramFactory(stageJSON(t, map[string]any{
		"op":    "histogram",
		"field": "v",
		"bins":  4,
	}), nil)
	if err != nil {
		t.Fatalf("histogramFactory: %v", err)
	}
	out, err := op.Apply(context.Background(), []dsl.Row{
		{"v": 42.0},
		{"v": 42.0},
		{"v": 42.0},
	})
	if err != nil {
		t.Fatalf("histogram on constant values failed: %v", err)
	}
	if len(out) != 4 {
		t.Fatalf("expected 4 bins, got %d", len(out))
	}
	totalCount := 0
	for _, b := range out {
		totalCount += b["count"].(int)
	}
	if totalCount != 3 {
		t.Fatalf("total count across bins = %d, want 3", totalCount)
	}
}

func TestWave1_Pivot_CapsColumnsAndCells(t *testing.T) {
	op, err := pivotFactory(stageJSON(t, map[string]any{
		"op":         "pivot",
		"rowKeys":    []string{"r"},
		"columnKey":  "c",
		"valueField": "v",
	}), nil)
	if err != nil {
		t.Fatalf("pivotFactory: %v", err)
	}

	// > 1000 distinct pivoted columns must be rejected.
	rows := make([]dsl.Row, 1005)
	for i := range rows {
		rows[i] = dsl.Row{"r": "row1", "c": fmt.Sprintf("col_%d", i), "v": i}
	}
	if _, err := op.Apply(context.Background(), rows); err == nil {
		t.Fatal("expected pivot to reject > 1000 distinct pivoted columns")
	}

	// Cell matrix cap under small MaxRows budget (MaxRows=10 -> maxCells=100; 20 rows x 10 cols = 200 cells).
	cellRows := make([]dsl.Row, 0, 30)
	for r := 0; r < 20; r++ {
		cellRows = append(cellRows, dsl.Row{"r": fmt.Sprintf("r%d", r), "c": fmt.Sprintf("c%d", r%10), "v": 1})
	}
	for c := 0; c < 10; c++ {
		cellRows = append(cellRows, dsl.Row{"r": "r0", "c": fmt.Sprintf("c%d", c), "v": 1})
	}
	classic := &stubClassic{result: dsl.NewQueryResult(cellRows)}
	exec := NewExecutor(classic, &OpContext{}, ExecutorConfig{MaxStages: 8, MaxRows: 35})
	// Wait: with MaxRows=35, maxCells=350. Let's make 30 rows x 15 cols = 450 > 350!
	cellRows = cellRows[:0]
	for r := 0; r < 20; r++ {
		cellRows = append(cellRows, dsl.Row{"r": fmt.Sprintf("r%d", r), "c": "c0", "v": 1})
	}
	for c := 0; c < 15; c++ {
		cellRows = append(cellRows, dsl.Row{"r": "r0", "c": fmt.Sprintf("c%d", c), "v": 1})
	}
	// len(cellRows) == 35 <= MaxRows(35), distinct rows = 20, distinct cols = 15 -> 300 cells; let's use 25 rows + 16 cols with MaxRows=45 -> 25*16 = 400 <= 450, wait: 30 rows + 20 cols = 50 input rows, MaxRows=50 -> maxCells=500, 30*20=600 > 500!
	cellRows = cellRows[:0]
	for r := 0; r < 30; r++ {
		cellRows = append(cellRows, dsl.Row{"r": fmt.Sprintf("r%d", r), "c": "c0", "v": 1})
	}
	for c := 0; c < 20; c++ {
		cellRows = append(cellRows, dsl.Row{"r": "r0", "c": fmt.Sprintf("c%d", c), "v": 1})
	}
	classic.result = dsl.NewQueryResult(cellRows)
	exec = NewExecutor(classic, &OpContext{}, ExecutorConfig{MaxStages: 8, MaxRows: 50})
	q := &dsl.QueryDSL{
		Mode: "pipe",
		From: dsl.FromClause{Dataset: "m"},
		Pipe: []dsl.PipeStage{
			wave1Stage(t, map[string]any{
				"op":         "pivot",
				"rowKeys":    []string{"r"},
				"columnKey":  "c",
				"valueField": "v",
			}),
		},
	}
	if _, err := exec.Execute(context.Background(), q, "ws1", ""); err == nil {
		t.Fatal("expected pivot to reject cell matrix exceeding budget")
	}
}

func TestWave1_ExpansionOps_EnforceMaxRowsIncrementally(t *testing.T) {
	// 1. crossJoin: 10 x 10 = 100 > MaxRows(25)
	leftRows := make([]dsl.Row, 10)
	rightRows := make([]dsl.Row, 10)
	for i := 0; i < 10; i++ {
		leftRows[i] = dsl.Row{"a": i}
		rightRows[i] = dsl.Row{"b": i}
	}
	cjClassic := &tenantScopedClassic{
		data: map[string][]dsl.Row{
			"ws1/": rightRows,
		},
	}
	// Primary query returns leftRows, secondary returns rightRows.
	seq := &seqClassic{results: []*dsl.QueryResult{
		dsl.NewQueryResult(leftRows),
		dsl.NewQueryResult(rightRows),
	}}
	_ = cjClassic
	exec := NewExecutor(seq, &OpContext{Classic: seq}, ExecutorConfig{MaxStages: 8, MaxRows: 25})
	qCJ := &dsl.QueryDSL{
		Mode: "pipe",
		From: dsl.FromClause{Dataset: "left"},
		Pipe: []dsl.PipeStage{
			wave1Stage(t, map[string]any{"op": "crossJoin", "dataset": "right"}),
		},
	}
	if _, err := exec.Execute(context.Background(), qCJ, "ws1", ""); err == nil {
		t.Fatal("expected crossJoin to fail before allocating > MaxRows")
	}

	// 2. flatten: 1 row with 50 items > MaxRows(10), followed by limit 1!
	// Post-hoc check after flatten would catch without limit, or if inside merge/applyChain!
	// Testing via applyChain (flatten -> limit 1) proves flatten ITSELF enforces MaxRows during expansion!
	bigArr := make([]any, 50)
	for i := range bigArr {
		bigArr[i] = i
	}
	fClassic := &stubClassic{result: dsl.NewQueryResult([]dsl.Row{{"arr": bigArr}})}
	fExec := NewExecutor(fClassic, &OpContext{}, ExecutorConfig{MaxStages: 8, MaxRows: 10})
	qFlat := &dsl.QueryDSL{
		Mode: "pipe",
		From: dsl.FromClause{Dataset: "d"},
		Pipe: []dsl.PipeStage{
			wave1Stage(t, map[string]any{
				"op": "merge",
				"sources": []any{
					map[string]any{
						"pipe": []any{
							map[string]any{"op": "flatten", "field": "arr"},
							map[string]any{"op": "limit", "n": 1},
						},
					},
				},
			}),
		},
	}
	if _, err := fExec.Execute(context.Background(), qFlat, "ws1", ""); err == nil {
		t.Fatal("expected flatten inside sub-pipe to enforce MaxRows before downstream limit hides expansion")
	}

	// 3. unpivot: 5 rows x 6 valueCols = 30 > MaxRows(10), followed by limit 1 inside merge!
	uRows := make([]dsl.Row, 5)
	for i := range uRows {
		uRows[i] = dsl.Row{"id": i, "c1": 1, "c2": 2, "c3": 3, "c4": 4, "c5": 5, "c6": 6}
	}
	uClassic := &stubClassic{result: dsl.NewQueryResult(uRows)}
	uExec := NewExecutor(uClassic, &OpContext{}, ExecutorConfig{MaxStages: 8, MaxRows: 10})
	qUnpivot := &dsl.QueryDSL{
		Mode: "pipe",
		From: dsl.FromClause{Dataset: "d"},
		Pipe: []dsl.PipeStage{
			wave1Stage(t, map[string]any{
				"op": "merge",
				"sources": []any{
					map[string]any{
						"pipe": []any{
							map[string]any{"op": "unpivot", "idCols": []string{"id"}, "nameAs": "k", "valueAs": "v"},
							map[string]any{"op": "limit", "n": 1},
						},
					},
				},
			}),
		},
	}
	if _, err := uExec.Execute(context.Background(), qUnpivot, "ws1", ""); err == nil {
		t.Fatal("expected unpivot inside sub-pipe to enforce MaxRows during expansion")
	}
}

func TestWave1_SubPipes_EnforceDepthAndCumulativeMaxStages(t *testing.T) {
	// 1. Sub-pipe recursion depth > 8 must fail cleanly.
	nested := map[string]any{"op": "tap"}
	for depth := 0; depth < 10; depth++ {
		nested = map[string]any{
			"op":      "merge",
			"sources": []any{map[string]any{"pipe": []any{nested}}},
		}
	}
	classic := &stubClassic{result: dsl.NewQueryResult([]dsl.Row{{"x": 1}})}
	exec := NewExecutor(classic, &OpContext{}, ExecutorConfig{MaxStages: 100, MaxRows: 100})
	qDeep := &dsl.QueryDSL{
		Mode: "pipe",
		From: dsl.FromClause{Dataset: "d"},
		Pipe: []dsl.PipeStage{wave1Stage(t, nested)},
	}
	if _, err := exec.Execute(context.Background(), qDeep, "ws1", ""); err == nil {
		t.Fatal("expected nested merge deeper than maxSubPipeDepth(8) to be rejected")
	}

	// 2. Cumulative stage budget across sub-pipes: top-level has 1 stage, sub-pipe has 6 stages > MaxStages(5).
	taps := make([]any, 6)
	for i := range taps {
		taps[i] = map[string]any{"op": "tap"}
	}
	stageExec := NewExecutor(classic, &OpContext{}, ExecutorConfig{MaxStages: 5, MaxRows: 100})
	qManyStages := &dsl.QueryDSL{
		Mode: "pipe",
		From: dsl.FromClause{Dataset: "d"},
		Pipe: []dsl.PipeStage{
			wave1Stage(t, map[string]any{
				"op":      "merge",
				"sources": []any{map[string]any{"pipe": taps}},
			}),
		},
	}
	if _, err := stageExec.Execute(context.Background(), qManyStages, "ws1", ""); err == nil {
		t.Fatal("expected cumulative sub-pipe stage count > MaxStages(5) to be rejected")
	}
}

func TestWave1_PipeFilter_WhereDepthCap(t *testing.T) {
	w := &dsl.WhereClause{Field: "x", Op: "==", Value: 1}
	for i := 0; i < 70; i++ {
		w = &dsl.WhereClause{Not: w}
	}
	op := &filterOp{cfg: FilterConfig{Where: w}}
	_, err := op.Apply(context.Background(), []dsl.Row{{"x": 1}})
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "depth") {
		t.Fatalf("expected depth limit error in pipe filter, got: %v", err)
	}
}

type seqClassic struct {
	idx     int
	results []*dsl.QueryResult
}

func (s *seqClassic) Execute(_ context.Context, _ *dsl.QueryDSL, _, _ string) (*dsl.QueryResult, error) {
	if s.idx >= len(s.results) {
		return dsl.NewQueryResult(nil), nil
	}
	res := s.results[s.idx]
	s.idx++
	return res, nil
}

func wave1Stage(t *testing.T, m map[string]any) dsl.PipeStage {
	t.Helper()
	raw := stageJSON(t, m)
	var st dsl.PipeStage
	if err := st.UnmarshalJSON(raw); err != nil {
		t.Fatalf("unmarshal stage: %v", err)
	}
	return st
}
