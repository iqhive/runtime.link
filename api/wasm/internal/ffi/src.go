package ffi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/iqhive/runtime.link/api"
)

// references is the handle table of one [API]. A guest names host values by
// their handle, so each host gets its own table: a shared one would let a guest
// reach the values of every other guest in the process.
type references = handle[reflect.Value, uint64]

// NewFunction returns a handle to val, valid on this API.
func (ffi *API) NewFunction(val any) Function {
	return Function(ffi.refs.New(reflect.ValueOf(val)))
}

// NewString returns a handle to val, valid on this API. The guest that is
// given the handle holds val for as long as it keeps it, so val is counted
// with what its handles hold.
func (ffi *API) NewString(val string) String {
	uint32Length(len(val))
	ffi.refs.holdFits(uint64(len(val)))
	val = strings.Clone(val)
	return String(ffi.refs.NewHeld(reflect.ValueOf(val), uint64(len(val))))
}

// HasFunction reports whether f is the handle of a function that is open on
// this API. A handle is never given twice, so one that was freed stays gone.
func (ffi *API) HasFunction(f Function) bool {
	value, ok := ffi.refs.m.Load(uint64(f))
	if !ok {
		return false
	}
	function, ok := value.(reflect.Value)
	return ok && function.Kind() == reflect.Func
}

// GoString returns the string behind a handle, valid on this API.
func (ffi *API) GoString(s String) string {
	return held(ffi.refs, uint64(s), reflect.String).String()
}

// held returns the value behind a handle that a guest says is of the given
// kind. A handle is a number to a guest, which can pass the handle of anything
// it holds wherever a handle is taken, and reflect answers some questions
// about a value of any kind: a function has a String too.
func held(refs *references, id uint64, kind reflect.Kind) reflect.Value {
	value := refs.Get(id)
	if value.Kind() != kind {
		panic(fmt.Errorf("ffi: handle %d is of a %s, not of a %s", id, value.Kind(), kind))
	}
	return value
}

// Invoke calls the function behind pc for fn, a function of the same type, and
// releases everything the call used. A trailing error reads as whether there was
// one, then its message, as [prepareResults] sends it. Results that can't cross
// are refused here, by name and before anything is sent, as the host won't
// make the call.
func (ffi *API) Invoke(ctx context.Context, fn api.Function, pc Function, args []reflect.Value) []reflect.Value {
	if err := resultsCross(fn.Type); err != nil {
		panic(err)
	}
	if fn.Type.NumIn() == 0 && fn.Type.NumOut() == 0 {
		ffi.Function.Call(ctx, pc, 0)
		return nil
	}
	pargs := ffi.Function.Args(pc)
	defer ffi.Structure.Free(pargs)
	for _, arg := range args[fn.Type.NumIn()-fn.NumIn():] {
		ffi.Encode(pargs, arg)
	}
	pouts := ffi.Function.Call(ctx, pc, pargs)
	defer ffi.Structure.Free(pouts)
	var results []reflect.Value
	for i := range fn.NumOut() {
		result := reflect.New(fn.Type.Out(i))
		ffi.Decode(result.Interface(), pouts)
		results = append(results, result.Elem())
	}
	if fn.NumOut() == fn.Type.NumOut() {
		return results
	}
	var failed bool
	var message string
	ffi.Decode(&failed, pouts)
	ffi.Decode(&message, pouts)
	if failed {
		return fn.Return(results, errors.New(message))
	}
	return fn.Return(results, nil)
}

func new_ref(refs *references, val reflect.Value) uint64 {
	rvalue := val
	switch rvalue.Kind() {
	case reflect.String:
		// A string is handed over as an exact-sized copy, so a short result
		// cannot retain a larger host allocation after the original is gone.
		uint32Length(rvalue.Len())
		refs.holdFits(uint64(rvalue.Len()))
		text := strings.Clone(rvalue.String())
		return refs.NewHeld(reflect.ValueOf(text), uint64(rvalue.Len()))
	default:
		return refs.New(rvalue)
	}
}

