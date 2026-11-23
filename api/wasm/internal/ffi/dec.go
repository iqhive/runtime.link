package ffi

import (
	"fmt"
	"reflect"
	"strings"
)

type statefulDecoder struct {
	value   reflect.Value // a string being read one byte at a time
	results []reflect.Value
	state   int // byte index into value, or the next result
	slots   []slot
	pending reflect.Value // the imaginary part of a complex result
	held    uint64        // inline aggregate storage in results
}

// Decode fills dst from val, reading the leaves the other side sends:
// scalars widened as in [API.Encode], and strings.
func (ffi *API) Decode(dst any, val Structure) {
	value := reflect.ValueOf(dst)
	if value.Kind() != reflect.Ptr {
		panic("ffi.Decode: dst must be a pointer")
	}
	ffi.decode(value.Elem(), val)
}

func (ffi *API) decode(value reflect.Value, val Structure) {
	if value.IsValid() && value.Type().Size() == 0 {
		return
	}
	switch value.Kind() {
	case reflect.Bool:
		value.SetBool(ffi.Structure.Decode.Bool(val))
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		value.SetInt(ffi.Structure.Decode.Int64(val))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		value.SetUint(ffi.Structure.Decode.Uint64(val))
	case reflect.Float32, reflect.Float64:
		value.SetFloat(ffi.Structure.Decode.Float64(val))
	case reflect.Complex64, reflect.Complex128:
		re := ffi.Structure.Decode.Float64(val)
		im := ffi.Structure.Decode.Float64(val)
		value.SetComplex(complex(re, im))
	case reflect.Array:
		for i := range value.Len() {
			ffi.decode(value.Index(i), val)
		}
	case reflect.Struct:
		for i := range value.NumField() {
			ffi.decode(reachable(value.Field(i)), val)
		}
	case reflect.String:
		str := ffi.Structure.Decode.String(val)
		defer ffi.String.Free(str)
		data := ffi.String.Data(str)
		defer ffi.Structure.Free(data)
		var b strings.Builder
		for range ffi.String.Len(str) {
			b.WriteByte(ffi.Structure.Decode.Uint8(data))
		}
		value.SetString(b.String())
	default:
		panic(cannotCross(value.Type()))
	}
}

func cannotCross(rtype reflect.Type) error {
	return fmt.Errorf("ffi: a %s can't cross from the host, only scalars, strings and the structs and arrays of those can", rtype)
}

// resultsCross returns an error that names the first of fn's results that
// [API.Decode] can't read, or nil if it reads them all. A trailing error
// always crosses, see [prepareResults].
func resultsCross(fn reflect.Type) error {
	for i := range fn.NumOut() {
		result := fn.Out(i)
		if i == fn.NumOut()-1 && result.Implements(reflect.TypeFor[error]()) {
			return nil
		}
		if err := crosses(result); err != nil {
			return err
		}
	}
	return nil
}

// crosses returns an error naming rtype, or the first type inside it, that
// [API.Decode] can't read. It follows the same kinds as decode does.
func crosses(rtype reflect.Type) error {
	switch rtype.Kind() {
	case reflect.Bool, reflect.String,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128:
		return nil
	case reflect.Array:
		if rtype.Len() == 0 {
			return nil
		}
		return crosses(rtype.Elem())
	case reflect.Struct:
		for i := range rtype.NumField() {
			if err := crosses(rtype.Field(i).Type); err != nil {
				return err
			}
		}
		return nil
	default:
		return cannotCross(rtype)
	}
}

// resultsStorage returns the inline aggregate storage that a result handle
// will retain. It rejects an oversized value before the host function runs.
func resultsStorage(fn reflect.Type) (bytes uint64) {
	for i := range fn.NumOut() {
		if i == fn.NumOut()-1 && fn.Out(i).Implements(reflect.TypeFor[error]()) {
			continue
		}
		if storage := aggregateStorage(fn.Out(i)); storage > 0 {
			madeFits(fn.Out(i), 1)
			bytes += storage
		}
	}
	return bytes
}

