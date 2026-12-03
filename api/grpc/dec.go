package grpc

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"slices"
)

// Decoder for the GRPC Protocol Buffers format, reading what an [Encoder]
// writes. Struct fields are numbered as they are by the [Encoder], fields
// that are not known are skipped, and fields that occur more than once are
// merged as protobuf does: the last scalar wins, messages are merged and
// repeated fields are appended to.
type Decoder struct {
	r io.Reader
}

// NewDecoder returns a new decoder that reads from r.
func NewDecoder(r io.Reader) *Decoder {
	return &Decoder{r: r}
}

// Decode reads the rest of the input, which is not self-delimiting, and
// decodes the value an [Encoder] wrote into the value pointed to by v.
func (d *Decoder) Decode(v any) error {
	rvalue := reflect.ValueOf(v)
	if rvalue.Kind() != reflect.Pointer || rvalue.IsNil() {
		return fmt.Errorf("grpc: Decode requires a non-nil pointer, not %T", v)
	}
	b, err := io.ReadAll(d.r)
	if err != nil {
		return err
	}
	elem := rvalue.Elem()
	err = decodeMessage(b, DefaultRecursionLimit, func(num wireNumber) (reflect.Value, bool) {
		return elem, num == 1
	})
	if err != nil {
		return fmt.Errorf("grpc: cannot decode %s: %w", elem.Type(), err)
	}
	return nil
}

// Marshal returns the protobuf encoding of the struct v (or of the struct v
// points to) as a bare message, as it is sent in the body of a gRPC call.
func Marshal(v any) ([]byte, error) {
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
	enc := NewEncoder(&buf)
	for _, field := range fields {
		if err := enc.encode(field.num, rvalue.FieldByIndex(field.index)); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}

// Unmarshal decodes the bare protobuf message data, as it is received in the
// body of a gRPC call, into the struct pointed to by v.
func Unmarshal(data []byte, v any) error {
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
	if err := decodeStruct(data, rvalue, DefaultRecursionLimit); err != nil {
		return fmt.Errorf("grpc: cannot decode %s: %w", rvalue.Type(), err)
	}
	return nil
}

var errRecursionDepth = errors.New("exceeded maximum recursion depth")

// decodeMessage decodes the fields of a message, decoding each one that field
// returns a value for into that value, and skipping the rest.
func decodeMessage(b []byte, depth int, field func(wireNumber) (reflect.Value, bool)) error {
	if depth < 0 {
		return errRecursionDepth
	}
	for len(b) > 0 {
		num, typ, n := consumeTag(b)
		if n < 0 {
			return parseError(n)
		}
		b = b[n:]
		if rvalue, ok := field(num); ok {
			n, err := decodeValue(rvalue, typ, b, depth)
			if err != nil {
				return fmt.Errorf("field %d: %w", num, err)
			}
			b = b[n:]
			continue
		}
		n = consumeFieldValueD(num, typ, b, depth)
		if n < 0 {
			if n == errCodeRecursionDepth {
				return errRecursionDepth
			}
			return parseError(n)
		}
		b = b[n:]
	}
	return nil
}

func decodeStruct(b []byte, rvalue reflect.Value, depth int) error {
	fields, err := fieldsOf(rvalue.Type())
	if err != nil {
		return err
	}
	return decodeMessage(b, depth, func(num wireNumber) (reflect.Value, bool) {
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

// decodeValue decodes the value of a field with wire type typ from the start
// of b into rvalue, returning the number of bytes it consumed.
func decodeValue(rvalue reflect.Value, typ wireType, b []byte, depth int) (int, error) {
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
		return decodeSlice(rvalue, typ, b, depth)
	case reflect.Array:
		if err := want(typeBytes); err != nil {
			return 0, err
		}
		v, n := consumeBytes(b)
		if n < 0 {
			return 0, parseError(n)
		}
		return n, decodeMessage(v, depth-1, func(num wireNumber) (reflect.Value, bool) {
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
		err := decodeMessage(v, depth-1, func(num wireNumber) (reflect.Value, bool) {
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
		return decodeValue(rvalue.Elem(), typ, b, depth)
	case reflect.Interface:
		if rvalue.IsNil() || rvalue.Elem().Kind() != reflect.Pointer || rvalue.Elem().IsNil() {
			return 0, fmt.Errorf("cannot decode into %s without a pointer in it to decode into", rtype)
		}
		return decodeValue(rvalue.Elem(), typ, b, depth)
	case reflect.Struct:
		if err := want(typeBytes); err != nil {
			return 0, err
		}
		v, n := consumeBytes(b)
		if n < 0 {
			return 0, parseError(n)
		}
		return n, decodeStruct(v, rvalue, depth-1)
	}
	return 0, fmt.Errorf("unsupported type %s", rtype)
}

// decodeSlice decodes a bytes field into a []byte, or appends an element of
// a repeated field, or all the elements of a packed one, to rvalue.
func decodeSlice(rvalue reflect.Value, typ wireType, b []byte, depth int) (int, error) {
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
		packed, ok := packedType(elem.Kind())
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
				m, err := decodeValue(item, packed, v, depth)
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
	n, err := decodeValue(item, typ, b, depth)
	if err != nil {
		return 0, err
	}
	rvalue.Set(reflect.Append(rvalue, item))
	return n, nil
}

// packedType returns the wire type of each element of a packed repeated
// field of the given kind, if it can be packed.
func packedType(kind reflect.Kind) (wireType, bool) {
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
