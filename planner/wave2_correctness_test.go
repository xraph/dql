package planner

import (
	"context"
	"strings"
	"testing"

	"github.com/xraph/dql/dsl"
	"github.com/xraph/dql/internal/qhelp"
	"github.com/xraph/dql/sqlgen"
)

func TestWave2_Planner_CountStarAndAllOrNothingAggregates(t *testing.T) {
	pl, _ := newTestPlanner()

	// 1. COUNT(*) (Field: "*" or "") must push to SQL!
	for _, field := range []string{"*", ""} {
		plan, err := pl.Plan(context.Background(), &dsl.QueryDSL{
			From:      dsl.FromClause{Dataset: "sensors"},
			GroupBy:   []string{"sensor_id"},
			Aggregate: []dsl.AggregateClause{{Fn: "COUNT", Field: field, As: "cnt"}},
		}, "ws1")
		if err != nil {
			t.Fatalf("Plan COUNT(%q): %v", field, err)
		}
		if len(plan.PushedAggs) != 1 || qhelp.ContainsAny(plan.InMemory, "aggregate") {
			t.Fatalf("COUNT(%q) failed to push to SQL: PushedAggs=%+v InMemory=%+v", field, plan.PushedAggs, plan.InMemory)
		}
	}

	// 2. Mixed pushable + non-pushable aggregates (SUM + MEDIAN) must push NEITHER
	// PushedGroup NOR PushedAggs (all-or-nothing) so in-memory aggregation sees raw rows!
	mixedPlan, err := pl.Plan(context.Background(), &dsl.QueryDSL{
		From:    dsl.FromClause{Dataset: "sensors"},
		GroupBy: []string{"sensor_id"},
		Aggregate: []dsl.AggregateClause{
			{Fn: "SUM", Field: "value", As: "s"},
			{Fn: "MEDIAN", Field: "value", As: "m"},
		},
	}, "ws1")
	if err != nil {
		t.Fatalf("Plan mixed aggs: %v", err)
	}
	if len(mixedPlan.PushedGroup) != 0 || len(mixedPlan.PushedAggs) != 0 {
		t.Fatalf("partial aggregate pushdown corrupts groups: PushedGroup=%v PushedAggs=%v", mixedPlan.PushedGroup, mixedPlan.PushedAggs)
	}
	if !qhelp.ContainsAny(mixedPlan.InMemory, "aggregate") {
		t.Fatalf("expected in-memory aggregate op, got %v", mixedPlan.InMemory)
	}
}

func TestWave2_Planner_MultiHopJoinLeftAlias(t *testing.T) {
	resolver := &mockSchemaResolver{
		datasets: map[string]*dsl.DatasetInfo{
			"orders": {
				ID: "ds1", Name: "orders", TableName: "ds_orders",
				Columns: []dsl.ColumnMeta{
					{Name: "id", Type: "string", Source: "raw"},
					{Name: "customer_id", Type: "string", Source: "raw"},
					{Name: "workspace_id", Type: "string", Source: "raw"},
				},
			},
			"customers": {
				ID: "ds2", Name: "customers", TableName: "ds_customers",
				Columns: []dsl.ColumnMeta{
					{Name: "id", Type: "string", Source: "raw"},
					{Name: "region_id", Type: "string", Source: "raw"},
					{Name: "workspace_id", Type: "string", Source: "raw"},
				},
			},
			"regions": {
				ID: "ds3", Name: "regions", TableName: "ds_regions",
				Columns: []dsl.ColumnMeta{
					{Name: "id", Type: "string", Source: "raw"},
					{Name: "name", Type: "string", Source: "raw"},
					{Name: "workspace_id", Type: "string", Source: "raw"},
				},
			},
		},
	}
	pl := NewPlanner(resolver, testScope())
	plan, err := pl.Plan(context.Background(), &dsl.QueryDSL{
		From: dsl.FromClause{Dataset: "orders"},
		Join: []dsl.JoinClause{
			{Dataset: "customers", Alias: "c", Type: "inner", On: dsl.JoinOn{Left: "customer_id", Right: "c.id"}},
			{Dataset: "regions", Alias: "r", Type: "left", On: dsl.JoinOn{Left: "c.region_id", Right: "r.id"}},
		},
	}, "ws1")
	if err != nil {
		t.Fatalf("Plan multi-hop join: %v", err)
	}
	sql, _, err := sqlgen.GenerateSQL(plan, testScope())
	if err != nil {
		t.Fatalf("GenerateSQL: %v", err)
	}
	if !strings.Contains(sql, `LEFT JOIN "ds_regions" AS "r" ON "c"."region_id" = "r"."id"`) {
		t.Fatalf("multi-hop join lost left alias 'c'; SQL = %s", sql)
	}
}

func TestWave2_Planner_SelectExprAndOrderByExprKeepRawColumns(t *testing.T) {
	pl, _ := newTestPlanner()
	plan, err := pl.Plan(context.Background(), &dsl.QueryDSL{
		From: dsl.FromClause{Dataset: "sensors"},
		Select: []dsl.SelectField{
			{Field: "id"},
			{Expr: "value * 2", As: "v2"},
		},
		OrderBy: []dsl.OrderByClause{{Expr: "value * 2", Dir: "desc"}},
	}, "ws1")
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if plan.PushedSelect != nil {
		t.Fatalf("expected PushedSelect == nil (SELECT *) when Select.Expr is used, got %v", plan.PushedSelect)
	}
	if !qhelp.ContainsAny(plan.InMemory, "select_expr") {
		t.Fatalf("expected select_expr in plan.InMemory, got %v", plan.InMemory)
	}
}
