package expand

import (
	"context"
	"testing"

	"github.com/xraph/dql/dsl"
)

type batchUserStub struct {
	singleCalls int
	batchCalls  int
	users       map[string]*User
}

func (s *batchUserStub) GetUser(_ context.Context, id string) (*User, error) {
	s.singleCalls++
	return s.users[id], nil
}

func (s *batchUserStub) GetUsers(_ context.Context, ids []string) (map[string]map[string]any, error) {
	s.batchCalls++
	out := make(map[string]map[string]any, len(ids))
	for _, id := range ids {
		if u, ok := s.users[id]; ok && u != nil {
			out[id] = map[string]any{
				"id":           u.ID,
				"display_name": u.DisplayName,
				"email":        u.Email,
				"avatar_url":   u.AvatarURL,
				"_type":        "user",
			}
		}
	}
	return out, nil
}

type batchTeamStub struct {
	singleCalls int
	batchCalls  int
	teams       map[string]*Team
}

func (s *batchTeamStub) GetTeam(_ context.Context, id string) (*Team, error) {
	s.singleCalls++
	return s.teams[id], nil
}

func (s *batchTeamStub) GetTeams(_ context.Context, ids []string) (map[string]map[string]any, error) {
	s.batchCalls++
	out := make(map[string]map[string]any, len(ids))
	for _, id := range ids {
		if t, ok := s.teams[id]; ok && t != nil {
			out[id] = map[string]any{
				"id":    t.ID,
				"name":  t.Name,
				"_type": "team",
			}
		}
	}
	return out, nil
}

type datasetResolverStub struct {
	calls int
	rows  map[string]map[string]map[string]any // dataset -> id -> meta
}

func (s *datasetResolverStub) ResolveDatasetRows(_ context.Context, dataset, _ string, ids []string) (map[string]map[string]any, error) {
	s.calls++
	out := make(map[string]map[string]any)
	for _, id := range ids {
		if rec, ok := s.rows[dataset][id]; ok {
			out[id] = rec
		}
	}
	return out, nil
}

type singleOnlyUserStub struct {
	calls int
	users map[string]*User
}

func (s *singleOnlyUserStub) GetUser(_ context.Context, id string) (*User, error) {
	s.calls++
	return s.users[id], nil
}

func TestWave3_Expander_BatchResolversDatasetRefsAndFallback(t *testing.T) {
	uStub := &batchUserStub{users: map[string]*User{
		"u1": {ID: "u1", DisplayName: "Alice", Email: "a@x.io"},
		"u2": {ID: "u2", DisplayName: "Bob", Email: "b@x.io"},
	}}
	tStub := &batchTeamStub{teams: map[string]*Team{
		"t1": {ID: "t1", Name: "Core"},
	}}
	dStub := &datasetResolverStub{rows: map[string]map[string]map[string]any{
		"sites": {
			"s1": {"id": "s1", "name": "Plant Alpha", "_type": "sites"},
		},
	}}

	exp := NewExpander(uStub, tStub)
	exp.SetDatasetResolver(dStub)

	ds := &dsl.DatasetInfo{
		Name: "workorders",
		Columns: []dsl.ColumnMeta{
			{Name: "owner_id", RefDataset: "@user"},
			{Name: "team_id", RefDataset: "@team"},
			{Name: "site_id", RefDataset: "sites", RefColumn: "id"},
			{Name: "title"},
		},
	}
	res := &dsl.QueryResult{
		Rows: []dsl.Row{
			{"owner_id": "u1", "created_by": "u2", "team_id": "t1", "site_id": "s1", "title": "Fix pump"},
			{"owner_id": "u2", "created_by": "u1", "team_id": "t1", "site_id": "s1", "title": "Check valve"},
		},
	}

	if err := exp.Expand(context.Background(), res, &dsl.ExpandConfig{All: true}, ds); err != nil {
		t.Fatalf("Expand: %v", err)
	}
	if uStub.batchCalls != 1 || uStub.singleCalls != 0 {
		t.Fatalf("expected 1 batch user call and 0 single calls, got batch=%d single=%d", uStub.batchCalls, uStub.singleCalls)
	}
	if tStub.batchCalls != 1 || tStub.singleCalls != 0 {
		t.Fatalf("expected 1 batch team call and 0 single calls, got batch=%d single=%d", tStub.batchCalls, tStub.singleCalls)
	}
	if dStub.calls != 1 {
		t.Fatalf("expected 1 dataset resolver call, got %d", dStub.calls)
	}

	meta0, _ := res.Rows[0]["_meta"].(map[string]any)
	if meta0 == nil || meta0["site_id"] == nil || meta0["owner_id"] == nil || meta0["team_id"] == nil {
		t.Fatalf("missing expanded _meta entries: %+v", meta0)
	}

	// Verify single-item fallback when resolver does not implement BatchUserResolver.
	single := &singleOnlyUserStub{users: map[string]*User{"u1": {ID: "u1", DisplayName: "Alice"}}}
	expFallback := NewExpander(single, nil)
	fbRes := &dsl.QueryResult{Rows: []dsl.Row{{"created_by": "u1"}}}
	if err := expFallback.Expand(context.Background(), fbRes, &dsl.ExpandConfig{Columns: []string{"created_by"}}, ds); err != nil {
		t.Fatalf("Expand fallback: %v", err)
	}
	if single.calls != 1 {
		t.Fatalf("expected 1 single GetUser fallback call, got %d", single.calls)
	}

	// Verify non-reference explicit column returns error.
	if err := exp.Expand(context.Background(), fbRes, &dsl.ExpandConfig{Columns: []string{"title"}}, ds); err == nil {
		t.Fatal("expected error when expanding non-reference column")
	}
}
