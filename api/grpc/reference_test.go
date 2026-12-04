package grpc

// This file keeps the reflection based encoder and decoder that the codecs
// replaced, as a reference that their output and results are compared with.

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"slices"
	"unsafe"
)

// refEncoder for the GRPC Protocol Buffers format.
//
// Switch types (see runtime.link/xyz.Switch) are encoded as enums, with the
// number of their case: its wire tag, or else its position.
//
// Struct fields are numbered by their position in the struct, starting at 1,
// unless the struct uses `wire:"N"` tags, in which case each tagged field is
// encoded with field number N and untagged fields are omitted (untagged
// embedded structs have their fields promoted). `wire:"-"` omits a field.
type refEncoder struct {
	w io.Writer
}

func refWrite_string(w io.Writer, s string) (int, error) {
	return refWrite_impl(w, unsafe.Slice(unsafe.StringData(s), len(s)))
}

func refWrite_impl(w io.Writer, buf []byte) (int, error) { return w.Write(buf) }

func refNewEncoder(w io.Writer) *refEncoder {
	return &refEncoder{w: w}
}

func (e *refEncoder) Encode(v any) error {
	if err := e.refEncode(1, reflect.ValueOf(v)); err != nil {
		return err
	}
	return nil
}

func refSizeof(n wireNumber, rvalue reflect.Value) (int, int) {
	rtype := rvalue.Type()
	if isEnumeration(rtype) {
		number, ok := enumNumberOf(rvalue)
		if !ok {
			return 0, 0
		}
		return sizeTag(n), sizeVarint(encodeInt(number))
	}
	switch rtype.Kind() {
	case reflect.Bool:
		return sizeTag(n), 1
	case reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Int:
		return sizeTag(n), sizeVarint(encodeInt(rvalue.Int()))
	case reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uint:
		return sizeTag(n), sizeVarint(rvalue.Uint())
	case reflect.Float32:
		return sizeTag(n), 4
	case reflect.Float64:
		return sizeTag(n), 8
	case reflect.String:
		return sizeTag(n) + sizeVarint(uint64(len(rvalue.String()))), len(rvalue.String())
	case reflect.Array:
		var size int
		for i := 0; i < rvalue.Len(); i++ {
			head, body := refSizeof(wireNumber(i)+1, rvalue.Index(i))
			size += head + body
		}
		return sizeTag(n) + sizeVarint(uint64(size)), size
	case reflect.Slice:
		if rtype.Elem().Kind() == reflect.Uint8 {
			return sizeTag(n) + sizeVarint(uint64(rvalue.Len())), rvalue.Len()
		}
		var size int
		for i := 0; i < rvalue.Len(); i++ {
			head, body := refSizeof(n, rvalue.Index(i))
			size += head + body
		}
		return 0, size
	case reflect.Map:
		return refSizeof_map(n, rvalue)
	case reflect.Interface, reflect.Pointer:
		if rvalue.IsNil() {
			return 0, 0
		}
		return refSizeof(n, rvalue.Elem())
	case reflect.Struct:
		fields, err := fieldsOf(rtype)
		if err != nil {
			return -1, 0 // reported by encode.
		}
		var size int
		for _, field := range fields {
			head, body := refSizeof(field.num, rvalue.FieldByIndex(field.index))
			size += head + body
		}
		return sizeTag(n) + sizeVarint(uint64(size)), size
	}
	return -1, 0
}

