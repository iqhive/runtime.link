package grpc

import (
	"errors"
	"io"
	"math"
	"reflect"
	"unsafe"

	_ "unsafe"
)

// Encoder for the GRPC Protocol Buffers format.
//
// Switch types (see runtime.link/xyz.Switch) are encoded as enums, with the
// number of their case: its wire tag, or else its position.
//
// Struct fields are numbered by their position in the struct, starting at 1,
// unless the struct uses `wire:"N"` tags, in which case each tagged field is
// encoded with field number N and untagged fields are omitted (untagged
// embedded structs have their fields promoted). `wire:"-"` omits a field.
type Encoder struct {
	w io.Writer
}

//go:linkname write runtime.link/api/grpc.write_impl
//go:noescape
func write(w io.Writer, buf []byte) (int, error)

func write_string(w io.Writer, s string) (int, error) {
	return write(w, unsafe.Slice(unsafe.StringData(s), len(s)))
}

func write_impl(w io.Writer, buf []byte) (int, error) {
	return w.Write(buf)
}

func NewEncoder(w io.Writer) *Encoder {
	return &Encoder{w: w}
}

func (e *Encoder) Encode(v any) error {
	if err := e.encode(1, reflect.ValueOf(v)); err != nil {
		return err
	}
	return nil
}

// enumeration is a switch type (see runtime.link/xyz.Switch), which is encoded
// as the number of its case, as protobuf encodes enums.
type enumeration interface {
	EnumNumber() (int64, bool)
}

// settableEnumeration is a pointer to an [enumeration].
type settableEnumeration interface {
	SetEnumNumber(int64) bool
}

var (
	enumerationType         = reflect.TypeFor[enumeration]()
	settableEnumerationType = reflect.TypeFor[settableEnumeration]()
)

// isEnumeration reports whether values of rtype are encoded as enums.
func isEnumeration(rtype reflect.Type) bool {
	return rtype.Kind() == reflect.Struct && rtype.Implements(enumerationType)
}

// enumNumberOf returns the number an enumeration is encoded as, reporting
// false if it has none (a name that is not one of its cases), in which case
// it is not encoded.
func enumNumberOf(rvalue reflect.Value) (int64, bool) {
	if !rvalue.CanInterface() {
		return 0, false
	}
	return rvalue.Interface().(enumeration).EnumNumber()
}

func sizeof(n wireNumber, rvalue reflect.Value) (int, int) {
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
			head, body := sizeof(wireNumber(i)+1, rvalue.Index(i))
			size += head + body
		}
		return sizeTag(n) + sizeVarint(uint64(size)), size
	case reflect.Slice:
		if rtype.Elem().Kind() == reflect.Uint8 {
			return sizeTag(n) + sizeVarint(uint64(rvalue.Len())), rvalue.Len()
		}
		var size int
		for i := 0; i < rvalue.Len(); i++ {
			head, body := sizeof(n, rvalue.Index(i))
			size += head + body
		}
		return 0, size
	case reflect.Map:
		return sizeof_map_noescape(n, rvalue)
	case reflect.Interface, reflect.Pointer:
		if rvalue.IsNil() {
			return 0, 0
		}
		return sizeof(n, rvalue.Elem())
	case reflect.Struct:
		fields, err := fieldsOf(rtype)
		if err != nil {
			return -1, 0 // reported by encode.
		}
		var size int
		for _, field := range fields {
			head, body := sizeof(field.num, rvalue.FieldByIndex(field.index))
			size += head + body
		}
		return sizeTag(n) + sizeVarint(uint64(size)), size
	}
	return -1, 0
}

