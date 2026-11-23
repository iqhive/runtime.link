//go:build (linux && (amd64 || arm64)) || (darwin && (amd64 || arm64)) || (windows && amd64)

package ffi

import (
	"reflect"
	"testing"
	"unsafe"

	"github.com/iqhive/runtime.link/api/call/internal/cgo"
)

func TestCallbackRejectsPointersThatAreNotStrings(t *testing.T) {
	for _, tag := range []string{
		"f func(func(&FILE)int)",
		"f func(func(long_double)int)",
	} {
		_, foreign, err := ParseTag(tag)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := callback(reflect.TypeFor[func(string) int32](), foreign.Args[0]); err == nil {
			t.Errorf("%s: a string was accepted for an incompatible C value", tag)
		}
	}
}

func TestHashPointerIsNotCompiledAsAValue(t *testing.T) {
	_, foreign, err := ParseTag("ptr_ident func(#char)uintptr_t")
	if err != nil {
		t.Fatal(err)
	}
	for name, compile := range map[string]compiler{"CompileForSpeed": CompileForSpeed, "CompileReliably": CompileReliably} {
		if _, err := compile(reflect.TypeFor[func(unsafe.Pointer) uint64](), foreign); err == nil {
			t.Errorf("%s accepted an unsupported raw pointer argument", name)
		}
	}
}

func TestIntegerResultCannotBecomeAGoPointer(t *testing.T) {
	_, foreign, err := ParseTag("abs func(int)int")
	if err != nil {
		t.Fatal(err)
	}
	for name, compile := range map[string]compiler{"CompileForSpeed": CompileForSpeed, "CompileReliably": CompileReliably} {
		if _, err := compile(reflect.TypeFor[func(int32) *byte](), foreign); err == nil {
			t.Errorf("%s accepted an integer result as a Go pointer", name)
		}
	}
}

func TestCompiledIntegerArgumentToBoolUsesZeroComparison(t *testing.T) {
	for name, identify := range compiled[func(int32) int32](t, "ident_bool func(bool)int", helper(t, "ident_bool")) {
		if got := identify(256); got != 11 {
			t.Errorf("%s: ident_bool(256) = %d, want 11 for true", name, got)
		}
		if got := identify(0); got != 22 {
			t.Errorf("%s: ident_bool(0) = %d, want 22 for false", name, got)
		}
	}
}

func TestSecondResultAssertionIsNotDropped(t *testing.T) {
	_, foreign, err := ParseTag("first_of func(int,int)int>0<5")
	if err != nil {
		t.Fatal(err)
	}
	for name, compile := range map[string]compiler{"CompileForSpeed": CompileForSpeed, "CompileReliably": CompileReliably} {
		if _, err := compile(reflect.TypeFor[func(int32, int32) error](), foreign); err == nil {
			t.Errorf("%s silently ignored the second result assertion", name)
		}
	}
}

func TestResultAssertionUsesTheConvertedCArgument(t *testing.T) {
	for name, first := range compiled[func(int64, int32) error](t, "first_of func(int,int)int=@1", helper(t, "first_of")) {
		if err := first(1<<32, 0); err != nil {
			t.Errorf("%s: C received and returned zero, but the assertion failed: %v", name, err)
		}
	}
}

func TestLegacyCompilerRejectsUnknownPlatformTables(t *testing.T) {
	if !cgo.OtherLibrary {
		t.Skip("requires a C library other than the platform's known one")
	}
	_, foreign, err := ParseTag("f func(int_fast16_t)int_fast16_t")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := CompileReliably(reflect.TypeFor[func(int32) int32](), foreign); err == nil {
		t.Error("a call was compiled with another C library's type table")
	}
}
