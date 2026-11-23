package ffi_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/iqhive/runtime.link/api/wasm/internal/ffi"
)

func TestMapKeyChecksLimitsWithoutLeakingAHandle(t *testing.T) {
	handles, held := ffi.FewerCaps(16, 1)
	t.Cleanup(func() { ffi.FewerCaps(handles, held) })
	bridge := ffi.New()
	function := bridge.NewFunction(func(map[[16<<20 + 1]byte]int) {})
	mapping := bridge.Map.Make(bridge.Type.Arg(bridge.Structure.Type(ffi.Structure(function)), 0))
	before := bridge.LiveHandles()
	if !refuses(func() { bridge.Map.Key(mapping) }) {
		t.Error("an oversized map key was accepted")
	}
	if after := bridge.LiveHandles(); after != before {
		t.Errorf("the refused map key left %d handles behind", after-before)
	}
}

func TestAggregateArgumentsCheckTheirStorageBeforeAllocation(t *testing.T) {
	handles, held := ffi.FewerCaps(16, 16)
	t.Cleanup(func() { ffi.FewerCaps(handles, held) })
	bridge := ffi.New()
	function := bridge.NewFunction(func([1024]byte) {})
	before := bridge.LiveHandles()
	if !refuses(func() { bridge.Function.Args(function) }) {
		t.Error("a 1024-byte argument was allocated under a 16-byte limit")
	}
	if after := bridge.LiveHandles(); after != before {
		t.Errorf("the refused arguments left %d handles behind", after-before)
	}
}

func TestAggregateResultsAreRefusedBeforeTheHostCall(t *testing.T) {
	handles, held := ffi.FewerCaps(16, 16)
	t.Cleanup(func() { ffi.FewerCaps(handles, held) })
	bridge := ffi.New()
	called := false
	function := bridge.NewFunction(func() [1024]byte {
		called = true
		return [1024]byte{}
	})
	arguments := bridge.Function.Args(function)
	if !refuses(func() { bridge.Function.Call(context.Background(), function, arguments) }) {
		t.Error("a 1024-byte result was retained under a 16-byte limit")
	}
	if called {
		t.Error("the host function ran even though its result could not fit")
	}
}

// A one-byte substring can retain an arbitrarily larger host allocation. The
// handle given to the guest needs an exact-sized copy, not another substring.
func TestResultStringDoesNotRetainTheOriginalAllocation(t *testing.T) {
	bridge := ffi.New()
	function := bridge.NewFunction(func(text string) string { return text[:1] })
	arguments := bridge.Function.Args(function)
	text := bridge.NewString(strings.Repeat("x", 1024))
	original := reflect.ValueOf(bridge.GoString(text)).Pointer()
	bridge.Structure.Encode.String(arguments, text)
	results := bridge.Function.Call(context.Background(), function, arguments)
	result := bridge.Structure.Decode.String(results)
	if got := reflect.ValueOf(bridge.GoString(result)).Pointer(); got == original {
		t.Error("the one-byte result still points into the original 1024-byte string")
	}
}

func TestSharedStringPrefixesCannotUnderchargeResults(t *testing.T) {
	handles, held := ffi.FewerCaps(16, 16)
	t.Cleanup(func() { ffi.FewerCaps(handles, held) })
	bridge := ffi.New()
	function := bridge.NewFunction(func() (string, string) {
		text := strings.Repeat("x", 1024)
		return text[:1], text
	})
	if !refuses(func() {
		bridge.Function.Call(context.Background(), function, bridge.Function.Args(function))
	}) {
		t.Error("a short prefix hid the full result string from the memory limit")
	}
}

// A send that fails after its memory was reserved must give the reservation
// back. Otherwise a full channel permanently consumes quota without data.
func TestFailedChannelSendRollsBackItsCharge(t *testing.T) {
	handles, held := ffi.FewerCaps(64, 256)
	t.Cleanup(func() { ffi.FewerCaps(handles, held) })
	bridge := ffi.New()
	function := bridge.NewFunction(func(chan string) {})
	channel := bridge.Channel.Make(bridge.Type.Arg(bridge.Structure.Type(ffi.Structure(function)), 0), 1)
	text := bridge.NewString(strings.Repeat("x", 64))
	bridge.Structure.Encode.String(bridge.Channel.Data(channel), text)
	if !refuses(func() { bridge.Structure.Encode.String(bridge.Channel.Data(channel), text) }) {
		t.Fatal("the second send into a full channel succeeded")
	}
	received := bridge.Structure.Decode.String(bridge.Channel.Data(channel))
	bridge.String.Free(received)
	bridge.String.Free(text)
	var made ffi.String
	if refuses(func() { made = bridge.String.New(strings.NewReader(strings.Repeat("y", 192)), 192) }) {
		t.Error("the failed send left its bytes charged after the real value was received and freed")
	} else {
		bridge.String.Free(made)
	}
}

// This test runs the reduced-stack case in a subprocess: recursive measurement
// used to terminate the whole host instead of trapping the guest's allocation.
func TestDeepMeasurementDoesNotExhaustTheHostStack(t *testing.T) {
	const helper = "RUNTIME_LINK_FFI_DEEP_MEASUREMENT"
	if os.Getenv(helper) == "1" {
		debug.SetMaxStack(1 << 20)
		bridge := ffi.New()
		function := bridge.NewFunction(func([]any) {})
		sliceType := bridge.Type.Arg(bridge.Structure.Type(ffi.Structure(function)), 0)
		root := bridge.Slice.Make(sliceType, 1, 1)
		current := root
		for range 10000 {
			element := bridge.Slice.Elem(current, 0)
			child := bridge.Slice.Make(sliceType, 1, 1)
			bridge.Structure.Encode.Structure(bridge.Pointer.Data(element), bridge.Slice.Data(child))
			bridge.Pointer.Free(element)
			if current != root {
				bridge.Slice.Free(current)
			}
			current = child
		}
		failure := panicFrom(func() { bridge.String.New(strings.NewReader(""), 1<<30) })
		if failure == nil || !strings.Contains(fmt.Sprint(failure), "open handles") {
			panic(fmt.Sprintf("measurement did not refuse the allocation as expected: %v", failure))
		}
		return
	}
	command := exec.Command(os.Args[0], "-test.run=^TestDeepMeasurementDoesNotExhaustTheHostStack$")
	command.Env = append(os.Environ(), helper+"=1")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("deep measurement failed in the helper process: %v\n%s", err, output)
	}
}
