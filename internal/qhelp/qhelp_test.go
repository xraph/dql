package qhelp

import (
	"context"
	"testing"
	"time"

	"github.com/xraph/dql/dsl"
)

func TestQHelp_CanonicalAndGroupKeys(t *testing.T) {
	// Distinct NULL vs "<nil>" vs "\x01N"
	kNil := CanonicalKey(nil)
	kStrNil := CanonicalKey("<nil>")
	kSneaky := CanonicalKey("\x01N")
	if kNil == kStrNil || kNil == kSneaky || kStrNil == kSneaky {
		t.Fatalf("canonical key collision: nil=%q '<nil>'=%q sneaky=%q", kNil, kStrNil, kSneaky)
	}

	// Cross-numeric canonicalization (int, int64, float64) without colliding with string "42".
	if CanonicalKey(int(42)) != CanonicalKey(int64(42)) || CanonicalKey(int64(42)) != CanonicalKey(float64(42.0)) {
		t.Fatalf("numeric canonical keys diverged: int=%q int64=%q float64=%q",
			CanonicalKey(int(42)), CanonicalKey(int64(42)), CanonicalKey(float64(42.0)))
	}
	if CanonicalKey(42) == CanonicalKey("42") {
		t.Fatal("int 42 must not collide with string '42'")
	}

	// Embedded NUL bytes in GroupKey must not collide across column boundaries.
	k1 := GroupKey([]string{"a", "b"}, dsl.Row{"a": "x\x00y", "b": "z"})
	k2 := GroupKey([]string{"a", "b"}, dsl.Row{"a": "x", "b": "y\x00z"})
	if k1 == k2 {
		t.Fatalf("embedded NUL caused composite group key collision: %q", k1)
	}
}

func TestQHelp_EqualAndCompareValues(t *testing.T) {
	// Large int64 precision (> 2^53)
	a := int64(9007199254740992)
	b := int64(9007199254740993)
	if EqualValues(a, b) {
		t.Fatal("EqualValues lost int64 precision above 2^53")
	}
	if CompareValues(a, b) >= 0 {
		t.Fatal("CompareValues lost int64 precision above 2^53")
	}

	// Timestamp vs RFC3339 string comparison
	ts := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	if !EqualValues(ts, "2026-05-01T12:00:00Z") {
		t.Fatal("expected time.Time to equal matching RFC3339 string")
	}
	if CompareValues(ts, "2026-05-01T13:00:00Z") >= 0 {
		t.Fatal("expected 12:00 < 13:00")
	}
}

func TestQHelp_MatchLike(t *testing.T) {
	if !MatchLike("100%_done", `100\%\_%`, false) {
		t.Fatal("expected escaped \\% and \\_ to match literal characters")
	}
	if MatchLike("100X_done", `100\%\_%`, false) {
		t.Fatal("escaped \\% must not act as wildcard")
	}
	if !MatchLike("Café", "caf_", true) {
		t.Fatal("expected unicode single-rune _ + case folding to match")
	}
}

func TestQHelp_CheckWhereDepthAndComputeAggregate(t *testing.T) {
	w := &dsl.WhereClause{Field: "a", Op: "==", Value: 1}
	if err := CheckWhereDepth(w); err != nil {
		t.Fatalf("shallow where failed: %v", err)
	}
	for i := 0; i <= MaxWhereDepth+2; i++ {
		w = &dsl.WhereClause{Not: w}
	}
	if err := CheckWhereDepth(w); err == nil {
		t.Fatal("expected CheckWhereDepth error")
	}

	v, err := ComputeAggregate(context.Background(),
		dsl.AggregateClause{Fn: "PERCENTILE", Field: "x", Args: []any{90}, As: "p90"},
		[]dsl.Row{{"x": 10.0}, {"x": 20.0}, {"x": 30.0}},
		nil, nil,
	)
	if err != nil || v != 28.0 {
		t.Fatalf("PERCENTILE(90) = %v, err=%v, want 28.0", v, err)
	}
}
