package ffi

import "testing"

func TestWireLengthRejectsOverflow(t *testing.T) {
	tooLong := uint64(^uint32(0)) + 1
	if maxInt := uint64(^uint(0) >> 1); tooLong > maxInt {
		tooLong = maxInt + 1
	}
	if got := uint32Length(int(tooLong - 1)); uint64(got) != tooLong-1 {
		t.Fatalf("largest representable length = %d, want %d", got, tooLong-1)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("an overflowing wire length was silently truncated")
		}
	}()
	uint32Length(int(tooLong))
}