func (e *refEncoder) refEncode(n wireNumber, rvalue reflect.Value) error {
	var stack [16]byte
	var slice = stack[0:0:cap(stack)]
	rtype := rvalue.Type()
	if isEnumeration(rtype) {
		number, ok := enumNumberOf(rvalue)
		if !ok {
			return nil
		}
		slice = appendTag(slice[:], n, typeVarint)
		slice = appendVarint(slice[:], encodeInt(number))
		_, err := refWrite_impl(e.w, slice)
		return err
	}
	switch rtype.Kind() {
	case reflect.Bool:
		slice = appendTag(slice[:], n, typeVarint)
		slice = appendVarint(slice[:], encodeBool(rvalue.Bool()))
		_, err := refWrite_impl(e.w, slice)
		return err
	case reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Int:
		slice = appendTag(slice[:], n, typeVarint)
		slice = appendVarint(slice[:], encodeInt(rvalue.Int()))
		_, err := refWrite_impl(e.w, slice)
		return err
	case reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uint:
		slice = appendTag(slice[:], n, typeVarint)
		slice = appendVarint(slice[:], rvalue.Uint())
		_, err := refWrite_impl(e.w, slice)
		return err
	case reflect.Float32:
		slice = appendTag(slice[:], n, typeFixed32)
		slice = appendFixed32(slice[:], math.Float32bits(float32(rvalue.Float())))
		_, err := refWrite_impl(e.w, slice)
		return err
	case reflect.Float64:
		slice = appendTag(slice[:], n, typeFixed64)
		slice = appendFixed64(slice[:], math.Float64bits(rvalue.Float()))
		_, err := refWrite_impl(e.w, slice)
		return err
	case reflect.String:
		slice = appendTag(slice[:], n, typeBytes)
		slice = appendVarint(slice[:], uint64(len(rvalue.String())))
		if _, err := refWrite_impl(e.w, slice); err != nil {
			return err
		}
		_, err := refWrite_string(e.w, rvalue.String())
		return err
	case reflect.Array:
		slice = appendTag(slice[:], n, typeBytes)
		_, size := refSizeof(n, rvalue)
		slice = appendVarint(slice[:], uint64(size))
		if _, err := refWrite_impl(e.w, slice); err != nil {
			return err
		}
		for i := 0; i < rvalue.Len(); i++ {
			if err := e.refEncode(wireNumber(i)+1, rvalue.Index(i)); err != nil {
				return err
			}
		}
		return nil
	case reflect.Slice:
		if rtype.Elem().Kind() == reflect.Uint8 {
			slice = appendTag(slice[:], n, typeBytes)
			slice = appendVarint(slice[:], uint64(rvalue.Len()))
			if _, err := refWrite_impl(e.w, slice); err != nil {
				return err
			}
			_, err := refWrite_impl(e.w, rvalue.Bytes())
			return err
		}
		for i := 0; i < rvalue.Len(); i++ {
			if err := e.refEncode(n, rvalue.Index(i)); err != nil {
				return err
			}
		}
		return nil
	case reflect.Map:
		return refEncode_map(e, n, rvalue)
	case reflect.Interface, reflect.Pointer:
		if rvalue.IsNil() {
			return nil
		}
		return e.refEncode(n, rvalue.Elem())
	case reflect.Struct:
		fields, err := fieldsOf(rtype)
		if err != nil {
			return err
		}
		slice = appendTag(slice[:], n, typeBytes)
		_, size := refSizeof(n, rvalue)
		slice = appendVarint(slice[:], uint64(size))
		if _, err := refWrite_impl(e.w, slice); err != nil {
			return err
		}
		for _, field := range fields {
			if err := e.refEncode(field.num, rvalue.FieldByIndex(field.index)); err != nil {
				return err
			}
		}
		return nil
	}
	return errors.New("unsupported type")
}

func refReflect_new_at(t reflect.Type, p unsafe.Pointer) reflect.Value {
	return reflect.NewAt(t, p)
}

func refSizeof_map(n wireNumber, rvalue reflect.Value) (int, int) {
	var size int
	iter := rvalue.MapRange()
	var keyBuf, valBuf [3]uintptr
	var key, val reflect.Value
	if rvalue.Type().Key().Size() < 24 {
		key = refReflect_new_at(rvalue.Type().Key(), unsafe.Pointer(&keyBuf)).Elem()
	} else {
		key = reflect.New(rvalue.Type().Key()).Elem()
	}
	if rvalue.Type().Elem().Size() < 24 {
		val = refReflect_new_at(rvalue.Type().Elem(), unsafe.Pointer(&valBuf)).Elem()
	} else {
		val = reflect.New(rvalue.Type().Elem()).Elem()
	}
	for iter.Next() {
		key.SetIterKey(iter)
		val.SetIterValue(iter)
		entry := refSizeof_entry(key, val)
		size += sizeTag(n) + sizeVarint(uint64(entry)) + entry
	}
	return 0, size // each entry is a separately tagged message.
}

// refSizeof_entry returns the size of the message holding a map entry.
func refSizeof_entry(key, val reflect.Value) int {
	keyHead, keyBody := refSizeof(1, key)
	valHead, valBody := refSizeof(2, val)
	return keyHead + keyBody + valHead + valBody
}

