//go:build cgo

package call

import (
	"testing"

	"github.com/iqhive/runtime.link/api/call/internal/cgo"
)

func TestCallbackRejectsArbitraryPointersAsStringsOrFunctions(t *testing.T) {
	if _, err := Make[func(Back[func(string) int32]) int32](helper(t, "is_null"), "func(func(&FILE)int)int"); err == nil {
		t.Error("a FILE pointer was accepted as a NUL-terminated string")
	}
	if _, err := Make[func(Back[func(func(int32) int32) int32]) int32](helper(t, "call_with_twice"), "func(func(&int)int)int"); err == nil {
		t.Error("an int pointer was accepted as a callable function")
	}
}

func TestBorrowedBackDoesNotFreeTheCFunction(t *testing.T) {
	fn, err := Make[func(func(Back[func(int32) int32]) int32) int32](helper(t, "call_with_twice"), "func(func(func(int)int)int)int")
	if err != nil {
		t.Fatal(err)
	}
	if failure := recovered(func() {
		fn(func(received Back[func(int32) int32]) int32 {
			received.Free()
			return 0
		})
	}); failure != nil {
		t.Errorf("freeing a borrowed Back freed C's function: %v", failure)
	}
}

func TestUnknownPlatformTablesAreRejected(t *testing.T) {
	if !cgo.OtherLibrary {
		t.Skip("requires a C library other than the platform's known one")
	}
	if _, err := Make[func(int32) int32](helper(t, "first_of"), "func(int_fast16_t)int_fast16_t"); err == nil {
		t.Error("a call was compiled with another C library's type table")
	}
}

func TestVoidResultAssertionIsRejected(t *testing.T) {
	if _, err := Make[func()](helper(t, "bump"), "func()void>0"); err == nil {
		t.Error("an assertion on a nonexistent result was ignored")
	}
}

func TestInvertedInferenceIsRejected(t *testing.T) {
	if _, err := Make[func() int32](helper(t, "bump_by"), "func(-int!=0)int"); err == nil {
		t.Error("an inverted assertion was used to infer the value it forbids")
	}
}
