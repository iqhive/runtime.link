package grpc

import (
	"bytes"
	"cmp"
	"fmt"
	"math"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
)

// codec is how values of a type are encoded and decoded, worked out once per
// type, so that the reflection needed to work it out (which interfaces the
// type implements, which fields a struct has) is not repeated for each value.
type codec struct {
	rtype reflect.Type
	kind  reflect.Kind

	enum    bool // encoded as the number of its case, see [enumeration].
	setEnum bool // a pointer to it is a [settableEnumeration].

	// structs.
	fields []fieldCodec // sorted by field number.
	byNum  []int32      // index+1 of the field with each number, 0 for none.
	err    error        // why the struct cannot be encoded.

	// pointers, slices and arrays (elements), and maps (values).
	elem *codec
	key  *codec // maps.

	// slices.
	bytes    bool     // []byte.
	packed   wireType // the wire type of an element of a packed slice,
	packable bool     // if it can be packed.

	size atomic.Int64 // the last size of a message, to allocate for the next.
}

// fieldCodec is a field of a struct, with its number and codec.
type fieldCodec struct {
	num   wireNumber
	index []int
	field int // index[0], when the field is not promoted, else -1.
	codec *codec
}

// maxDenseNumber is the largest field number looked up with a table, rather
// than a binary search.
const maxDenseNumber = 256

var (
	codecs   sync.Map // map[reflect.Type]*codec, of complete codecs.
	codecsMu sync.Mutex
)

// codecOf returns the codec for values of the type.
func codecOf(rtype reflect.Type) *codec {
	if c, ok := codecs.Load(rtype); ok {
		return c.(*codec)
	}
	codecsMu.Lock()
	defer codecsMu.Unlock()
	building := make(map[reflect.Type]*codec)
	c := buildCodec(rtype, building)
	for t, c := range building { // published once complete, as types may be recursive.
		codecs.Store(t, c)
	}
	return c
}

func buildCodec(rtype reflect.Type, building map[reflect.Type]*codec) *codec {
	if c, ok := codecs.Load(rtype); ok {
		return c.(*codec)
	}
	if c, ok := building[rtype]; ok {
		return c
	}
	c := &codec{rtype: rtype, kind: rtype.Kind()}
	building[rtype] = c
	if isEnumeration(rtype) { // still decoded as a struct, if it cannot be set.
		c.enum = true
		c.setEnum = reflect.PointerTo(rtype).Implements(settableEnumerationType)
	}
	switch c.kind {
	case reflect.Pointer, reflect.Array:
		c.elem = buildCodec(rtype.Elem(), building)
	case reflect.Slice:
		c.elem = buildCodec(rtype.Elem(), building)
		c.bytes = rtype.Elem().Kind() == reflect.Uint8
		c.packed, c.packable = packedType(rtype.Elem().Kind())
		if isEnumeration(rtype.Elem()) {
			c.packed, c.packable = typeVarint, true
		}
	case reflect.Map:
		c.key = buildCodec(rtype.Key(), building)
		c.elem = buildCodec(rtype.Elem(), building)
	case reflect.Struct:
		fields, err := fieldsOf(rtype)
		if err != nil {
			c.err = err
			return c
		}
		c.fields = make([]fieldCodec, 0, len(fields))
		for _, f := range fields {
			field := rtype.FieldByIndex(f.index)
			if !field.IsExported() { // so that it does not leak, and it cannot be decoded into.
				continue
			}
			fc := fieldCodec{num: f.num, index: f.index, field: -1, codec: buildCodec(field.Type, building)}
			if len(f.index) == 1 {
				fc.field = f.index[0]
			}
			c.fields = append(c.fields, fc)
		}
		if n := len(c.fields); n > 0 && c.fields[n-1].num <= maxDenseNumber {
			c.byNum = make([]int32, c.fields[n-1].num+1)
			for i, f := range c.fields {
				c.byNum[f.num] = int32(i) + 1
			}
		}
	}
	return c
}

// value returns the field of the struct value.
func (f *fieldCodec) value(rvalue reflect.Value) reflect.Value {
	if f.field >= 0 {
		return rvalue.Field(f.field)
	}
	return rvalue.FieldByIndex(f.index)
}

// lookup returns the field with the number, if the struct has one.
func (c *codec) lookup(num wireNumber) (*fieldCodec, bool) {
	if c.byNum != nil {
		if num < 0 || int(num) >= len(c.byNum) || c.byNum[num] == 0 {
			return nil, false
		}
		return &c.fields[c.byNum[num]-1], true
	}
	i, ok := slices.BinarySearchFunc(c.fields, num, func(f fieldCodec, n wireNumber) int {
		return cmp.Compare(f.num, n)
	})
	if !ok {
		return nil, false
	}
	return &c.fields[i], true
}

