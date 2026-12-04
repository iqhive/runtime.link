package grpc

import (
	"io"
	"reflect"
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

func NewEncoder(w io.Writer) *Encoder {
	return &Encoder{w: w}
}

// Encode writes v as field 1, in a single write, or nothing if it cannot be
// encoded.
func (e *Encoder) Encode(v any) error {
	rvalue := reflect.ValueOf(v)
	c := codecOf(rvalue.Type())
	b, err := c.append(make([]byte, 0, c.hint()), 1, rvalue)
	if err != nil {
		return err
	}
	c.sized(len(b))
	if len(b) == 0 {
		return nil
	}
	_, err = e.w.Write(b)
	return err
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
