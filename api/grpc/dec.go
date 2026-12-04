package grpc

import (
	"errors"
	"fmt"
	"io"
	"reflect"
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
	c := codecOf(rvalue.Type())
	if c.err != nil {
		return nil, c.err
	}
	b, err := c.appendFields(make([]byte, 0, c.hint()), rvalue, 0)
	if err != nil {
		return nil, err
	}
	c.sized(len(b))
	if len(b) == 0 {
		return nil, nil
	}
	return b, nil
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
	if err := codecOf(rvalue.Type()).decodeFields(data, rvalue, DefaultRecursionLimit); err != nil {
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

// decodeValue decodes the value of a field with wire type typ from the start
// of b into rvalue, returning the number of bytes it consumed.
func decodeValue(rvalue reflect.Value, typ wireType, b []byte, depth int) (int, error) {
	return codecOf(rvalue.Type()).decode(rvalue, typ, b, depth)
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
