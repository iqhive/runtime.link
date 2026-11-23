package ffi

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"unsafe"
)

// Encode sends dst a copy of value as scalars and strings, depth first, widened
// so that the wire needs one function per family of kinds: the receiving side
// knows the real type. A slice sends its length first, -1 if it is nil. Values
// the host can't follow into guest memory are refused here, before anything
// about them crosses.
func (ffi *API) Encode(dst Structure, value reflect.Value) {
	if value.IsValid() && value.Type().Size() == 0 {
		return
	}
	switch value.Kind() {
	case reflect.Bool:
		ffi.Structure.Encode.Bool(dst, value.Bool())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		ffi.Structure.Encode.Int64(dst, value.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		ffi.Structure.Encode.Uint64(dst, value.Uint())
	case reflect.Float32, reflect.Float64:
		ffi.Structure.Encode.Float64(dst, value.Float())
	case reflect.Complex64, reflect.Complex128:
		ffi.Structure.Encode.Complex128(dst, value.Complex())
	case reflect.String:
		str := ffi.String.New(strings.NewReader(value.String()), uint32Length(value.Len()))
		defer ffi.String.Free(str)
		ffi.Structure.Encode.String(dst, str)
	case reflect.Array:
		for i := range value.Len() {
			ffi.Encode(dst, value.Index(i))
		}
	case reflect.Struct:
		for i := range value.NumField() {
			ffi.Encode(dst, value.Field(i))
		}
	case reflect.Slice:
		if value.IsNil() {
			ffi.Structure.Encode.Int64(dst, -1)
			return
		}
		ffi.Structure.Encode.Int64(dst, int64(value.Len()))
		for i := range value.Len() {
			ffi.Encode(dst, value.Index(i))
		}
	default:
		panic(fmt.Errorf("ffi: a %s can't cross to the host, only scalars, strings and the structs, arrays and slices of those can", value.Type()))
	}
}

func encode(structure reflect.Value, b reflect.Value) {
	switch structure.Kind() {
	case reflect.Chan:
		// Without waiting: the guest that owns the channel is the one
		// waiting out the call, so room that nothing has made yet would
		// never be made.
		if !structure.TrySend(b.Convert(structure.Type().Elem())) {
			panic("ffi.encode: a channel has no room for what is sent into it")
		}
	case reflect.Interface:
		structure.Set(b)
	case reflect.Func:
		panic("ffi.encode: func not implemented")
	case reflect.Map:
		panic("ffi.encode: map not implemented")
	case reflect.Pointer:
		if encoder, ok := structure.Interface().(*statefulEncoder); ok {
			encoder.put(b)
			return
		}
		structure.Elem().Set(b.Convert(structure.Type().Elem()))
	case reflect.Slice:
		panic("ffi.encode: slice not implemented")
	default:
		panic(fmt.Sprintf("ffi.encode: illegal encode %v", structure.Type()))
	}
}

// encodeReference assigns a whole referenced value. In particular, a slice is
// not its length and a struct is not the stream of its fields here.
func encodeReference(structure reflect.Value, value reflect.Value) {
	if structure.Type() == reflect.TypeFor[*statefulEncoder]() {
		encoder := structure.Interface().(*statefulEncoder)
		target := encoder.nextValue(true)
		target.Set(value.Convert(target.Type()))
		return
	}
	encode(structure, value)
}

// fitsHostInt reports whether a guest length can be represented by this host's
// int, which Go uses for slice and channel lengths and indices.
func fitsHostInt(length uint64) bool { return length <= uint64(^uint(0)>>1) }

// uint32Length converts a host length to the bridge's wire representation
// without silently truncating it.
func uint32Length(length int) uint32 {
	if length < 0 || uint64(length) > uint64(^uint32(0)) {
		panic("ffi: a string or slice length doesn't fit in 32 bits")
	}
	return uint32(length)
}

// aggregateStorage is the inline storage of a value large enough to need
// charging on its own. Scalars and reference headers are bounded by the open
// handle count, while arrays and structs may be arbitrarily large.
func aggregateStorage(rtype reflect.Type) uint64 {
	switch rtype.Kind() {
	case reflect.Array, reflect.Struct:
		return uint64(rtype.Size())
	default:
		return 0
	}
}

// statefulEncoder builds a function's arguments from what [API.Encode] sends.
type statefulEncoder struct {
	args  []reflect.Value // one per parameter, without a leading context.Context
	root  int             // the next argument to read
	slots []slot          // open aggregates, the innermost last
	held  uint64          // inline aggregate storage in args
	grown func(bytes uint64)
}

// slot is an aggregate being crossed. Structs and arrays advance one child at
// a time, so a large array never turns into a large slice of pending slots.
// A slice whose length has arrived stays until its elements have too.
type slot struct {
	value    reflect.Value
	index    int
	filling  bool
	elements int
}

// newEncoder returns an encoder for the arguments of a function of the given
// type. It reserves aggregate argument storage before allocating it, and calls
// grown with each later increase in slice capacity before allocating that too.
func newEncoder(fn reflect.Type, grown func(bytes uint64)) *statefulEncoder {
	encoder := &statefulEncoder{grown: grown}
	for i := range fn.NumIn() {
		if i == 0 && fn.In(0) == reflect.TypeFor[context.Context]() {
			continue
		}
		if storage := aggregateStorage(fn.In(i)); storage > 0 {
			madeFits(fn.In(i), 1)
			encoder.held += storage
		}
	}
	grown(encoder.held)
	for i := range fn.NumIn() {
		if i > 0 || fn.In(0) != reflect.TypeFor[context.Context]() {
			encoder.args = append(encoder.args, reflect.New(fn.In(i)).Elem())
		}
	}
	return encoder
}

func (e *statefulEncoder) put(value reflect.Value) {
	target := e.next()
	if target.Kind() != reflect.Slice {
		target.Set(value.Convert(target.Type()))
		return
	}
	length := value.Int()
	if length >= 0 && !fitsHostInt(uint64(length)) {
		panic("ffi: an argument slice length doesn't fit in the host's int")
	}
	switch {
	case length < 0:
	case target.Type().Elem().Size() == 0:
		target.Set(reflect.MakeSlice(target.Type(), int(length), int(length)))
	default:
		target.Set(reflect.MakeSlice(target.Type(), 0, 0))
		e.slots = append(e.slots, slot{value: target, filling: true, elements: int(length)})
	}
}

// appendZero grows slice without letting reflect.Append choose an uncharged
// capacity. The increase is paid for before the new backing array is made.
func (e *statefulEncoder) appendZero(slice reflect.Value) {
	if slice.Len() == slice.Cap() {
		oldCap := slice.Cap()
		maxInt := int(^uint(0) >> 1)
		newCap := maxInt
		if oldCap == 0 {
			newCap = 1
		} else if oldCap < maxInt/2 {
			newCap = oldCap * 2
			if oldCap >= 256 {
				newCap = oldCap + (oldCap+3*256)/4
			}
		}
		if newCap <= oldCap {
			panic("ffi: an argument slice is too large to grow")
		}
		e.grown(uint64(newCap-oldCap) * uint64(slice.Type().Elem().Size()))
		larger := reflect.MakeSlice(slice.Type(), oldCap, newCap)
		reflect.Copy(larger, slice)
		slice.Set(larger)
	}
	slice.Set(reflect.Append(slice, reflect.Zero(slice.Type().Elem())))
}

// aggregate reports whether value needs a cursor rather than crossing in one
// call. Zero-sized aggregates cross in no calls at all.
func aggregate(value reflect.Value) bool {
	if value.Type().Size() == 0 {
		return false
	}
	return value.Kind() == reflect.Struct || value.Kind() == reflect.Array
}

func (e *statefulEncoder) next() reflect.Value { return e.nextValue(false) }

// nextValue returns where the next value goes. A whole reference is assigned
// to an aggregate itself; scalar encoding descends to its leaves instead.
func (e *statefulEncoder) nextValue(whole bool) reflect.Value {
	for {
		if len(e.slots) == 0 {
			if e.root >= len(e.args) {
				panic("ffi: more arguments than the function takes")
			}
			value := e.args[e.root]
			e.root++
			if value.Type().Size() == 0 {
				continue
			}
			if !whole && aggregate(value) {
				e.slots = append(e.slots, slot{value: value})
				continue
			}
			return value
		}

		top := &e.slots[len(e.slots)-1]
		var value reflect.Value
		if top.filling {
			if top.elements == 0 {
				e.slots = e.slots[:len(e.slots)-1]
				continue
			}
			top.elements--
			e.appendZero(top.value)
			value = top.value.Index(top.value.Len() - 1)
		} else {
			var length int
			if top.value.Kind() == reflect.Struct {
				length = top.value.NumField()
			} else {
				length = top.value.Len()
			}
			if top.index >= length {
				e.slots = e.slots[:len(e.slots)-1]
				continue
			}
			if top.value.Kind() == reflect.Struct {
				value = reachable(top.value.Field(top.index))
			} else {
				value = top.value.Index(top.index)
			}
			top.index++
		}
		if value.Type().Size() == 0 {
			continue
		}
		if !whole && aggregate(value) {
			e.slots = append(e.slots, slot{value: value})
			continue
		}
		return value
	}
}

func (e *statefulEncoder) call(ctx context.Context, fn reflect.Value) []reflect.Value {
	args := e.args
	if fn.Type().NumIn() > len(args) {
		args = append([]reflect.Value{reflect.ValueOf(ctx)}, args...)
	}
	if fn.Type().IsVariadic() {
		return fn.CallSlice(args)
	}
	return fn.Call(args)
}

// reachable returns a usable view of an addressable field, which may be
// unexported: a struct crosses whole, the way an assignment copies it.
func reachable(field reflect.Value) reflect.Value {
	return reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem()
}