type handle[T any, ID ~uint64] struct {
	m sync.Map
	n atomic.Uint64
	// mu holds open, the count of handles, and what they hold of the host.
	// That is counted by the memory, not by the handle that was given for it:
	// a guest can put a string into something else it holds and free the
	// handle of the string, and the host still holds every byte of it.
	//
	// held is the bytes of each open handle, kept in charges. since is what
	// may be reachable some other way: the bytes of handles that have ended
	// since the handles were last measured, and those of values that are
	// pinned without a charge. kept is what [handle.measure] last found the
	// open handles to reach beyond held, and sunk is what channels hold,
	// which can't be measured. Their sum is never less than what the handles
	// reach, and is measured again before a guest is refused for it.
	mu      sync.Mutex
	open    int64
	held    int64
	since   int64
	kept    int64
	sunk    int64
	charges sync.Map // a handle to the bytes of the host that it holds
}

func (h *handle[T, ID]) New(v T) ID {
	h.mu.Lock()
	if h.open++; h.open > maxOpenHandles {
		h.open--
		h.mu.Unlock()
		panic(fmt.Errorf("ffi: more than %d handles are open at once", maxOpenHandles))
	}
	h.mu.Unlock()
	p := h.n.Add(1)
	h.m.Store(p, v)
	return ID(p)
}

func (h *handle[T, ID]) Get(id ID) T {
	v, ok := h.m.Load(uint64(id))
	if !ok {
		panic(fmt.Errorf("ffi.handle.Get: invalid id %d", id))
	}
	return v.(T)
}

func (h *handle[T, ID]) End(id ID) {
	if _, ok := h.m.LoadAndDelete(uint64(id)); !ok {
		return
	}
	h.mu.Lock()
	h.open--
	if charge, ok := h.charges.LoadAndDelete(uint64(id)); ok {
		// Not handed back yet: the handle is gone, and what it was given
		// for is still there if the guest put it anywhere else.
		h.held -= charge.(int64)
		h.since += charge.(int64)
	}
	h.mu.Unlock()
}

// holdFits refuses what the open handles hold to pass [maxHeldBytes], before
// a call makes the host allocate it: what is never handed to a guest doesn't
// count, but what a guest is given has to fit with everything it holds.
func (h *handle[T, ID]) holdFits(bytes uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.fits(bytes)
}

// NewHeld inserts a handle and its charge together, or inserts nothing. A
// caller allocates after holdFits and calls this before returning the ID, so a
// refused second check can leave the value for the garbage collector.
func (h *handle[T, ID]) NewHeld(v T, bytes uint64) ID {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.open >= maxOpenHandles {
		panic(fmt.Errorf("ffi: more than %d handles are open at once", maxOpenHandles))
	}
	h.fits(bytes)
	h.open++
	p := h.n.Add(1)
	h.m.Store(p, v)
	h.charges.Store(p, int64(bytes))
	h.held += int64(bytes)
	return ID(p)
}

// pin records bytes of the host that a guest has come to hold without a
// handle of their own to charge: what a decoder reads from, and what the
// arguments of a call grow by.
func (h *handle[T, ID]) pin(bytes uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.fits(bytes)
	h.since += int64(bytes)
}

// remeasure discards provisional charges after an operation that did not
// commit, recomputing what the handles actually retained.
func (h *handle[T, ID]) remeasure() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.measure()
}

// sink records bytes that a guest sent into a channel, and takes off those
// that it received again when bytes is negative. No channel can be asked what
// it holds, so they stay counted for as long as the bridge lasts.
func (h *handle[T, ID]) sink(bytes int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if bytes > 0 {
		h.fits(uint64(bytes))
	}
	h.sunk = max(h.sunk+bytes, 0)
}

// withinHeld reports the comparison without converting bytes to int64 or
// adding it to the total, either of which could overflow before the check.
func withinHeld(used int64, bytes uint64) bool {
	return used >= 0 && maxHeldBytes >= 0 && used <= maxHeldBytes && bytes <= uint64(maxHeldBytes-used)
}