func refEncode_map(e *refEncoder, n wireNumber, rvalue reflect.Value) error {
	var stack [16]byte
	var slice = stack[0:0:cap(stack)]
	iter := rvalue.MapRange()
	var keyBuf, valBuf [3]uintptr
	var key, val reflect.Value
	if rvalue.Type().Key().Size() < 24 {
		key = refReflect_new_at(rvalue.Type().Key(), unsafe.Pointer(&keyBuf)).Elem()
	} else {
		key = reflect.New(rvalue.Type().Key()).Elem()
	}
	if rvalue.Type().Elem().Size() < 24 {
		val = refReflect_new_at(rvalue.Type().Elem(), unsafe.Pointer(&valBuf)).Elem()
	} else {
		val = reflect.New(rvalue.Type().Elem()).Elem()
	}
	for iter.Next() {
		key.SetIterKey(iter)
		val.SetIterValue(iter)
		slice = stack[0:0:cap(stack)]
		slice = appendTag(slice[:], n, typeBytes)
		slice = appendVarint(slice[:], uint64(refSizeof_entry(key, val)))
		if _, err := refWrite_impl(e.w, slice); err != nil {
			return err
		}
		if err := e.refEncode(1, key); err != nil {
			return err
		}
		if err := e.refEncode(2, val); err != nil {
			return err
		}
	}
	return nil
}

// refDecoder for the GRPC Protocol Buffers format, reading what an [refEncoder]
// writes. Struct fields are numbered as they are by the [refEncoder], fields
// that are not known are skipped, and fields that occur more than once are
// merged as protobuf does: the last scalar wins, messages are merged and
// repeated fields are appended to.
type refDecoder struct {
	r io.Reader
}

// refNewDecoder returns a new decoder that reads from r.
func refNewDecoder(r io.Reader) *refDecoder {
	return &refDecoder{r: r}
}

// Decode reads the rest of the input, which is not self-delimiting, and
// decodes the value an [refEncoder] wrote into the value pointed to by v.
func (d *refDecoder) Decode(v any) error {
	rvalue := reflect.ValueOf(v)
	if rvalue.Kind() != reflect.Pointer || rvalue.IsNil() {
		return fmt.Errorf("grpc: Decode requires a non-nil pointer, not %T", v)
	}
	b, err := io.ReadAll(d.r)
	if err != nil {
		return err
	}
	elem := rvalue.Elem()
	err = refDecodeMessage(b, DefaultRecursionLimit, func(num wireNumber) (reflect.Value, bool) {
		return elem, num == 1
	})
	if err != nil {
		return fmt.Errorf("grpc: cannot decode %s: %w", elem.Type(), err)
	}
	return nil
}