// hasStrings reports whether cloning value is necessary to detach every string
// it retains from a larger host allocation.
func hasStrings(rtype reflect.Type) bool {
	switch rtype.Kind() {
	case reflect.String:
		return true
	case reflect.Array:
		return rtype.Len() > 0 && hasStrings(rtype.Elem())
	case reflect.Struct:
		for i := range rtype.NumField() {
			if hasStrings(rtype.Field(i).Type) {
				return true
			}
		}
	}
	return false
}

func cloneResult(value reflect.Value, reserve func(uint64)) reflect.Value {
	if !hasStrings(value.Type()) {
		return value
	}
	switch value.Kind() {
	case reflect.String:
		text := value.String()
		reserve(uint64(len(text)))
		return reflect.ValueOf(strings.Clone(text)).Convert(value.Type())
	case reflect.Array:
		clone := reflect.New(value.Type()).Elem()
		for i := range value.Len() {
			clone.Index(i).Set(cloneResult(value.Index(i), reserve))
		}
		return clone
	case reflect.Struct:
		fields := reflect.New(value.Type()).Elem()
		fields.Set(value)
		clone := reflect.New(value.Type()).Elem()
		for i := range fields.NumField() {
			reachable(clone.Field(i)).Set(cloneResult(reachable(fields.Field(i)), reserve))
		}
		return clone
	default:
		return value
	}
}

// prepareResults detaches all result strings and represents a trailing error as
// whether there was one and its message. It does not flatten aggregates: the
// decoder walks them one leaf at a time. Every allocation is reserved before it
// is made, and total includes both aggregate storage and exact string copies.
func prepareResults(fn reflect.Type, results []reflect.Value, fits func(uint64)) (prepared []reflect.Value, held, total uint64) {
	prepared = make([]reflect.Value, 0, len(results)+1)
	reserve := func(bytes uint64) {
		if bytes > ^uint64(0)-total {
			panic("ffi: the size of a function's results overflows the host's accounting")
		}
		total += bytes
		fits(total)
	}
	for i, result := range results {
		if i == len(results)-1 && result.Type().Implements(reflect.TypeFor[error]()) {
			err, failed := result.Interface().(error)
			var message string
			if failed {
				text := err.Error()
				reserve(uint64(len(text)))
				message = strings.Clone(text)
			}
			return append(prepared, reflect.ValueOf(failed), reflect.ValueOf(message)), held, total
		}
		storage := aggregateStorage(result.Type())
		held += storage
		reserve(storage)
		prepared = append(prepared, cloneResult(result, reserve))
	}
	return prepared, held, total
}

// next returns the next scalar in the results, depth first. Complex numbers
// come apart because no wasm result can hold one.
func (d *statefulDecoder) next() reflect.Value {
	if d.value.IsValid() {
		if d.state >= d.value.Len() {
			panic("ffi: more bytes read than the string holds")
		}
		value := d.value.Index(d.state)
		d.state++
		return value
	}
	if d.pending.IsValid() {
		value := d.pending
		d.pending = reflect.Value{}
		return value
	}
	for {
		if len(d.slots) == 0 {
			if d.state >= len(d.results) {
				panic("ffi: more results read than the function returns")
			}
			value := d.results[d.state]
			d.state++
			if value.Type().Size() == 0 {
				continue
			}
			switch value.Kind() {
			case reflect.Struct:
				if !value.CanAddr() {
					fields := reflect.New(value.Type()).Elem()
					fields.Set(value)
					value = fields
				}
				d.slots = append(d.slots, slot{value: value})
				continue
			case reflect.Array:
				d.slots = append(d.slots, slot{value: value})
				continue
			case reflect.Complex64, reflect.Complex128:
				number := value.Complex()
				d.pending = reflect.ValueOf(imag(number))
				return reflect.ValueOf(real(number))
			default:
				return value
			}
		}

		top := &d.slots[len(d.slots)-1]
		var length int
		if top.value.Kind() == reflect.Struct {
			length = top.value.NumField()
		} else {
			length = top.value.Len()
		}
		if top.index >= length {
			d.slots = d.slots[:len(d.slots)-1]
			continue
		}
		var value reflect.Value
		if top.value.Kind() == reflect.Struct {
			value = reachable(top.value.Field(top.index))
		} else {
			value = top.value.Index(top.index)
		}
		top.index++
		if value.Type().Size() == 0 {
			continue
		}
		switch value.Kind() {
		case reflect.Struct:
			if !value.CanAddr() {
				fields := reflect.New(value.Type()).Elem()
				fields.Set(value)
				value = fields
			}
			d.slots = append(d.slots, slot{value: value})
		case reflect.Array:
			d.slots = append(d.slots, slot{value: value})
		case reflect.Complex64, reflect.Complex128:
			number := value.Complex()
			d.pending = reflect.ValueOf(imag(number))
			return reflect.ValueOf(real(number))
		default:
			return value
		}
	}
}