// fits panics if bytes more would take what the open handles hold of the host
// past [maxHeldBytes]. The count that is kept as handles come and go is an
// upper bound, so they are measured before a guest is refused for it. It is
// called with h.mu held.
func (h *handle[T, ID]) fits(bytes uint64) {
	if withinHeld(h.held+h.since+h.kept+h.sunk, bytes) {
		return
	}
	h.measure()
	if !withinHeld(h.held+h.kept+h.sunk, bytes) {
		panic(fmt.Errorf("ffi: the open handles of a guest hold more than %d bytes of the host's", maxHeldBytes))
	}
}

// measure finds what the open handles reach of the host beyond what they are
// charged for, by following every one of them, and forgets what was counted
// only because it might have been reachable. It is called with h.mu held.
func (h *handle[T, ID]) measure() {
	var found reached
	// The memory that a charge covers first, so that it isn't counted again
	// where something else refers to it.
	h.m.Range(func(id, value any) bool {
		if charge, charged := h.charges.Load(id); charged {
			found.charged(value, uint64(charge.(int64)))
		}
		return true
	})
	h.m.Range(func(id, value any) bool {
		found.handle(value)
		return true
	})
	h.kept, h.since = found.bytes, 0
}

// bytesPerByte is how much of the host a byte of a string takes as a value of
// the given type: itself as a string, and an element as the slice of bytes or
// runes that the string is converted to.
func bytesPerByte(rtype reflect.Type) int64 {
	if rtype.Kind() == reflect.Slice {
		return int64(rtype.Elem().Size())
	}
	return 1
}

// maxCallNesting is how many calls of Function.Call can be in progress on one
// bridge. A guest makes one call at a time, and only a call of func_call
// itself nests another inside it, which a guest can make go on for ever: the
// function to call and its arguments are both handles that it chooses.
const maxCallNesting = 16

// maxMadeBytes is the most host memory that one call of Slice.Make,
// Channel.Make or Pointer.New may ask for. The guest names the type and the
// length, so without a bound one call could have the host allocate more than
// it has, which Go can't recover from.
const maxMadeBytes = 16 << 20

// maxOpenHandles is the most handles that may be open on one bridge at once,
// and maxHeldBytes the most host memory they may hold. A guest that only
// makes and never frees would otherwise have the host allocate for as long
// as the bridge lasts. They are variables, not constants, so that a test can
// lower them.
var (
	maxOpenHandles = int64(1 << 20)
	maxHeldBytes   = int64(1 << 30)
)

// madeFits panics unless count values of rtype fit in [maxMadeBytes].
func madeFits(rtype reflect.Type, count uint64) {
	if size := uint64(rtype.Size()); size > 0 && count > maxMadeBytes/size {
		panic(fmt.Errorf("ffi: %d of a %s take more than the %d bytes a guest may have the host allocate at once", count, rtype, maxMadeBytes))
	}
}

