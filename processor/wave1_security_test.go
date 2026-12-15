package processor

import (
	"context"
	"strings"
	"testing"

	"github.com/xraph/dql/dsl"
)

func TestWave1_Processor_EnforcesWhereDepthCap(t *testing.T) {
	w := &dsl.WhereClause{Field: "x", Op: "==", Value: 1}
	for i := 0; i < 70; i++ {
		w = &dsl.WhereClause{Not: w}
	}
	p := NewProcessor(nil)
	_, err := p.FilterRows(context.Background(), w, []dsl.Row{{"x": 1}})
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "depth") {
		t.Fatalf("expected depth limit error from FilterRows, got: %v", err)
	}
}