func (e *Encoder) encode(n wireNumber, rvalue reflect.Value) error {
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
		_, err := write(e.w, slice)
		return err
	}
	switch rtype.Kind() {
	case reflect.Bool:
		slice = appendTag(slice[:], n, typeVarint)
		slice = appendVarint(slice[:], encodeBool(rvalue.Bool()))
		_, err := write(e.w, slice)
		return err
	case reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Int:
		slice = appendTag(slice[:], n, typeVarint)
		slice = appendVarint(slice[:], encodeInt(rvalue.Int()))
		_, err := write(e.w, slice)
		return err
	case reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uint:
		slice = appendTag(slice[:], n, typeVarint)
		slice = appendVarint(slice[:], rvalue.Uint())
		_, err := write(e.w, slice)
		return err
	case reflect.Float32:
		slice = appendTag(slice[:], n, typeFixed32)
		slice = appendFixed32(slice[:], math.Float32bits(float32(rvalue.Float())))
		_, err := write(e.w, slice)
		return err
	case reflect.Float64:
		slice = appendTag(slice[:], n, typeFixed64)
		slice = appendFixed64(slice[:], math.Float64bits(rvalue.Float()))
		_, err := write(e.w, slice)
		return err
	case reflect.String:
		slice = appendTag(slice[:], n, typeBytes)
		slice = appendVarint(slice[:], uint64(len(rvalue.String())))
		if _, err := write(e.w, slice); err != nil {
			return err
		}
		_, err := write_string(e.w, rvalue.String())
		return err
	case reflect.Array:
		slice = appendTag(slice[:], n, typeBytes)
		_, size := sizeof(n, rvalue)
		slice = appendVarint(slice[:], uint64(size))
		if _, err := write(e.w, slice); err != nil {
			return err
		}
		for i := 0; i < rvalue.Len(); i++ {
			if err := e.encode(wireNumber(i)+1, rvalue.Index(i)); err != nil {
				return err
			}
		}
		return nil
	case reflect.Slice:
		if rtype.Elem().Kind() == reflect.Uint8 {
			slice = appendTag(slice[:], n, typeBytes)
			slice = appendVarint(slice[:], uint64(rvalue.Len()))
			if _, err := write(e.w, slice); err != nil {
				return err
			}
			_, err := write(e.w, rvalue.Bytes())
			return err
		}
		for i := 0; i < rvalue.Len(); i++ {
			if err := e.encode(n, rvalue.Index(i)); err != nil {
				return err
			}
		}
		return nil
	case reflect.Map:
		return encode_map_noescape(e, n, rvalue)
	case reflect.Interface, reflect.Pointer:
		if rvalue.IsNil() {
			return nil
		}
		return e.encode(n, rvalue.Elem())
	case reflect.Struct:
		fields, err := fieldsOf(rtype)
		if err != nil {
			return err
		}
		slice = appendTag(slice[:], n, typeBytes)
		_, size := sizeof(n, rvalue)
		slice = appendVarint(slice[:], uint64(size))
		if _, err := write(e.w, slice); err != nil {
			return err
		}
		for _, field := range fields {
			if err := e.encode(field.num, rvalue.FieldByIndex(field.index)); err != nil {
				return err
			}
		}
		return nil
	}
	return errors.New("unsupported type")
}

//go:linkname sizeof_map_noescape runtime.link/api/grpc.sizeof_map
//go:noescape
func sizeof_map_noescape(n wireNumber, rvalue reflect.Value) (int, int)

//go:linkname encode_map_noescape runtime.link/api/grpc.encode_map
//go:noescape
func encode_map_noescape(e *Encoder, n wireNumber, rvalue reflect.Value) error

//go:linkname reflect_new_at_noescape runtime.link/api/grpc.reflect_new_at
//go:noescape
func reflect_new_at_noescape(t reflect.Type, p unsafe.Pointer) reflect.Value

func reflect_new_at(t reflect.Type, p unsafe.Pointer) reflect.Value {
	return reflect.NewAt(t, p)
}

func sizeof_map(n wireNumber, rvalue reflect.Value) (int, int) {
	var size int
	iter := rvalue.MapRange()
	var keyBuf, valBuf [3]uintptr
	var key, val reflect.Value
	if rvalue.Type().Key().Size() < 24 {
		key = reflect_new_at_noescape(rvalue.Type().Key(), unsafe.Pointer(&keyBuf)).Elem()
	} else {
		key = reflect.New(rvalue.Type().Key()).Elem()
	}
	if rvalue.Type().Elem().Size() < 24 {
		val = reflect_new_at_noescape(rvalue.Type().Elem(), unsafe.Pointer(&valBuf)).Elem()
	} else {
		val = reflect.New(rvalue.Type().Elem()).Elem()
	}
	for iter.Next() {
		key.SetIterKey(iter)
		val.SetIterValue(iter)
		entry := sizeof_entry(key, val)
		size += sizeTag(n) + sizeVarint(uint64(entry)) + entry
	}
	return 0, size // each entry is a separately tagged message.
}

// sizeof_entry returns the size of the message holding a map entry.
func sizeof_entry(key, val reflect.Value) int {
	keyHead, keyBody := sizeof(1, key)
	valHead, valBody := sizeof(2, val)
	return keyHead + keyBody + valHead + valBody
}

func encode_map(e *Encoder, n wireNumber, rvalue reflect.Value) error {
	var stack [16]byte
	var slice = stack[0:0:cap(stack)]
	iter := rvalue.MapRange()
	var keyBuf, valBuf [3]uintptr
	var key, val reflect.Value
	if rvalue.Type().Key().Size() < 24 {
		key = reflect_new_at_noescape(rvalue.Type().Key(), unsafe.Pointer(&keyBuf)).Elem()
	} else {
		key = reflect.New(rvalue.Type().Key()).Elem()
	}
	if rvalue.Type().Elem().Size() < 24 {
		val = reflect_new_at_noescape(rvalue.Type().Elem(), unsafe.Pointer(&valBuf)).Elem()
	} else {
		val = reflect.New(rvalue.Type().Elem()).Elem()
	}
	for iter.Next() {
		key.SetIterKey(iter)
		val.SetIterValue(iter)
		slice = stack[0:0:cap(stack)]
		slice = appendTag(slice[:], n, typeBytes)
		slice = appendVarint(slice[:], uint64(sizeof_entry(key, val)))
		if _, err := write(e.w, slice); err != nil {
			return err
		}
		if err := e.encode(1, key); err != nil {
			return err
		}
		if err := e.encode(2, val); err != nil {
			return err
		}
	}
	return nil
}
