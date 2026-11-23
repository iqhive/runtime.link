//go:build (linux && (amd64 || arm64)) || (darwin && (amd64 || arm64)) || (windows && amd64)

package ffi

import (
	"reflect"
	"testing"
	"unsafe"
)

func compileResult(compile compiler, fn reflect.Type, foreign Type) (failure any, err error) {
	defer func() { failure = recover() }()
	_, err = compile(fn, foreign)
	return nil, err
}

// A tag is not a trusted source of indices into the Go signature. A bad mapping
// must reject the program, not panic while it is being compiled.
func TestCompilersRejectMoreForeignArgumentsThanGoHas(t *testing.T) {
	_, foreign, err := ParseTag("f func(int,int)int")
	if err != nil {
		t.Fatal(err)
	}
	for name, compile := range map[string]compiler{
		"CompileForSpeed": CompileForSpeed,
		"CompileReliably": CompileReliably,
	} {
		failure, err := compileResult(compile, reflect.TypeFor[func(int32) int32](), foreign)
		if failure != nil || err == nil {
			t.Errorf("%s: error %v, panic %v; want an error and no panic", name, err, failure)
		}
	}
}

func TestCompilersRejectANonFunction(t *testing.T) {
	for name, compile := range map[string]compiler{
		"CompileForSpeed": CompileForSpeed,
		"CompileReliably": CompileReliably,
	} {
		failure, err := compileResult(compile, reflect.TypeFor[int32](), Type{Name: "func"})
		if failure != nil || err == nil {
			t.Errorf("%s: error %v, panic %v; want an error and no panic", name, err, failure)
		}
	}
}

// C calls a callback with the types in its declaration, not with the types of
// the Go function. Accepting a different width or register class makes the
// callback read or write the wrong ABI representation.
func TestCallbackMustMatchItsForeignSignature(t *testing.T) {
	for _, test := range []struct {
		name string
		fn   reflect.Type
		tag  string
	}{
		{"integer argument for a float", reflect.TypeFor[func(float32) int32](), "f func(func(int)int)"},
		{"float result for an integer", reflect.TypeFor[func(int32) float32](), "f func(func(int)int)"},
		{"integer argument for a double", reflect.TypeFor[func(int64) int32](), "f func(func(double)int)"},
		{"argument count", reflect.TypeFor[func(int32) int32](), "f func(func(int,int)int)"},
		{"missing result", reflect.TypeFor[func(int32)](), "f func(func(int)int)"},
		{"unexpected result", reflect.TypeFor[func() int32](), "f func(func())"},
		{"unchecked argument assertion", reflect.TypeFor[func(int32) int32](), "f func(func(int=@1)int)"},
		{"variadic foreign callback", reflect.TypeFor[func(int32) int32](), "f func(func(int...)int)"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, foreign, err := ParseTag(test.tag)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := callback(test.fn, foreign.Args[0]); err == nil {
				t.Errorf("%s with %s: want an error", test.fn, test.tag)
			}
		})
	}
}

func TestCallbackAllowsMatchingABIRepresentations(t *testing.T) {
	for _, test := range []struct {
		fn  reflect.Type
		tag string
	}{
		{reflect.TypeFor[func(uint32) uint32](), "f func(func(int)int)"},
		{reflect.TypeFor[func(bool) int32](), "f func(func(char)int)"},
		{reflect.TypeFor[func(unsafe.Pointer) int32](), "f func(func(uintptr_t)int)"},
		{reflect.TypeFor[func(float32) float64](), "f func(func(float)double)"},
		{reflect.TypeFor[func(string) int32](), "f func(func(&char)int)"},
	} {
		_, foreign, err := ParseTag(test.tag)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := callback(test.fn, foreign.Args[0]); err != nil {
			t.Errorf("%s with %s: %v", test.fn, test.tag, err)
		}
	}
}

// A nil Go function is C's NULL function pointer. Wrapping it in a non-NULL
// thunk makes foreign code call a nil Go function if it checks and then calls.
func TestCompiledNilGoFunctionIsNULL(t *testing.T) {
	for name, isNull := range compiled[func(func(int32) int32) int32](t, "is_null func(func(int)int)int", helper(t, "is_null")) {
		if got := isNull(nil); got != 1 {
			t.Errorf("%s: is_null(nil) = %d, want 1", name, got)
		}
	}
}
