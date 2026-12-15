package scope

import (
	"reflect"
	"testing"
)

func TestScope_Methods(t *testing.T) {
	sc := Scope{
		{Name: "workspace_id", Value: "ws_1", Required: true, ScopeJoins: true},
		{Name: "project_id", Value: "proj_1", Required: false, ScopeJoins: false},
		{Name: "region_id", Value: "us", Required: false, ScopeJoins: true},
	}

	if got, want := sc.Names(), []string{"workspace_id", "project_id", "region_id"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Names() = %v, want %v", got, want)
	}

	joinScoped := sc.JoinScoped()
	if len(joinScoped) != 2 || joinScoped[0].Name != "workspace_id" || joinScoped[1].Name != "region_id" {
		t.Fatalf("JoinScoped() = %+v", joinScoped)
	}

	if !sc.Has("workspace_id") || !sc.Has("project_id") || sc.Has("missing_col") {
		t.Fatalf("Has() returned unexpected result")
	}

	var empty Scope
	if len(empty.Names()) != 0 || len(empty.JoinScoped()) != 0 || empty.Has("workspace_id") {
		t.Fatalf("empty Scope methods wrong")
	}
}
