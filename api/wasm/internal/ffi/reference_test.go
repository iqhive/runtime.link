package ffi_test

import (
	"context"
	"reflect"
	"testing"

	"github.com/iqhive/runtime.link/api/wasm/internal/ffi"
)

// Reference handles carry their contained reflect.Value, not a reflect.Value
// of that handle or of the reflect.Value wrapper itself. Exercise both a direct
// variable and the stateful argument encoder for each kind.
func TestEncodeReferenceHandles(t *testing.T) {
	for _, test := range []struct {
		name  string
		setup func(ffi.API) (function ffi.Function, arguments ffi.Structure, direct, argument, verify func())
	}{
		{"channel", func(bridge ffi.API) (ffi.Function, ffi.Structure, func(), func(), func()) {
			var received chan int64
			function := bridge.NewFunction(func(value chan int64) { received = value })
			rtype := bridge.Type.Arg(bridge.Structure.Type(ffi.Structure(function)), 0)
			source := bridge.Channel.Make(rtype, 1)
			variable := bridge.Pointer.New(rtype)
			arguments := bridge.Function.Args(function)
			return function, arguments,
				func() { bridge.Structure.Encode.Chan(bridge.Pointer.Data(variable), source) },
				func() { bridge.Structure.Encode.Chan(arguments, source) },
				func() {
					if cap(received) != 1 || bridge.Channel.Cap(bridge.Structure.Decode.Chan(bridge.Pointer.Data(variable))) != 1 {
						panic("channel did not cross")
					}
				}
		}},
		{"function", func(bridge ffi.API) (ffi.Function, ffi.Structure, func(), func(), func()) {
			var received func()
			function := bridge.NewFunction(func(value func()) { received = value })
			rtype := bridge.Type.Arg(bridge.Structure.Type(ffi.Structure(function)), 0)
			source := bridge.NewFunction(func() {})
			variable := bridge.Pointer.New(rtype)
			arguments := bridge.Function.Args(function)
			return function, arguments,
				func() { bridge.Structure.Encode.Func(bridge.Pointer.Data(variable), source) },
				func() { bridge.Structure.Encode.Func(arguments, source) },
				func() {
					if received == nil || bridge.Function.Nil(bridge.Structure.Decode.Func(bridge.Pointer.Data(variable))) {
						panic("function did not cross")
					}
				}
		}},
		{"map", func(bridge ffi.API) (ffi.Function, ffi.Structure, func(), func(), func()) {
			var received map[string]int64
			function := bridge.NewFunction(func(value map[string]int64) { received = value })
			rtype := bridge.Type.Arg(bridge.Structure.Type(ffi.Structure(function)), 0)
			source := bridge.Map.Make(rtype)
			variable := bridge.Pointer.New(rtype)
			arguments := bridge.Function.Args(function)
			return function, arguments,
				func() { bridge.Structure.Encode.Map(bridge.Pointer.Data(variable), source) },
				func() { bridge.Structure.Encode.Map(arguments, source) },
				func() {
					if received == nil || bridge.Map.Len(bridge.Structure.Decode.Map(bridge.Pointer.Data(variable))) != 0 {
						panic("map did not cross")
					}
				}
		}},
		{"pointer", func(bridge ffi.API) (ffi.Function, ffi.Structure, func(), func(), func()) {
			var received *int64
			function := bridge.NewFunction(func(value *int64) { received = value })
			rtype := bridge.Type.Arg(bridge.Structure.Type(ffi.Structure(function)), 0)
			source := bridge.Pointer.New(rtype)
			variable := bridge.Pointer.New(rtype)
			arguments := bridge.Function.Args(function)
			return function, arguments,
				func() { bridge.Structure.Encode.Pointer(bridge.Pointer.Data(variable), source) },
				func() { bridge.Structure.Encode.Pointer(arguments, source) },
				func() {
					if received != nil || !bridge.Pointer.Nil(bridge.Structure.Decode.Pointer(bridge.Pointer.Data(variable))) {
						panic("pointer did not cross")
					}
				}
		}},
		{"slice", func(bridge ffi.API) (ffi.Function, ffi.Structure, func(), func(), func()) {
			var received []int64
			function := bridge.NewFunction(func(value []int64) { received = value })
			rtype := bridge.Type.Arg(bridge.Structure.Type(ffi.Structure(function)), 0)
			source := bridge.Slice.Make(rtype, 1, 1)
			variable := bridge.Pointer.New(rtype)
			arguments := bridge.Function.Args(function)
			return function, arguments,
				func() { bridge.Structure.Encode.Slice(bridge.Pointer.Data(variable), source) },
				func() { bridge.Structure.Encode.Slice(arguments, source) },
				func() {
					if len(received) != 1 || bridge.Slice.Len(bridge.Structure.Decode.Slice(bridge.Pointer.Data(variable))) != 1 {
						panic("slice did not cross")
					}
				}
		}},
		{"type", func(bridge ffi.API) (ffi.Function, ffi.Structure, func(), func(), func()) {
			var received any
			function := bridge.NewFunction(func(value any) { received = value })
			rtype := bridge.Type.Arg(bridge.Structure.Type(ffi.Structure(function)), 0)
			source := bridge.Structure.Type(ffi.Structure(function))
			variable := bridge.Pointer.New(rtype)
			arguments := bridge.Function.Args(function)
			return function, arguments,
				func() { bridge.Structure.Encode.Type(bridge.Pointer.Data(variable), source) },
				func() { bridge.Structure.Encode.Type(arguments, source) },
				func() {
					if _, ok := received.(reflect.Type); !ok {
						panic("type did not cross")
					}
				}
		}},
		{"field", func(bridge ffi.API) (ffi.Function, ffi.Structure, func(), func(), func()) {
			var received reflect.StructField
			function := bridge.NewFunction(func(value reflect.StructField) { received = value })
			rtype := bridge.Type.Arg(bridge.Structure.Type(ffi.Structure(function)), 0)
			source := bridge.Type.Field(rtype, 0)
			variable := bridge.Pointer.New(rtype)
			arguments := bridge.Function.Args(function)
			return function, arguments,
				func() { bridge.Structure.Encode.Field(bridge.Pointer.Data(variable), source) },
				func() { bridge.Structure.Encode.Field(arguments, source) },
				func() {
					if received.Name != "Name" {
						panic("field did not cross")
					}
				}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			bridge := ffi.New()
			function, arguments, direct, argument, verify := test.setup(bridge)
			if failure := panicFrom(direct); failure != nil {
				t.Fatalf("direct encoding panicked: %v", failure)
			}
			if failure := panicFrom(argument); failure != nil {
				t.Fatalf("argument encoding panicked: %v", failure)
			}
			results := bridge.Function.Call(context.Background(), function, arguments)
			bridge.Structure.Free(results)
			verify()
		})
	}
}