// New returns an new FFI API implementation in Go.
func New() API {
	refs := new(references)
	// calls counts the calls of Function.Call that have yet to return.
	calls := new(atomic.Int64)
	var (
		ref_structures = (*handle[reflect.Value, Structure])(refs)
		ref_strings    = (*handle[reflect.Value, String])(refs)
		ref_slices     = (*handle[reflect.Value, Slice])(refs)
		ref_types      = (*handle[reflect.Type, Type])(refs)
		ref_functions  = (*handle[reflect.Value, Function])(refs)
		ref_pointers   = (*handle[reflect.Value, Pointer])(refs)
		ref_channels   = (*handle[reflect.Value, Channel])(refs)
		ref_maps       = (*handle[reflect.Value, Map])(refs)
		ref_fields     = (*handle[reflect.StructField, Field])(refs)
	)
	var (
		slice    = func(s Slice) reflect.Value { return held(refs, uint64(s), reflect.Slice) }
		channel  = func(c Channel) reflect.Value { return held(refs, uint64(c), reflect.Chan) }
		function = func(f Function) reflect.Value { return held(refs, uint64(f), reflect.Func) }
		mapping  = func(m Map) reflect.Value { return held(refs, uint64(m), reflect.Map) }
	)
	return API{
		refs: refs,
		String: Strings{
			New: func(r io.Reader, n uint32) String {
				// The guest names how many bytes it is given, so what it
				// holds has to fit before the host reads them.
				refs.holdFits(uint64(n))
				var b strings.Builder
				if _, err := io.CopyN(&b, r, int64(n)); err != nil {
					panic(err)
				}
				return String(ref_strings.NewHeld(reflect.ValueOf(b.String()), uint64(n)))
			},
			Len: func(s String) uint32 {
				return uint32Length(held(refs, uint64(s), reflect.String).Len())
			},
			Data: func(s String) Structure {
				return Structure(new_ref(refs, reflect.ValueOf(&statefulDecoder{
					value: held(refs, uint64(s), reflect.String),
				})))
			},
			Free: func(s String) { ref_strings.End(s) },
		},
		Slice: Slices{
			Make: func(t Type, l, c uint32) Slice {
				if !fitsHostInt(uint64(l)) || !fitsHostInt(uint64(c)) {
					panic("ffi: a slice length or capacity doesn't fit in the host's int")
				}
				rtype := ref_types.Get(t)
				var bytes uint64
				if rtype.Kind() == reflect.Slice {
					bytes = uint64(max(l, c)) * uint64(rtype.Elem().Size())
					madeFits(rtype.Elem(), uint64(max(l, c)))
					refs.holdFits(bytes)
				}
				value := reflect.MakeSlice(rtype, int(l), int(c))
				return Slice(ref_slices.NewHeld(value, bytes))
			},
			Nil: func(s Slice) bool { return slice(s).IsNil() },
			Cap: func(s Slice) uint32 { return uint32Length(slice(s).Cap()) },
			Len: func(s Slice) uint32 { return uint32Length(slice(s).Len()) },
			From: func(s Slice, idx uint32, end uint32) Slice {
				if !fitsHostInt(uint64(idx)) || !fitsHostInt(uint64(end)) {
					panic("ffi: a slice index doesn't fit in the host's int")
				}
				view := slice(s).Slice(int(idx), int(end))
				// A slice can reach everything from its index to the end
				// of what it was taken of, which the slice it was taken
				// of was holding for it.
				bytes := uint64(view.Cap()) * uint64(view.Type().Elem().Size())
				return Slice(ref_slices.NewHeld(view, bytes))
			},
			Data: func(s Slice) Structure { return Structure(s) },
			Copy: func(dst Slice, src Slice) { reflect.Copy(slice(dst), slice(src)) },
			Elem: func(s Slice, idx uint32) Pointer {
				if !fitsHostInt(uint64(idx)) {
					panic("ffi: a slice index doesn't fit in the host's int")
				}
				value := slice(s)
				// A pointer to an element holds the whole array of its
				// slice, for as long as it is open, so it is held for all
				// of it, even once the slice is freed.
				bytes := uint64(value.Cap()) * uint64(value.Type().Elem().Size())
				return Pointer(ref_pointers.NewHeld(value.Index(int(idx)), bytes))
			},
			Free: func(s Slice) { ref_slices.End(s) },
		},
		Pointer: Pointers{
			New: func(rtype Type) Pointer {
				rt := ref_types.Get(rtype)
				madeFits(rt, 1)
				refs.holdFits(uint64(rt.Size()))
				return Pointer(ref_pointers.NewHeld(reflect.New(rt).Elem(), uint64(rt.Size())))
			},
			Data: func(p Pointer) Structure { return Structure(p) },
			Nil:  func(p Pointer) bool { return ref_pointers.Get(p).IsNil() },
			Free: func(p Pointer) { ref_pointers.End(p) },
		},
		Channel: Channels{
			Make: func(t Type, n uint32) Channel {
				if !fitsHostInt(uint64(n)) {
					panic("ffi: a channel capacity doesn't fit in the host's int")
				}
				rtype := ref_types.Get(t)
				var bytes uint64
				if rtype.Kind() == reflect.Chan {
					bytes = uint64(n) * uint64(rtype.Elem().Size())
					madeFits(rtype.Elem(), uint64(n))
					refs.holdFits(bytes)
				}
				return Channel(ref_channels.NewHeld(reflect.MakeChan(rtype, int(n)), bytes))
			},
			Nil:   func(c Channel) bool { return channel(c).IsNil() },
			Len:   func(c Channel) int { return channel(c).Len() },
			Cap:   func(c Channel) int { return channel(c).Cap() },
			Data:  func(c Channel) Structure { return Structure(c) },
			Close: func(c Channel) { channel(c).Close() },
			Free:  func(c Channel) { ref_channels.End(c) },
		},
		Function: Functions{
			Nil:  func(f Function) bool { return function(f).IsNil() },
			Free: func(f Function) { ref_functions.End(f) },
			Args: func(f Function) Structure {
				fn := function(f)
				return Structure(new_ref(refs, reflect.ValueOf(newEncoder(fn.Type(), refs.pin))))
			},
			Call: func(ctx context.Context, f Function, args Structure) Structure {
				fn := function(f)
				defer calls.Add(-1)
				if calls.Add(1) > maxCallNesting {
					panic(fmt.Errorf("ffi: more than %d calls of func_call inside one another", maxCallNesting))
				}
				// What a guest could reach of a result that can't cross is the
				// host's own map, slice or variable, so nothing is called for it.
				if err := resultsCross(fn.Type()); err != nil {
					panic(err)
				}
				// An aggregate result is retained whole. Refuse one that
				// cannot fit before asking the host function to make it.
				refs.holdFits(resultsStorage(fn.Type()))
				if fn.Type().NumIn() == 0 && fn.Type().NumOut() == 0 {
					fn.Call(nil)
					return 0
				}
				encoder := refs.Get(uint64(args)).Interface().(*statefulEncoder)
				results, held, total := prepareResults(fn.Type(), encoder.call(ctx, fn), refs.holdFits)
				// The guest holds the results for as long as it keeps the
				// handle it reads them from, and they are the host's memory.
				refs.pin(total)
				return Structure(new_ref(refs, reflect.ValueOf(&statefulDecoder{
					results: results,
					held:    held,
				})))
			},
		},
		Map: Maps{
			Make: func(t Type) Map { return Map(ref_maps.New(reflect.MakeMap(ref_types.Get(t)))) },
			Nil:  func(m Map) bool { return mapping(m).IsNil() },
			Len: func(m Map) int {
				return mapping(m).Len()
			},
			Free:  func(m Map) { ref_maps.End(m) },
			Clear: func(m Map) { mapping(m).Clear() },
			Key: func(m Map) Structure {
				mtype := mapping(m).Type()
				madeFits(mtype.Key(), 1)
				refs.holdFits(uint64(mtype.Key().Size()))
				key := reflect.New(mtype.Key()).Elem()
				return Structure(refs.NewHeld(key, uint64(mtype.Key().Size())))
			},
			Delete: func(m Map, key Structure) { mapping(m).SetMapIndex(refs.Get(uint64(key)), reflect.Value{}) },
			Data:   func(m Map) Structure { return Structure(m) },
		},
		Structure: Structures{
			Zero: func(s Structure) bool { return ref_structures.Get(s).IsZero() },
			Type: func(s Structure) Type { return Type(ref_types.New(ref_structures.Get(s).Type())) },
			Free: func(s Structure) {
				// Only these own their handle: the structure of a slice, pointer
				// or map shares the handle of the value it belongs to.
				switch ref_structures.Get(s).Type() {
				case reflect.TypeFor[*statefulDecoder](), reflect.TypeFor[*statefulEncoder]():
					ref_structures.End(s)
				}
			},
			Encode: Encoding{
				Bool: func(s Structure, b bool) {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Bool {
						structure.SetBool(b)
						return
					}
					encode(structure, reflect.ValueOf(b))
				},
				Int: func(s Structure, i int) {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Int {
						structure.SetInt(int64(i))
						return
					}
					encode(structure, reflect.ValueOf(i))
				},
				Int8: func(s Structure, i int8) {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Int8 {
						structure.SetInt(int64(i))
						return
					}
					encode(structure, reflect.ValueOf(i))
				},
				Int16: func(s Structure, i int16) {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Int16 {
						structure.SetInt(int64(i))
						return
					}
					encode(structure, reflect.ValueOf(i))
				},
				Int32: func(s Structure, i int32) {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Int32 {
						structure.SetInt(int64(i))
						return
					}
					encode(structure, reflect.ValueOf(i))
				},
				Int64: func(s Structure, i int64) {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Int64 {
						structure.SetInt(i)
						return
					}
					encode(structure, reflect.ValueOf(i))
				},
				Uint: func(s Structure, i uint) {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Uint {
						structure.SetUint(uint64(i))
						return
					}
					encode(structure, reflect.ValueOf(i))
				},
				Uint8: func(s Structure, i uint8) {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Uint8 {
						structure.SetUint(uint64(i))
						return
					}
					encode(structure, reflect.ValueOf(i))
				},
				Uint16: func(s Structure, i uint16) {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Uint16 {
						structure.SetUint(uint64(i))
						return
					}
					encode(structure, reflect.ValueOf(i))
				},
				Uint32: func(s Structure, i uint32) {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Uint32 {
						structure.SetUint(uint64(i))
						return
					}
					encode(structure, reflect.ValueOf(i))
				},
				Uint64: func(s Structure, i uint64) {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Uint64 {
						structure.SetUint(i)
						return
					}
					encode(structure, reflect.ValueOf(i))
				},
				Uintptr: func(s Structure, i uintptr) {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Uintptr {
						structure.SetUint(uint64(i))
						return
					}
					encode(structure, reflect.ValueOf(i))
				},
				Float32: func(s Structure, f float32) {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Float32 {
						structure.SetFloat(float64(f))
						return
					}
					encode(structure, reflect.ValueOf(f))
				},
				Float64: func(s Structure, f float64) {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Float64 {
						structure.SetFloat(f)
						return
					}
					encode(structure, reflect.ValueOf(f))
				},
				Complex64: func(s Structure, c complex64) {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Complex64 {
						structure.SetComplex(complex128(c))
						return
					}
					encode(structure, reflect.ValueOf(c))
				},
				Complex128: func(s Structure, c complex128) {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Complex128 {
						structure.SetComplex(c)
						return
					}
					encode(structure, reflect.ValueOf(c))
				},
				Chan: func(s Structure, c Channel) {
					structure := ref_structures.Get(s)
					value := channel(c)
					if kind := structure.Type().Kind(); kind == reflect.Chan {
						structure.Set(value)
						return
					}
					encodeReference(structure, value)
				},
				Func: func(s Structure, f Function) {
					structure := ref_structures.Get(s)
					value := function(f)
					if kind := structure.Type().Kind(); kind == reflect.Func {
						structure.Set(value)
						return
					}
					encodeReference(structure, value)
				},
				Structure: func(s Structure, t Structure) {
					structure := ref_structures.Get(s)
					value := ref_structures.Get(t)
					if kind := structure.Type().Kind(); kind == reflect.Struct || kind == reflect.Interface {
						structure.Set(value)
						return
					}
					encodeReference(structure, value)
				},
				Map: func(s Structure, m Map) {
					structure := ref_structures.Get(s)
					value := mapping(m)
					if kind := structure.Type().Kind(); kind == reflect.Map {
						structure.Set(value)
						return
					}
					encodeReference(structure, value)
				},
				Pointer: func(s Structure, p Pointer) {
					structure := ref_structures.Get(s)
					value := ref_pointers.Get(p)
					if kind := structure.Type().Kind(); kind == reflect.Ptr && structure.Type() != reflect.TypeFor[*statefulEncoder]() {
						structure.Set(value)
						return
					}
					encodeReference(structure, value)
				},
				Slice: func(s Structure, sl Slice) {
					structure := ref_structures.Get(s)
					value := slice(sl)
					if kind := structure.Type().Kind(); kind == reflect.Slice {
						structure.Set(value)
						return
					}
					encodeReference(structure, value)
				},
				String: func(s Structure, str String) {
					structure := ref_structures.Get(s)
					text := held(refs, uint64(str), reflect.String)
					// The string is the same memory wherever it is put, and
					// is found there when the handles are measured, except
					// in a channel, and as a copy of another type.
					switch structure.Type().Kind() {
					case reflect.String:
						structure.SetString(text.String())
						return
					case reflect.Chan:
						bytes := int64(text.Len()) * bytesPerByte(structure.Type().Elem())
						refs.sink(bytes)
						sent := false
						defer func() {
							if !sent {
								refs.sink(-bytes)
							}
						}()
						encode(structure, text)
						sent = true
						return
					case reflect.Pointer:
						if elem := structure.Type().Elem(); elem.Kind() == reflect.Slice {
							refs.pin(uint64(text.Len()) * uint64(bytesPerByte(elem)))
							written := false
							defer func() {
								if !written {
									refs.remeasure()
								}
							}()
							encode(structure, text)
							written = true
							return
						}
					}
					encode(structure, text)
				},
				Type: func(s Structure, t Type) {
					structure := ref_structures.Get(s)
					value := reflect.ValueOf(ref_types.Get(t))
					if kind := structure.Type().Kind(); kind == reflect.Interface {
						structure.Set(value)
						return
					}
					encodeReference(structure, value)
				},
				Field: func(s Structure, f Field) {
					structure := ref_structures.Get(s)
					value := reflect.ValueOf(ref_fields.Get(f))
					if structure.Type() == value.Type() {
						structure.Set(value)
						return
					}
					encodeReference(structure, value)
				},
			},
			Decode: Decoding{
				Bool: func(s Structure) bool {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Bool {
						return structure.Bool()
					}
					return decode[bool](structure)
				},
				Int: func(s Structure) int {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Int {
						return int(structure.Int())
					}
					return decode[int](structure)
				},
				Int8: func(s Structure) int8 {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Int8 {
						return int8(structure.Int())
					}
					return decode[int8](structure)
				},
				Int16: func(s Structure) int16 {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Int16 {
						return int16(structure.Int())
					}
					return decode[int16](structure)
				},
				Int32: func(s Structure) int32 {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Int32 {
						return int32(structure.Int())
					}
					return decode[int32](structure)
				},
				Int64: func(s Structure) int64 {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Int64 {
						return structure.Int()
					}
					return decode[int64](structure)
				},
				Uint: func(s Structure) uint {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Uint {
						return uint(structure.Uint())
					}
					return decode[uint](structure)
				},
				Uint8: func(s Structure) uint8 {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Uint8 {
						return uint8(structure.Uint())
					}
					return decode[uint8](structure)
				},
				Uint16: func(s Structure) uint16 {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Uint16 {
						return uint16(structure.Uint())
					}
					return decode[uint16](structure)
				},
				Uint32: func(s Structure) uint32 {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Uint32 {
						return uint32(structure.Uint())
					}
					return decode[uint32](structure)
				},
				Uint64: func(s Structure) uint64 {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Uint64 {
						return structure.Uint()
					}
					return decode[uint64](structure)
				},
				Uintptr: func(s Structure) uintptr {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Uintptr {
						return uintptr(structure.Uint())
					}
					return decode[uintptr](structure)
				},
				Float32: func(s Structure) float32 {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Float32 {
						return float32(structure.Float())
					}
					return decode[float32](structure)
				},
				Float64: func(s Structure) float64 {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Float64 {
						return structure.Float()
					}
					return decode[float64](structure)
				},
				Complex64: func(s Structure) complex64 {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Complex64 {
						return complex64(structure.Complex())
					}
					return decode[complex64](structure)
				},
				Complex128: func(s Structure) complex128 {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Complex128 {
						return structure.Complex()
					}
					return decode[complex128](structure)
				},
				Chan: func(s Structure) Channel {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Chan {
						return Channel(new_ref(refs, structure))
					}
					return Channel(decodeRef(refs, structure, 0))
				},
				Func: func(s Structure) Function {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Func {
						return Function(new_ref(refs, structure))
					}
					return Function(decodeRef(refs, structure, 0))
				},
				Map: func(s Structure) Map {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Map {
						return Map(new_ref(refs, structure))
					}
					return Map(decodeRef(refs, structure, 0))
				},
				Pointer: func(s Structure) Pointer {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Ptr && structure.Type() != reflect.TypeFor[*statefulDecoder]() {
						return Pointer(new_ref(refs, structure))
					}
					return Pointer(decodeRef(refs, structure, 0))
				},
				Slice: func(s Structure) Slice {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Slice {
						return Slice(new_ref(refs, structure))
					}
					return Slice(decodeRef(refs, structure, 0))
				},
				String: func(s Structure) String {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.String {
						return String(ref_strings.New(reflect.ValueOf(structure.String())))
					}
					return String(decodeRef(refs, structure, 0))
				},
				Struct: func(s Structure) Structure {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Struct || kind == reflect.Interface {
						return s
					}
					return Structure(decodeRef(refs, structure, 0))
				},
				Type: func(s Structure) Type {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Interface {
						return Type(ref_types.New(structure.Interface().(reflect.Type)))
					}
					return Type(decodeRef(refs, structure, 0))
				},
				Field: func(s Structure) Field {
					structure := ref_structures.Get(s)
					if kind := structure.Type().Kind(); kind == reflect.Struct {
						return Field(ref_fields.New(structure.Interface().(reflect.StructField)))
					}
					return Field(decodeRef(refs, structure, 0))
				},
			},
		},
		Type: Types{
			Arg: func(t Type, idx uint32) Type {
				return Type(ref_types.New(ref_types.Get(t).In(int(idx))))
			},
			Args: func(t Type) uint32 {
				return uint32(ref_types.Get(t).NumIn())
			},
			Outs: func(t Type) uint32 {
				return uint32(ref_types.Get(t).NumOut())
			},
			Out: func(t Type, idx uint32) Type {
				return Type(ref_types.New(ref_types.Get(t).Out(int(idx))))
			},
			Elem: func(t Type) Type {
				return Type(ref_types.New(ref_types.Get(t).Elem()))
			},
			Key: func(t Type) Type {
				return Type(ref_types.New(ref_types.Get(t).Key()))
			},
			Dir: func(t Type) reflect.ChanDir {
				return ref_types.Get(t).ChanDir()
			},
			Kind:       func(t Type) reflect.Kind { return ref_types.Get(t).Kind() },
			FieldAlign: func(t Type) uint32 { return uint32(ref_types.Get(t).FieldAlign()) },
			Align:      func(t Type) uint32 { return uint32(ref_types.Get(t).Align()) },
			Field: func(t Type, idx uint32) Field {
				return Field(ref_fields.New(ref_types.Get(t).Field(int(idx))))
			},
			Size: func(t Type) uintptr { return ref_types.Get(t).Size() },
			Len: func(t Type) uint32 {
				switch ref_types.Get(t).Kind() {
				case reflect.Array, reflect.Slice, reflect.Map, reflect.Chan:
					return uint32Length(ref_types.Get(t).Len())
				}
				return uint32Length(ref_types.Get(t).NumField())
			},
			String: func(t Type) String { return String(ref_strings.New(reflect.ValueOf(ref_types.Get(t).String()))) },
			Name: func(t Type) String {
				return String(ref_strings.New(reflect.ValueOf(ref_types.Get(t).Name())))
			},
			Package: func(t Type) String {
				return String(ref_strings.New(reflect.ValueOf(ref_types.Get(t).PkgPath())))
			},
			Free: func(t Type) { ref_types.End(t) },
		},
		Field: Fields{
			Tag: func(f Field) String {
				return String(ref_strings.New(reflect.ValueOf(ref_fields.Get(f).Tag)))
			},
			Name: func(f Field) String {
				return String(ref_strings.New(reflect.ValueOf(ref_fields.Get(f).Name)))
			},
			Free: func(f Field) { ref_fields.End(f) },
			Embedded: func(f Field) bool {
				return ref_fields.Get(f).Anonymous
			},
			Type: func(f Field) Type {
				return Type(ref_types.New(ref_fields.Get(f).Type))
			},
			Offset: func(f Field) uintptr {
				return ref_fields.Get(f).Offset
			},
			Package: func(f Field) String {
				return String(ref_strings.New(reflect.ValueOf(ref_fields.Get(f).PkgPath)))
			},
		},
	}
}
