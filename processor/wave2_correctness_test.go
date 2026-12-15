package processor

import (
	"context"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/xraph/dql/dsl"
)

type wave2Eval struct{}

func (wave2Eval) Eval(_ context.Context, expr string, row map[string]any) (any, error) {
	switch expr {
	case "price * qty":
		p, _ := row["price"].(float64)
		q, _ := row["qty"].(float64)
		return p * q, nil
	case "-score":
		s, _ := row["score"].(float64)
		return -s, nil
	case "v > 15":
		v, ok := row["v"].(float64)
		return ok && v > 15, nil
	case "sum + cnt":
		s, _ := row["sum"].(float64)
		c, _ := row["cnt"].(int)
		return s + float64(c), nil
	default:
		return row[expr], nil
	}
}

func TestWave2_Processor_BetweenAndLikeSemantics(t *testing.T) {
	row := dsl.Row{"name": "foobar", "cap": "Foobar", "n": 10, "s": "m"}
	cases := []struct {
		name string
		w    *dsl.WhereClause
		want bool
	}{
		{"between num in", &dsl.WhereClause{Field: "n", Op: "between", Value: []any{10, 20}}, true},
		{"between num out", &dsl.WhereClause{Field: "n", Op: "between", Value: []any{11, 20}}, false},
		{"between str in", &dsl.WhereClause{Field: "s", Op: "between", Value: []any{"a", "z"}}, true},
		{"like prefix true", &dsl.WhereClause{Field: "name", Op: "like", Value: "foo%"}, true},
		{"like prefix anchored false", &dsl.WhereClause{Field: "name", Op: "like", Value: "bar%"}, false},
		{"like suffix anchored false", &dsl.WhereClause{Field: "name", Op: "like", Value: "%foo"}, false},
		{"like underscore single rune", &dsl.WhereClause{Field: "name", Op: "like", Value: "f__bar"}, true},
		{"like underscore length mismatch", &dsl.WhereClause{Field: "name", Op: "like", Value: "f_bar"}, false},
		{"like case sensitive", &dsl.WhereClause{Field: "cap", Op: "like", Value: "foo%"}, false},
		{"ilike case insensitive", &dsl.WhereClause{Field: "cap", Op: "ilike", Value: "foo%"}, true},
		{"not_ilike", &dsl.WhereClause{Field: "cap", Op: "not_ilike", Value: "bar%"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := evalSimpleCondition(tc.w, row); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestWave2_Processor_All16AggregatesAndNullSemantics(t *testing.T) {
	t1 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
	rows := []dsl.Row{
		{"v": 10.0, "s": "beta", "ts": t2, "tag": "x"},
		{"v": nil, "s": nil, "ts": nil, "tag": nil},
		{"v": 20.0, "s": "alpha", "ts": t1, "tag": "x"},
		{"v": 30.0, "s": "gamma", "ts": t2, "tag": "y"},
	}
	p := NewProcessor(wave2Eval{})
	plan := &dsl.QueryPlan{InMemory: []string{"aggregate"}}
	q := &dsl.QueryDSL{
		Aggregate: []dsl.AggregateClause{
			{Fn: "COUNT", Field: "v", As: "cnt"},
			{Fn: "COUNT_DISTINCT", Field: "tag", As: "cd"},
			{Fn: "SUM", Field: "v", As: "sum"},
			{Fn: "AVG", Field: "v", As: "avg"},
			{Fn: "MIN", Field: "v", As: "min_v"},
			{Fn: "MAX", Field: "v", As: "max_v"},
			{Fn: "MIN", Field: "s", As: "min_s"},
			{Fn: "MAX", Field: "s", As: "max_s"},
			{Fn: "MIN", Field: "ts", As: "min_ts"},
			{Fn: "MEDIAN", Field: "v", As: "med"},
			{Fn: "PERCENTILE", Field: "v", Args: []any{0.5}, As: "p50"},
			{Fn: "VARIANCE", Field: "v", As: "var"},
			{Fn: "STDEV", Field: "v", As: "sd"},
			{Fn: "FIRST", Field: "s", As: "first_s"},
			{Fn: "LAST", Field: "s", As: "last_s"},
			{Fn: "ARRAY_AGG", Field: "tag", As: "arr"},
			{Fn: "STRING_AGG", Field: "tag", Args: []any{","}, As: "str"},
			{Fn: "COUNTIF", Expr: "v > 15", As: "cif"},
			{Fn: "SUMIF", Field: "v", Expr: "v > 15", As: "sif"},
			{Fn: "EXPR", Expr: "sum + cnt", As: "derived"},
		},
	}
	res, err := p.Process(context.Background(), plan, q, rows)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	r := res.Rows[0]
	if r["cnt"] != 3 || r["cd"] != 2 || r["sum"] != 60.0 || r["avg"] != 20.0 {
		t.Fatalf("basic aggs wrong: %+v", r)
	}
	if r["min_v"] != 10.0 || r["max_v"] != 30.0 {
		t.Fatalf("NULL corrupted min/max: min=%v max=%v", r["min_v"], r["max_v"])
	}
	if r["min_s"] != "alpha" || r["max_s"] != "gamma" || !t1.Equal(r["min_ts"].(time.Time)) {
		t.Fatalf("string/time min/max wrong: %+v", r)
	}
	if r["med"] != 20.0 || r["p50"] != 20.0 || r["var"] != 100.0 || math.Abs(r["sd"].(float64)-10.0) > 1e-9 {
		t.Fatalf("statistical aggs wrong: %+v", r)
	}
	if r["first_s"] != "beta" || r["last_s"] != "gamma" {
		t.Fatalf("first/last wrong: %+v", r)
	}
	if !reflect.DeepEqual(r["arr"], []any{"x", "x", "y"}) || r["str"] != "x,x,y" {
		t.Fatalf("array/string agg wrong: %+v", r)
	}
	if r["cif"] != 2 || r["sif"] != 50.0 || r["derived"] != 63.0 {
		t.Fatalf("conditional/expr aggs wrong: %+v", r)
	}

	// All-NULL AVG/MIN/MAX must return nil.
	nullRes, err := p.Process(context.Background(), plan, &dsl.QueryDSL{
		Aggregate: []dsl.AggregateClause{
			{Fn: "AVG", Field: "v", As: "avg"},
			{Fn: "MIN", Field: "v", As: "min"},
			{Fn: "MAX", Field: "v", As: "max"},
		},
	}, []dsl.Row{{"v": nil}, {"v": nil}})
	if err != nil {
		t.Fatalf("Process all-null: %v", err)
	}
	nr := nullRes.Rows[0]
	if nr["avg"] != nil || nr["min"] != nil || nr["max"] != nil {
		t.Fatalf("expected nil for all-NULL AVG/MIN/MAX, got %+v", nr)
	}
}

func TestWave2_Processor_SelectExprAndOrderByExpr(t *testing.T) {
	p := NewProcessor(wave2Eval{})
	rows := []dsl.Row{
		{"id": "a", "price": 10.0, "qty": 2.0, "score": 10.0},
		{"id": "b", "price": 5.0, "qty": 6.0, "score": 50.0},
	}
	plan := &dsl.QueryPlan{InMemory: []string{"sort", "select_expr"}}
	q := &dsl.QueryDSL{
		Select: []dsl.SelectField{
			{Field: "id"},
			{Expr: "price * qty", As: "line_total"},
		},
		OrderBy: []dsl.OrderByClause{
			{Expr: "-score", Dir: "asc"}, // -50 < -10 -> "b" comes first!
		},
	}
	res, err := p.Process(context.Background(), plan, q, rows)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(res.Rows) != 2 {
		t.Fatalf("len(Rows) = %d, want 2", len(res.Rows))
	}
	if res.Rows[0]["id"] != "b" || res.Rows[0]["line_total"] != 30.0 {
		t.Fatalf("row 0 wrong (OrderBy.Expr / Select.Expr failed): %+v", res.Rows[0])
	}
	if res.Rows[1]["id"] != "a" || res.Rows[1]["line_total"] != 20.0 {
		t.Fatalf("row 1 wrong: %+v", res.Rows[1])
	}
}
