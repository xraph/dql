package sheet

import "testing"

func TestWave1_SpillStore_ReusesSlotAndEnforcesByteCap(t *testing.T) {
	st, err := newSpillStore()
	if err != nil {
		t.Fatalf("newSpillStore: %v", err)
	}
	defer func() { _ = st.Close() }()

	col1 := NewFloatColumn([]float64{1, 2, 3, 4}, nil)
	if !st.Put("a", col1) {
		t.Fatal("initial Put(a) failed")
	}
	firstOffset := st.offset
	if firstOffset <= 0 {
		t.Fatalf("expected positive offset after first Put, got %d", firstOffset)
	}

	// Overwriting "a" with an equal-or-smaller column MUST reuse the existing slot
	// rather than appending endlessly to the spill file.
	col2 := NewFloatColumn([]float64{10, 20, 30, 40}, nil)
	if !st.Put("a", col2) {
		t.Fatal("overwrite Put(a) failed")
	}
	if st.offset != firstOffset {
		t.Fatalf("expected slot reuse to keep offset=%d, got %d", firstOffset, st.offset)
	}
	got, ok := st.Get("a")
	if !ok || got.At(0) != 10.0 || got.At(3) != 40.0 {
		t.Fatalf("restored overwritten column wrong: ok=%v got=%v", ok, got)
	}

	// Enforce total spill byte cap (256 MiB): advancing offset near the cap
	// must cause a Put that exceeds 256 MiB to return false instead of growing unboundedly.
	st.offset = (256 << 20) - 4
	if st.Put("overflow", col1) {
		t.Fatal("expected Put exceeding 256 MiB spill cap to return false")
	}
}
