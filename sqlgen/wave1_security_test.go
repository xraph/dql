package sqlgen

import (
	"strings"
	"testing"

	"github.com/xraph/dql/dsl"
)

func TestWave1_GenerateSQL_DefenseInDepthValidation(t *testing.T) {
	t.Run("rejects NUL byte in identifiers", func(t *testing.T) {
		plans := []*dsl.QueryPlan{
			{TableName: "bad\x00table"},
			{TableName: "sensors", PushedSelect: []string{"ok", "bad\x00col"}},
			{TableName: "sensors", PushedWhere: &dsl.WhereClause{Field: "bad\x00field", Op: "==", Value: 1}},
		}
		for i, pl := range plans {
			if sql, _, err := GenerateSQL(pl, testScope("ws1", "")); err == nil {
				t.Fatalf("case %d: expected error for NUL byte identifier, got SQL: %s", i, sql)
			}
		}
	})

	t.Run("rejects unsupported SQL aggregate function", func(t *testing.T) {
		plan := &dsl.QueryPlan{
			TableName:  "sensors",
			PushedAggs: []dsl.AggregateClause{{Fn: "pg_sleep(5); --", Field: "v", As: "x"}},
		}
		if sql, _, err := GenerateSQL(plan, testScope("ws1", "")); err == nil {
			t.Fatalf("expected error on unsafe aggregate Fn, got SQL: %s", sql)
		}
	})

	t.Run("rejects unknown join type", func(t *testing.T) {
		plan := &dsl.QueryPlan{
			TableName: "sensors",
			Joins: []dsl.JoinPlan{{
				TableName: "other", Alias: "o", OnLeft: "id", OnRight: "id", Type: "NATURAL; DROP TABLE x; --",
			}},
		}
		if sql, _, err := GenerateSQL(plan, testScope("ws1", "")); err == nil {
			t.Fatalf("expected error on unknown join type, got SQL: %s", sql)
		}
	})

	t.Run("cross join emits valid PostgreSQL with and without scope", func(t *testing.T) {
		unscopedJoin := &dsl.QueryPlan{
			TableName: "sensors",
			Joins: []dsl.JoinPlan{{
				TableName: "dim", Alias: "d", Type: "cross",
			}},
		}
		sql1, _, err := GenerateSQL(unscopedJoin, testScope("ws1", ""))
		if err != nil {
			t.Fatalf("unscoped cross join error: %v", err)
		}
		if !strings.Contains(sql1, `CROSS JOIN "dim" AS "d"`) || strings.Contains(sql1, `CROSS JOIN "dim" AS "d" ON`) {
			t.Fatalf("unscoped CROSS JOIN must not emit ON clause, got: %s", sql1)
		}

		scopedJoin := &dsl.QueryPlan{
			TableName: "sensors",
			Joins: []dsl.JoinPlan{{
				TableName:    "dim",
				Alias:        "d",
				Type:         "cross",
				ScopeColumns: []string{"workspace_id"},
			}},
		}
		sql2, params2, err := GenerateSQL(scopedJoin, testScope("ws1", ""))
		if err != nil {
			t.Fatalf("scoped cross join error: %v", err)
		}
		if strings.Contains(sql2, `CROSS JOIN "dim" AS "d" ON`) {
			t.Fatalf("scoped CROSS JOIN must not emit invalid CROSS JOIN ... ON, got: %s", sql2)
		}
		if !strings.Contains(sql2, `INNER JOIN "dim" AS "d" ON "d"."workspace_id" = $1`) {
			t.Fatalf("scoped CROSS JOIN must emit INNER JOIN ... ON scope predicate, got: %s", sql2)
		}
		if len(params2) != 2 || params2[0] != "ws1" || params2[1] != "ws1" {
			t.Fatalf("unexpected params: %v", params2)
		}
	})

	t.Run("rejects unknown where operator", func(t *testing.T) {
		plan := &dsl.QueryPlan{
			TableName:   "sensors",
			PushedWhere: &dsl.WhereClause{Field: "status", Op: "= 'a' OR 1=1 --", Value: "x"},
		}
		if sql, _, err := GenerateSQL(plan, testScope("ws1", "")); err == nil {
			t.Fatalf("expected error on unknown where op, got SQL: %s", sql)
		}
	})

	t.Run("enforces WhereClause max depth", func(t *testing.T) {
		w := &dsl.WhereClause{Field: "x", Op: "==", Value: 1}
		for i := 0; i < 70; i++ {
			w = &dsl.WhereClause{Not: w}
		}
		plan := &dsl.QueryPlan{
			TableName:   "sensors",
			PushedWhere: w,
		}
		if _, _, err := GenerateSQL(plan, testScope("ws1", "")); err == nil {
			t.Fatal("expected error for deeply nested WhereClause in GenerateSQL")
		}
	})
}
