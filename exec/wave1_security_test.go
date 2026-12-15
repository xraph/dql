package exec

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/xraph/dql/dsl"
	"github.com/xraph/dql/scope"
)

type wave1JoinSchema struct{}

func (wave1JoinSchema) ResolveDataset(_ context.Context, _, _, name string) (*dsl.DatasetInfo, error) {
	switch name {
	case "versioned_events":
		return &dsl.DatasetInfo{
			ID: "ds_ve", Name: "versioned_events", TableName: "ds_versioned_events",
			Versioned: true,
			Columns: []dsl.ColumnMeta{
				{Name: "id", Type: "string", Source: "raw"},
				{Name: "workspace_id", Type: "string", Source: "raw"},
				{Name: "project_id", Type: "string", Source: "raw"},
				{Name: "_is_current", Type: "bool", Source: "raw"},
			},
		}, nil
	default:
		return &dsl.DatasetInfo{
			ID: "ds_" + name, Name: name, TableName: "ds_" + name,
			Columns: []dsl.ColumnMeta{
				{Name: "id", Type: "string", Source: "raw"},
				{Name: "site_id", Type: "string", Source: "raw"},
				{Name: "workspace_id", Type: "string", Source: "raw"},
				{Name: "project_id", Type: "string", Source: "raw"},
			},
		}, nil
	}
}

func TestWave1_Engine_DynamicJoinScopePerRequest(t *testing.T) {
	querier := &streamQuerier{rows: nil}
	eng := NewEngine(querier, wave1JoinSchema{}, nopEval{}, EngineConfig{
		// Host ScopeFor conditionally includes project_id (with ScopeJoins: true)
		// only when secondary (projectID) is non-empty!
		ScopeFor: func(ws, proj string) scope.Scope {
			sc := scope.Scope{
				{Name: "workspace_id", Value: ws, Required: true, ScopeJoins: true},
			}
			if proj != "" {
				sc = append(sc, scope.ScopeColumn{
					Name: "project_id", Value: proj, Required: false, ScopeJoins: true,
				})
			}
			return sc
		},
	})

	q := &dsl.QueryDSL{
		From: dsl.FromClause{Dataset: "events"},
		Join: []dsl.JoinClause{{
			Dataset: "sites",
			Alias:   "s",
			Type:    "left",
			On:      dsl.JoinOn{Left: "site_id", Right: "id"},
		}},
	}

	// 1. Explain with projectID = "proj_A" must include project_id in Joins[0].ScopeColumns and ON clause.
	plan, err := eng.Explain(context.Background(), q, "ws_1", "proj_A")
	if err != nil {
		t.Fatalf("Explain: %v", err)
	}
	if !strings.Contains(plan.SQL, `"s"."project_id" = `) {
		t.Fatalf("Explain dropped conditional project_id join scope; SQL = %s", plan.SQL)
	}

	// 2. Execute with projectID = "proj_A" must also scope join ON by project_id.
	if _, err := eng.Execute(context.Background(), q, "ws_1", "proj_A"); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(querier.sqls) == 0 || !strings.Contains(querier.sqls[0], `"s"."project_id" = `) {
		t.Fatalf("Execute dropped conditional project_id join scope; SQLs = %v", querier.sqls)
	}

	// 3. executeClassicStream with projectID = "proj_A" must also scope join ON by project_id.
	querier.sqls = nil
	sr, err := eng.executeClassicStream(context.Background(), q, "ws_1", "proj_A")
	if err != nil {
		t.Fatalf("executeClassicStream: %v", err)
	}
	if sr != nil {
		_ = sr.Source.Close()
	}
	if len(querier.sqls) == 0 || !strings.Contains(querier.sqls[0], `"s"."project_id" = `) {
		t.Fatalf("executeClassicStream dropped conditional project_id join scope; SQLs = %v", querier.sqls)
	}
}

func TestWave1_Engine_DoesNotMutateCallerQueryDSL(t *testing.T) {
	querier := &streamQuerier{rows: nil}
	eng := NewEngine(querier, wave1JoinSchema{}, nopEval{}, EngineConfig{
		DefaultLimit: 50,
		MaxLimit:     100,
		ScopeFor: func(ws, _ string) scope.Scope {
			return scope.Scope{{Name: "workspace_id", Value: ws, Required: true}}
		},
	})

	shared := &dsl.QueryDSL{
		From:      dsl.FromClause{Dataset: "versioned_events"},
		Where:     &dsl.WhereClause{Field: "id", Op: "==", Value: "e1"},
		Aggregate: []dsl.AggregateClause{{Fn: "count", As: "n"}},
		OrderBy:   []dsl.OrderByClause{{Field: "n", Dir: ""}},
	}

	// Run concurrently across 16 goroutines to trigger any race detector violation
	// AND verify caller struct fields remain untouched afterwards.
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			localQ := &streamQuerier{rows: nil}
			localEng := NewEngine(localQ, wave1JoinSchema{}, nopEval{}, EngineConfig{
				DefaultLimit: 50,
				MaxLimit:     100,
				ScopeFor: func(ws, _ string) scope.Scope {
					return scope.Scope{{Name: "workspace_id", Value: ws, Required: true}}
				},
			})
			_, _ = localEng.Explain(context.Background(), shared, "ws_1", "")
			_, _ = localEng.Execute(context.Background(), shared, "ws_1", "")
		}()
	}
	wg.Wait()

	if shared.Limit != nil {
		t.Fatalf("caller q.Limit was mutated to %v, want nil", *shared.Limit)
	}
	if shared.Offset != nil {
		t.Fatalf("caller q.Offset was mutated to %v, want nil", *shared.Offset)
	}
	if shared.Aggregate[0].Fn != "count" {
		t.Fatalf("caller q.Aggregate[0].Fn was mutated to %q, want \"count\"", shared.Aggregate[0].Fn)
	}
	if shared.OrderBy[0].Dir != "" {
		t.Fatalf("caller q.OrderBy[0].Dir was mutated to %q, want \"\"", shared.OrderBy[0].Dir)
	}
	if shared.Where.Field != "id" || len(shared.Where.And) != 0 {
		t.Fatalf("caller q.Where was mutated in-place (accumulated _is_current): %+v", shared.Where)
	}
	_ = eng
}
