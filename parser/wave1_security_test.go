package parser

import (
	"strings"
	"testing"

	"github.com/xraph/dql/dsl"
)

func TestWave1_Validate_EnforcesWhereDepthCap(t *testing.T) {
	w := &dsl.WhereClause{Field: "x", Op: "==", Value: 1}
	for i := 0; i < 70; i++ {
		w = &dsl.WhereClause{Not: w}
	}
	q := &dsl.QueryDSL{
		From:  dsl.FromClause{Dataset: "events"},
		Where: w,
	}
	errs := Validate(q)
	if len(errs) == 0 {
		t.Fatal("expected Validate to reject WhereClause exceeding max depth")
	}
	found := false
	for _, e := range errs {
		if strings.Contains(strings.ToLower(e.Message), "depth") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected depth error message, got: %v", errs)
	}
}
