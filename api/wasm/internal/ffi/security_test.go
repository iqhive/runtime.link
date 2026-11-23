package ffi_test

import (
	"context"
	"reflect"
	"testing"

	"github.com/iqhive/runtime.link/api/wasm/internal/ffi"
)

func panicFrom(call func()) (failure any) {
	defer func() { failure = recover() }()
	call()
	return nil
}

// Decoding a handle that already contains the requested reference kind must
// retain the reflect.Value in the handle table. Calling Interface on it returns
// the contained Go value, which cannot be asserted back to reflect.Value.
func TestDecodeDirectReferenceHandles(t *testing.T) {
	for _, test := range []struct {
		name  string
		setup func(ffi.API) (decode func(), free func(), use func())
	}{
		{"channel", func(bridge ffi.API) (func(), func(), func()) {
			function := bridge.NewFunction(func(chan int64) {})
			rtype := bridge.Type.Arg(bridge.Structure.Type(ffi.Structure(function)), 0)
			channel := bridge.Channel.Make(rtype, 1)
			var decoded ffi.Channel
			return func() { decoded = bridge.Structure.Decode.Chan(bridge.Channel.Data(channel)) },
				func() { bridge.Channel.Free(channel) },
				func() {
					if got := bridge.Channel.Cap(decoded); got != 1 {
						panic(got)
					}
				}
		}},
		{"function", func(bridge ffi.API) (func(), func(), func()) {
			function := bridge.NewFunction(func() {})
			var decoded ffi.Function
			return func() { decoded = bridge.Structure.Decode.Func(ffi.Structure(function)) },
				func() { bridge.Function.Free(function) },
				func() {
					if bridge.Function.Nil(decoded) {
						panic("decoded function is nil")
					}
				}
		}},
		{"map", func(bridge ffi.API) (func(), func(), func()) {
			function := bridge.NewFunction(func(map[string]int64) {})
			rtype := bridge.Type.Arg(bridge.Structure.Type(ffi.Structure(function)), 0)
			mapping := bridge.Map.Make(rtype)
			var decoded ffi.Map
			return func() { decoded = bridge.Structure.Decode.Map(bridge.Map.Data(mapping)) },
				func() { bridge.Map.Free(mapping) },
				func() {
					if got := bridge.Map.Len(decoded); got != 0 {
						panic(got)
					}
				}
		}},
		{"pointer", func(bridge ffi.API) (func(), func(), func()) {
			function := bridge.NewFunction(func(*int64) {})
			rtype := bridge.Type.Arg(bridge.Structure.Type(ffi.Structure(function)), 0)
			pointer := bridge.Pointer.New(rtype)
			var decoded ffi.Pointer
			return func() { decoded = bridge.Structure.Decode.Pointer(bridge.Pointer.Data(pointer)) },
				func() { bridge.Pointer.Free(pointer) },
				func() {
					if !bridge.Pointer.Nil(decoded) {
						panic("decoded pointer is not nil")
					}
				}
		}},
		{"slice", func(bridge ffi.API) (func(), func(), func()) {
			function := bridge.NewFunction(func([]int64) {})
			rtype := bridge.Type.Arg(bridge.Structure.Type(ffi.Structure(function)), 0)
			slice := bridge.Slice.Make(rtype, 1, 1)
			var decoded ffi.Slice
			return func() { decoded = bridge.Structure.Decode.Slice(bridge.Slice.Data(slice)) },
				func() { bridge.Slice.Free(slice) },
				func() {
					if got := bridge.Slice.Len(decoded); got != 1 {
						panic(got)
					}
				}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			bridge := ffi.New()
			decode, free, use := test.setup(bridge)
			if failure := panicFrom(decode); failure != nil {
				t.Fatalf("decode panicked: %v", failure)
			}
			free()
			if failure := panicFrom(use); failure != nil {
				t.Fatalf("decoded handle did not retain its value: %v", failure)
			}
		})
	}
}

// Appending to a five-element []int64 grows its capacity from four to eight.
// Under a 48-byte limit, that growth must be refused before it allocates: four
// elements use 32 bytes, while the new backing array has room for 64 bytes.
func TestArgumentSliceGrowthChargesCapacityBeforeAllocation(t *testing.T) {
	handles, held := ffi.FewerCaps(16, 48)
	t.Cleanup(func() { ffi.FewerCaps(handles, held) })
	bridge := ffi.New()
	var got []int64
	function := bridge.NewFunction(func(values []int64) { got = values })
	arguments := bridge.Function.Args(function)
	bridge.Structure.Encode.Int64(arguments, 5)
	for i := int64(0); i < 4; i++ {
		bridge.Structure.Encode.Int64(arguments, i)
	}
	if !refuses(func() { bridge.Structure.Encode.Int64(arguments, 4) }) {
		t.Error("growing the argument slice from 32 to 64 bytes was not refused")
	}

	// The four elements that fit are still a valid call after the refused one.
	results := bridge.Function.Call(context.Background(), function, arguments)
	bridge.Structure.Free(results)
	if !reflect.DeepEqual(got, []int64{0, 1, 2, 3}) || cap(got) != 4 {
		t.Errorf("the host received len %d, cap %d, values %v; want len and cap 4", len(got), cap(got), got)
	}
}