// hint returns the capacity to allocate for a message of the type.
func (c *codec) hint() int {
	return int(c.size.Load())
}

// sized records the size of a message of the type, for [codec.hint].
func (c *codec) sized(n int) {
	if int64(n) != c.size.Load() {
		c.size.Store(int64(n))
	}
}

// enumNumber returns the number an enumeration is encoded as, reporting false
// if it has none, or if it is an unexported field (which cannot be asked).
func enumNumber(rvalue reflect.Value) (int64, bool) {
	if !rvalue.CanInterface() {
		return 0, false
	}
	if rvalue.CanAddr() { // a pointer to it has the method too, without a copy.
		return rvalue.Addr().Interface().(enumeration).EnumNumber()
	}
	return rvalue.Interface().(enumeration).EnumNumber()
}

// append appends the encoding of the value, as field n, to b. The encoding
// is the same as the size-first encoding protobuf writes: the length of a
// nested message is reserved, then filled in once the message is appended.
// The value is nested inside depth others, see [maxDepth].
func (c *codec) append(b []byte, n wireNumber, rvalue reflect.Value, depth int) ([]byte, error) {
	if depth > maxDepth {
		return b, errTooDeep
	}
	if c.enum {
		number, ok := enumNumber(rvalue)
		if !ok {
			return b, nil
		}
		b = appendTag(b, n, typeVarint)
		return appendVarint(b, encodeInt(number)), nil
	}
	switch c.kind {
	case reflect.Bool:
		b = appendTag(b, n, typeVarint)
		return appendVarint(b, encodeBool(rvalue.Bool())), nil
	case reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Int:
		b = appendTag(b, n, typeVarint)
		return appendVarint(b, encodeInt(rvalue.Int())), nil
	case reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uint:
		b = appendTag(b, n, typeVarint)
		return appendVarint(b, rvalue.Uint()), nil
	case reflect.Float32:
		b = appendTag(b, n, typeFixed32)
		return appendFixed32(b, math.Float32bits(float32(rvalue.Float()))), nil
	case reflect.Float64:
		b = appendTag(b, n, typeFixed64)
		return appendFixed64(b, math.Float64bits(rvalue.Float())), nil
	case reflect.String:
		b = appendTag(b, n, typeBytes)
		s := rvalue.String()
		b = appendVarint(b, uint64(len(s)))
		return append(b, s...), nil
	case reflect.Array:
		b = appendTag(b, n, typeBytes)
		b, start := beginLength(b)
		for i := 0; i < rvalue.Len(); i++ {
			var err error
			if b, err = c.elem.append(b, wireNumber(i)+1, rvalue.Index(i), depth+1); err != nil {
				return b, err
			}
		}
		return endLength(b, start), nil
	case reflect.Slice:
		if c.bytes {
			if rvalue.Len() == 0 { // the protobuf default, left out as an empty list is.
				return b, nil
			}
			return appendBytes(appendTag(b, n, typeBytes), rvalue.Bytes()), nil
		}
		for i := 0; i < rvalue.Len(); i++ {
			var err error
			if b, err = c.elem.appendElem(b, n, rvalue.Index(i), depth+1); err != nil {
				return b, err
			}
		}
		return b, nil
	case reflect.Map:
		iter := rvalue.MapRange()
		for iter.Next() {
			b = appendTag(b, n, typeBytes)
			var start int
			var err error
			b, start = beginLength(b)
			if b, err = c.key.append(b, 1, iter.Key(), depth+1); err != nil {
				return b, err
			}
			if b, err = c.elem.append(b, 2, iter.Value(), depth+1); err != nil {
				return b, err
			}
			b = endLength(b, start)
		}
		return b, nil
	case reflect.Pointer:
		if rvalue.IsNil() {
			return b, nil
		}
		return c.elem.append(b, n, rvalue.Elem(), depth+1)
	case reflect.Interface:
		if rvalue.IsNil() {
			return b, nil
		}
		elem := rvalue.Elem()
		return codecOf(elem.Type()).append(b, n, elem, depth+1)
	case reflect.Struct:
		if c.err != nil {
			return b, c.err
		}
		b = appendTag(b, n, typeBytes)
		b, start := beginLength(b)
		b, err := c.appendFields(b, rvalue, depth)
		if err != nil {
			return b, err
		}
		return endLength(b, start), nil
	}
	return b, errUnsupported
}