// recv receives what a channel holds, without waiting for it: the guest
// that owns the channel is the one waiting out the call it asked for, so a
// value that nothing has sent yet would never arrive.
func recv(structure reflect.Value) reflect.Value {
	val, ok := structure.TryRecv()
	if ok {
		return val
	}
	if !val.IsValid() {
		panic("ffi.decode: a channel holds nothing to receive")
	}
	panic("ffi.decode: chan closed")
}

func decode[T any](structure reflect.Value) T {
	switch structure.Kind() {
	case reflect.Chan:
		return recv(structure).Interface().(T)
	case reflect.Interface:
		return structure.Interface().(T)
	case reflect.Func:
		panic("ffi.decode: func not implemented")
	case reflect.Map:
		panic("ffi.decode: map not implemented")
	case reflect.Pointer:
		if structure.Type() == reflect.TypeFor[*statefulDecoder]() {
			decoder := structure.Interface().(*statefulDecoder)
			item := decoder.next()
			return item.Convert(reflect.TypeFor[T]()).Interface().(T)
		}
		return structure.Elem().Interface().(T)
	case reflect.Slice:
		panic("ffi.decode: stateless slice not implemented")
	case reflect.String:
		panic("ffi.decode: string not implemented")
	default:
		panic(fmt.Sprintf("ffi.decode: illegal decode %v", structure.Type()))
	}
}

func decodeRef(refs *references, structure reflect.Value, state int) uint64 {
	switch structure.Kind() {
	case reflect.Chan:
		received := recv(structure)
		if received.Kind() == reflect.String {
			// No longer in the channel, where it was counted as sent.
			refs.sink(-int64(received.Len()))
		}
		return new_ref(refs, received)
	case reflect.Func:
		panic("ffi.decode: func not implemented")
	case reflect.Map:
		panic("ffi.decode: map not implemented")
	case reflect.Pointer:
		if structure.Type() == reflect.TypeFor[*statefulDecoder]() {
			decoder := structure.Interface().(*statefulDecoder)
			return new_ref(refs, decoder.next())
		}
		return new_ref(refs, structure.Elem())
	case reflect.Slice:
		if elemType := structure.Type().Elem(); elemType == reflect.TypeFor[reflect.Value]() {
			return new_ref(refs, structure.Index(state).Interface().(reflect.Value))
		}
		element := structure.Index(state)
		if element.Kind() == reflect.String {
			// A string is handed over as a handle of its own.
			return new_ref(refs, element)
		}
		// A handle to an element holds the whole array of its slice,
		// even once the slice is freed, as the one from Slice.Elem does.
		bytes := uint64(structure.Cap()) * uint64(element.Type().Size())
		return refs.NewHeld(element, bytes)
	case reflect.String:
		panic("ffi.decode: string not implemented")
	case reflect.Struct:
		panic("ffi.decode: struct not implemented")
	default:
		panic(fmt.Sprintf("ffi.decodeRef: illegal decode %v", structure.Type()))
	}
}
