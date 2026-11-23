package ffi_test

import "testing"

type enormousEmptyArray [1 << 30]struct{}

// No scalar leaves cross for a zero-sized value, however large its array length
// is. Walking that length would let a guest hang the host without allocating.
func TestEnormousZeroSizedArrayCrossesInConstantTime(t *testing.T) {
	var got enormousEmptyArray
	call(t, t.Context(), func(value enormousEmptyArray) enormousEmptyArray {
		return value
	}, []any{enormousEmptyArray{}}, &got)
}