// refMarshal returns the protobuf encoding of the struct v (or of the struct v
// points to) as a bare message, as it is sent in the body of a gRPC call.
func refMarshal(v any) ([]byte, error) {
	rvalue := reflect.ValueOf(v)
	for rvalue.Kind() == reflect.Pointer || rvalue.Kind() == reflect.Interface {
		if rvalue.IsNil() {
			return nil, nil
		}
		rvalue = rvalue.Elem()
	}
	if rvalue.Kind() != reflect.Struct {
		return nil, fmt.Errorf("grpc: Marshal requires a struct, not %T", v)
	}
	fields, err := fieldsOf(rvalue.Type())
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := refNewEncoder(&buf)
	for _, field := range fields {
		if err := enc.refEncode(field.num, rvalue.FieldByIndex(field.index)); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}

// refUnmarshal decodes the bare protobuf message data, as it is received in the
// body of a gRPC call, into the struct pointed to by v.
func refUnmarshal(data []byte, v any) error {
	rvalue := reflect.ValueOf(v)
	if rvalue.Kind() != reflect.Pointer || rvalue.IsNil() {
		return fmt.Errorf("grpc: Unmarshal requires a non-nil pointer, not %T", v)
	}
	rvalue = rvalue.Elem()
	for rvalue.Kind() == reflect.Pointer {
		if rvalue.IsNil() {
			rvalue.Set(reflect.New(rvalue.Type().Elem()))
		}
		rvalue = rvalue.Elem()
	}
	if rvalue.Kind() != reflect.Struct {
		return fmt.Errorf("grpc: Unmarshal requires a pointer to a struct, not %T", v)
	}
	if err := refDecodeStruct(data, rvalue, DefaultRecursionLimit); err != nil {
		return fmt.Errorf("grpc: cannot decode %s: %w", rvalue.Type(), err)
	}
	return nil
}

var refErrRecursionDepth = errors.New("exceeded maximum recursion depth")

// refDecodeMessage decodes the fields of a message, decoding each one that field
// returns a value for into that value, and skipping the rest.
func refDecodeMessage(b []byte, depth int, field func(wireNumber) (reflect.Value, bool)) error {
	if depth < 0 {
		return refErrRecursionDepth
	}
	for len(b) > 0 {
		num, typ, n := consumeTag(b)
		if n < 0 {
			return parseError(n)
		}
		b = b[n:]
		if rvalue, ok := field(num); ok {
			n, err := refDecodeValue(rvalue, typ, b, depth)
			if err != nil {
				return fmt.Errorf("field %d: %w", num, err)
			}
			b = b[n:]
			continue
		}
		n = consumeFieldValueD(num, typ, b, depth)
		if n < 0 {
			if n == errCodeRecursionDepth {
				return refErrRecursionDepth
			}
			return parseError(n)
		}
		b = b[n:]
	}
	return nil
}

func refDecodeStruct(b []byte, rvalue reflect.Value, depth int) error {
	fields, err := fieldsOf(rvalue.Type())
	if err != nil {
		return err
	}
	return refDecodeMessage(b, depth, func(num wireNumber) (reflect.Value, bool) {
		i, ok := slices.BinarySearchFunc(fields, num, func(f wireField, n wireNumber) int {
			return cmp.Compare(f.num, n)
		})
		if !ok {
			return reflect.Value{}, false
		}
		field := rvalue.FieldByIndex(fields[i].index)
		return field, field.CanSet() // unexported fields are skipped.
	})
}

// refDecodeValue decodes the value of a field with wire type typ from the start
// of b into rvalue, returning the number of bytes it consumed.
func refDecodeValue(rvalue reflect.Value, typ wireType, b []byte, depth int) (int, error) {
	rtype := rvalue.Type()
	want := func(expected wireType) error {
		if typ != expected {
			return fmt.Errorf("wire type %d cannot be decoded into %s", typ, rtype)
		}
		return nil
	}
	if isEnumeration(rtype) && rvalue.CanAddr() && reflect.PointerTo(rtype).Implements(settableEnumerationType) {
		if err := want(typeVarint); err != nil {
			return 0, err
		}
		v, n := consumeVarint(b)
		if n < 0 {
			return 0, parseError(n)
		}
		// a number that is not one of the cases of a switch of names is
		// dropped, as an unknown field is.
		rvalue.Addr().Interface().(settableEnumeration).SetEnumNumber(int64(v))
		return n, nil
	}
	switch rtype.Kind() {
	case reflect.Bool, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Int,
		reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uint:
		if err := want(typeVarint); err != nil {
			return 0, err
		}
		v, n := consumeVarint(b)
		if n < 0 {
			return 0, parseError(n)
		}
		switch rtype.Kind() {
		case reflect.Bool:
			rvalue.SetBool(decodeBool(v))
		case reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uint:
			rvalue.SetUint(v) // truncated to the size of the field, as protobuf does.
		default:
			rvalue.SetInt(int64(v))
		}
		return n, nil
	case reflect.Float32:
		if err := want(typeFixed32); err != nil {
			return 0, err
		}
		v, n := consumeFixed32(b)
		if n < 0 {
			return 0, parseError(n)
		}
		rvalue.SetFloat(float64(math.Float32frombits(v)))
		return n, nil
	case reflect.Float64:
		if err := want(typeFixed64); err != nil {
			return 0, err
		}
		v, n := consumeFixed64(b)
		if n < 0 {
			return 0, parseError(n)
		}
		rvalue.SetFloat(math.Float64frombits(v))
		return n, nil
	case reflect.String:
		if err := want(typeBytes); err != nil {
			return 0, err
		}
		v, n := consumeBytes(b)
		if n < 0 {
			return 0, parseError(n)
		}
		rvalue.SetString(string(v))
		return n, nil
	case reflect.Slice:
		return refDecodeSlice(rvalue, typ, b, depth)
	case reflect.Array:
		if err := want(typeBytes); err != nil {
			return 0, err
		}
		v, n := consumeBytes(b)
		if n < 0 {
			return 0, parseError(n)
		}
		return n, refDecodeMessage(v, depth-1, func(num wireNumber) (reflect.Value, bool) {
			if int(num) > rvalue.Len() {
				return reflect.Value{}, false
			}
			return rvalue.Index(int(num) - 1), true
		})
	case reflect.Map:
		if err := want(typeBytes); err != nil {
			return 0, err
		}
		v, n := consumeBytes(b)
		if n < 0 {
			return 0, parseError(n)
		}
		key := reflect.New(rtype.Key()).Elem()
		val := reflect.New(rtype.Elem()).Elem()
		err := refDecodeMessage(v, depth-1, func(num wireNumber) (reflect.Value, bool) {
			switch num {
			case 1:
				return key, true
			case 2:
				return val, true
			}
			return reflect.Value{}, false
		})
		if err != nil {
			return 0, err
		}
		if rvalue.IsNil() {
			rvalue.Set(reflect.MakeMap(rtype))
		}
		rvalue.SetMapIndex(key, val)
		return n, nil
	case reflect.Pointer:
		if rvalue.IsNil() {
			rvalue.Set(reflect.New(rtype.Elem()))
		}
		return refDecodeValue(rvalue.Elem(), typ, b, depth)
	case reflect.Interface:
		if rvalue.IsNil() || rvalue.Elem().Kind() != reflect.Pointer || rvalue.Elem().IsNil() {
			return 0, fmt.Errorf("cannot decode into %s without a pointer in it to decode into", rtype)
		}
		return refDecodeValue(rvalue.Elem(), typ, b, depth)
	case reflect.Struct:
		if err := want(typeBytes); err != nil {
			return 0, err
		}
		v, n := consumeBytes(b)
		if n < 0 {
			return 0, parseError(n)
		}
		return n, refDecodeStruct(v, rvalue, depth-1)
	}
	return 0, fmt.Errorf("unsupported type %s", rtype)
}

// refDecodeSlice decodes a bytes field into a []byte, or appends an element of
// a repeated field, or all the elements of a packed one, to rvalue.
func refDecodeSlice(rvalue reflect.Value, typ wireType, b []byte, depth int) (int, error) {
	elem := rvalue.Type().Elem()
	switch elem.Kind() {
	case reflect.Uint8:
		if typ != typeBytes {
			return 0, fmt.Errorf("wire type %d cannot be decoded into %s", typ, rvalue.Type())
		}
		v, n := consumeBytes(b)
		if n < 0 {
			return 0, parseError(n)
		}
		rvalue.SetBytes(bytes.Clone(v))
		return n, nil
	case reflect.Slice, reflect.Map:
		if elem.Kind() == reflect.Map || elem.Elem().Kind() != reflect.Uint8 {
			return 0, fmt.Errorf("unsupported type %s", rvalue.Type())
		}
	}
	if typ == typeBytes {
		packed, ok := refPackedType(elem.Kind())
		if isEnumeration(elem) {
			packed, ok = typeVarint, true
		}
		if ok {
			v, n := consumeBytes(b)
			if n < 0 {
				return 0, parseError(n)
			}
			for len(v) > 0 {
				item := reflect.New(elem).Elem()
				m, err := refDecodeValue(item, packed, v, depth)
				if err != nil {
					return 0, err
				}
				rvalue.Set(reflect.Append(rvalue, item))
				v = v[m:]
			}
			return n, nil
		}
	}
	item := reflect.New(elem).Elem()
	n, err := refDecodeValue(item, typ, b, depth)
	if err != nil {
		return 0, err
	}
	rvalue.Set(reflect.Append(rvalue, item))
	return n, nil
}

// refPackedType returns the wire type of each element of a packed repeated
// field of the given kind, if it can be packed.
func refPackedType(kind reflect.Kind) (wireType, bool) {
	switch kind {
	case reflect.Bool, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Int,
		reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uint:
		return typeVarint, true
	case reflect.Float32:
		return typeFixed32, true
	case reflect.Float64:
		return typeFixed64, true
	}
	return 0, false
}
