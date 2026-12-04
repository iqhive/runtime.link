package grpc

import (
	"errors"
	"io"
	"reflect"
)

// Encoder for the GRPC Protocol Buffers format.
//
// Switch types (see github.com/iqhive/runtime.link/xyz.Switch) are encoded as enums, with the
// number of their case: its wire tag, or else its position.
//
// Struct fields are numbered by their position in the struct, starting at 1,
// unless the struct uses `wire:"N"` tags, in which case each tagged field is
// encoded with field number N and untagged fields are omitted (untagged
// embedded structs have their fields promoted). `wire:"-"` omits a field.
// Unexported fields are never encoded, but still count when fields are
// numbered by their position.
type Encoder struct {
	w io.Writer
}

func NewEncoder(w io.Writer) *Encoder {
	return &Encoder{w: w}
}

// maxDepth is how many values deep a value may nest. It keeps the recursion on
// a value that points back at itself off the end of the stack, which no caller
// could recover from.
const maxDepth = 10000

var (
	errUnsupported = errors.New("unsupported type")
	errTooDeep     = errors.New("exceeded max depth")
	errNilElement  = errors.New("nil element of a list")
)

// Encode writes v as field 1 of a message, in a single write. A value that
// holds a type with no Protocol Buffers form (a func, chan, complex number or
// uintptr), or that nests more than 10000 values deep as one that points back
// at itself does, is refused with nothing written. So is a slice whose
// elements are slices or maps, other than a slice of bytes: a repeated field
// has no room for where one element ends and the next begins, so they would
// arrive as a single list. And so is a slice with a nil pointer or interface
// for an element, which would arrive shorter, with every later element moved
// up.
func (e *Encoder) Encode(v any) error {
	if v == nil {
		return nil
	}
	rvalue := reflect.ValueOf(v)
	c := codecOf(rvalue.Type())
	b, err := c.append(make([]byte, 0, c.hint()), 1, rvalue, 0)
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

// enumeration is a switch type (see github.com/iqhive/runtime.link/xyz.Switch), which is encoded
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