// appendElem appends an element of a repeated field, as field n, to b. A
// repeated field is its elements one after another, with nothing to say where
// one ends and the next begins, so an element that is a list or a map, which
// would run into its neighbours, or a nil, which would leave the list shorter,
// is refused. A []byte is a single field, so a list of them is written, the
// empty ones too.
func (c *codec) appendElem(b []byte, n wireNumber, rvalue reflect.Value, depth int) ([]byte, error) {
	if depth > maxDepth {
		return b, errTooDeep
	}
	switch c.kind {
	case reflect.Slice:
		if !c.bytes {
			return b, errUnsupported
		}
		return appendBytes(appendTag(b, n, typeBytes), rvalue.Bytes()), nil
	case reflect.Map:
		return b, errUnsupported
	case reflect.Pointer:
		if rvalue.IsNil() {
			return b, errNilElement
		}
		return c.elem.appendElem(b, n, rvalue.Elem(), depth+1)
	case reflect.Interface:
		if rvalue.IsNil() {
			return b, errNilElement
		}
		elem := rvalue.Elem()
		return codecOf(elem.Type()).appendElem(b, n, elem, depth+1)
	}
	return c.append(b, n, rvalue, depth)
}

// appendFields appends the fields of a struct to b, as a bare message. The
// struct is nested inside depth others.
func (c *codec) appendFields(b []byte, rvalue reflect.Value, depth int) ([]byte, error) {
	if c.err != nil {
		return b, c.err
	}
	for i := range c.fields {
		f := &c.fields[i]
		var err error
		if b, err = f.codec.append(b, f.num, f.value(rvalue), depth+1); err != nil {
			return b, err
		}
	}
	return b, nil
}

// beginLength reserves a byte for the length of a nested message, which is
// appended after it, returning where the message starts.
func beginLength(b []byte) ([]byte, int) {
	b = append(b, 0)
	return b, len(b)
}

// endLength fills in the length of the nested message that starts at start,
// moving the message along when its length takes more than the byte reserved.
func endLength(b []byte, start int) []byte {
	size := len(b) - start
	if size < 0x80 {
		b[start-1] = byte(size)
		return b
	}
	var length [10]byte
	varint := appendVarint(length[:0], uint64(size))
	extra := len(varint) - 1
	b = append(b, length[:extra]...) // room to move the message along.
	copy(b[start+extra:], b[start:start+size])
	copy(b[start-1:], varint)
	return b
}

