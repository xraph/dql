package planner

import (
	"context"
	"strings"
	"testing"

	"github.com/xraph/dql/dsl"
)

func TestWave1_Planner_WhereDepthCapAndImmutability(t *testing.T) {
	resolver := &mockSchemaResolver{
		datasets: map[string]*dsl.DatasetInfo{
			"ver": {
				ID: "ds1", Name: "ver", TableName: "ds_ver",
				Versioned: true,
				Columns: []dsl.ColumnMeta{
					{Name: "id", Type: "string", Source: "raw"},
					{Name: "_is_current", Type: "bool", Source: "raw"},
				},
			},
		},
	}
	pl := NewPlanner(resolver, testScope())

	// 1. Deep WhereClause must fail cleanly instead of overflowing stack.
	deep := &dsl.WhereClause{Field: "id", Op: "==", Value: "1"}
	for i := 0; i < 70; i++ {
		deep = &dsl.WhereClause{Not: deep}
	}
	if _, err := pl.Plan(context.Background(), &dsl.QueryDSL{
		From:  dsl.FromClause{Dataset: "ver"},
		Where: deep,
	}, "ws_1"); err == nil || !strings.Contains(strings.ToLower(err.Error()), "depth") {
		t.Fatalf("expected depth error from Planner.Plan, got: %v", err)
	}

	// 2. Repeated Plan calls on versioned dataset must not mutate caller q.Where.
	origWhere := &dsl.WhereClause{Field: "id", Op: "==", Value: "1"}
	q := &dsl.QueryDSL{
		From:  dsl.FromClause{Dataset: "ver"},
		Where: origWhere,
	}
	for i := 0; i < 3; i++ {
		if _, err := pl.Plan(context.Background(), q, "ws_1"); err != nil {
			t.Fatalf("Plan %d: %v", i, err)
		}
	}
	if q.Where != origWhere || q.Where.Field != "id" || len(q.Where.And) != 0 {
		t.Fatalf("Planner.Plan mutated caller q.Where: %+v", q.Where)
	}
}