// decodeFields decodes the fields of a bare message into a struct, skipping
// those that it does not have (or that are unexported).
func (c *codec) decodeFields(b []byte, rvalue reflect.Value, depth int) error {
	if c.err != nil {
		return c.err
	}
	if depth < 0 {
		return errRecursionDepth
	}
	for len(b) > 0 {
		num, typ, n := consumeTag(b)
		if n < 0 {
			return parseError(n)
		}
		b = b[n:]
		if f, ok := c.lookup(num); ok {
			if field := f.value(rvalue); field.CanSet() {
				n, err := f.codec.decode(field, typ, b, depth)
				if err != nil {
					return fmt.Errorf("field %d: %w", num, err)
				}
				b = b[n:]
				continue
			}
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

func wrongType(typ wireType, rtype reflect.Type) error {
	return fmt.Errorf("wire type %d cannot be decoded into %s", typ, rtype)
}

// decode decodes the value of a field with wire type typ from the start of b
// into rvalue, returning the number of bytes it consumed.
func (c *codec) decode(rvalue reflect.Value, typ wireType, b []byte, depth int) (int, error) {
	if c.enum && c.setEnum && rvalue.CanAddr() {
		if typ != typeVarint {
			return 0, wrongType(typ, c.rtype)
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
	switch c.kind {
	case reflect.Bool, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Int,
		reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uint:
		if typ != typeVarint {
			return 0, wrongType(typ, c.rtype)
		}
		v, n := consumeVarint(b)
		if n < 0 {
			return 0, parseError(n)
		}
		switch c.kind {
		case reflect.Bool:
			rvalue.SetBool(decodeBool(v))
		case reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uint:
			rvalue.SetUint(v) // truncated to the size of the field, as protobuf does.
		default:
			rvalue.SetInt(int64(v))
		}
		return n, nil
	case reflect.Float32:
		if typ != typeFixed32 {
			return 0, wrongType(typ, c.rtype)
		}
		v, n := consumeFixed32(b)
		if n < 0 {
			return 0, parseError(n)
		}
		rvalue.SetFloat(float64(math.Float32frombits(v)))
		return n, nil
	case reflect.Float64:
		if typ != typeFixed64 {
			return 0, wrongType(typ, c.rtype)
		}
		v, n := consumeFixed64(b)
		if n < 0 {
			return 0, parseError(n)
		}
		rvalue.SetFloat(math.Float64frombits(v))
		return n, nil
	case reflect.String:
		if typ != typeBytes {
			return 0, wrongType(typ, c.rtype)
		}
		v, n := consumeBytes(b)
		if n < 0 {
			return 0, parseError(n)
		}
		rvalue.SetString(string(v))
		return n, nil
	case reflect.Slice:
		return c.decodeSlice(rvalue, typ, b, depth)
	case reflect.Array:
		if typ != typeBytes {
			return 0, wrongType(typ, c.rtype)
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
		if typ != typeBytes {
			return 0, wrongType(typ, c.rtype)
		}
		v, n := consumeBytes(b)
		if n < 0 {
			return 0, parseError(n)
		}
		key := reflect.New(c.rtype.Key()).Elem()
		val := reflect.New(c.rtype.Elem()).Elem()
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
			rvalue.Set(reflect.MakeMap(c.rtype))
		}
		rvalue.SetMapIndex(key, val)
		return n, nil
	case reflect.Pointer:
		if rvalue.IsNil() {
			rvalue.Set(reflect.New(c.rtype.Elem()))
		}
		return c.elem.decode(rvalue.Elem(), typ, b, depth)
	case reflect.Interface:
		if rvalue.IsNil() || rvalue.Elem().Kind() != reflect.Pointer || rvalue.Elem().IsNil() {
			return 0, fmt.Errorf("cannot decode into %s without a pointer in it to decode into", c.rtype)
		}
		elem := rvalue.Elem()
		return codecOf(elem.Type()).decode(elem, typ, b, depth)
	case reflect.Struct:
		if typ != typeBytes {
			return 0, wrongType(typ, c.rtype)
		}
		v, n := consumeBytes(b)
		if n < 0 {
			return 0, parseError(n)
		}
		return n, c.decodeFields(v, rvalue, depth-1)
	}
	return 0, fmt.Errorf("unsupported type %s", c.rtype)
}

// decodeSlice decodes a bytes field into a []byte, or appends an element of
// a repeated field, or all the elements of a packed one, to rvalue.
func (c *codec) decodeSlice(rvalue reflect.Value, typ wireType, b []byte, depth int) (int, error) {
	switch c.elem.kind {
	case reflect.Uint8:
		if typ != typeBytes {
			return 0, wrongType(typ, c.rtype)
		}
		v, n := consumeBytes(b)
		if n < 0 {
			return 0, parseError(n)
		}
		rvalue.SetBytes(bytes.Clone(v))
		return n, nil
	case reflect.Slice, reflect.Map:
		if c.elem.kind == reflect.Map || c.elem.rtype.Elem().Kind() != reflect.Uint8 {
			return 0, fmt.Errorf("unsupported type %s", c.rtype)
		}
	}
	if typ == typeBytes && c.packable {
		v, n := consumeBytes(b)
		if n < 0 {
			return 0, parseError(n)
		}
		for len(v) > 0 {
			m, err := c.decodeElem(rvalue, c.packed, v, depth)
			if err != nil {
				return 0, err
			}
			v = v[m:]
		}
		return n, nil
	}
	return c.decodeElem(rvalue, typ, b, depth)
}

// decodeElem decodes an element onto the end of a slice, which is left as it
// was if the element cannot be decoded.
func (c *codec) decodeElem(rvalue reflect.Value, typ wireType, b []byte, depth int) (int, error) {
	i := rvalue.Len()
	wasNil := rvalue.IsNil()
	var grown reflect.Value // the slice as it was, before it was grown.
	if i == rvalue.Cap() {
		if !wasNil {
			grown = reflect.New(c.rtype).Elem()
			grown.Set(rvalue)
		}
		rvalue.Grow(1)
	}
	rvalue.SetLen(i + 1)
	elem := rvalue.Index(i)
	elem.SetZero() // as it would be appended, rather than what the capacity held.
	n, err := c.elem.decode(elem, typ, b, depth)
	if err != nil {
		elem.SetZero()
		switch {
		case wasNil:
			rvalue.SetZero()
		case grown.IsValid():
			rvalue.Set(grown)
		default:
			rvalue.SetLen(i)
		}
		return 0, err
	}
	return n, nil
}
