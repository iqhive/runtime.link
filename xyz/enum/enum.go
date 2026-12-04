package enum

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// info records what is known about a registered enum type: the set of valid
// values (for membership tests) and the JSON-encoded values in declaration
// order (for [ValuesJSON]).
type info struct {
	valid map[any]struct{}
	json  []json.RawMessage
}

// Kind is the set of types an enum can be: a named string type, whose values
// are their names, or a named integer type, whose values are numbers.
type Kind interface {
	~string | ~int | ~int8 | ~int16 | ~int32 | ~int64 | ~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64
}

// key returns the comparable identity of an enum value, independent of its
// named type, or false if the value is not of an enum [Kind].
func key(rvalue reflect.Value) (any, bool) {
	switch rvalue.Kind() {
	case reflect.String:
		return rvalue.String(), true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return rvalue.Int(), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return rvalue.Uint(), true
	default:
		return nil, false
	}
}

// registry maps each registered enum's [reflect.Type] to its [info]. It is
// written only by [Register] (which runs during package initialisation) and
// read by [Validate] and [ValuesJSON].
var registry sync.Map // map[reflect.Type]info

// Register returns an accessor struct of type Cases, with each field set to
// the value it names. Cases must be a struct whose fields are all of the enum
// type T. Store the result in a package-level variable and use its fields as
// the enum's values.
//
// When T is a named string type, each value is its field name (or json tag).
//
//	type Animal string
//	var Animals = enum.Register[Animal, struct {
//		Dog Animal
//		Cat Animal
//	}]()
//
//	// Animals.Dog == Animal("Dog")
//
// When T is a named integer type, each value is the number in its wire tag,
// or else its position, counting from zero, so that enums with the numbers of
// protobuf enums, which need not be consecutive, can be registered.
//
//	type Status int32
//	var Statuses = enum.Register[Status, struct {
//		Unknown Status
//		Active  Status `wire:"31"`
//	}]()
//
//	// Statuses.Unknown == Status(0), Statuses.Active == Status(31)
//
// Register also records the values of T so that [Validate] can report whether an
// arbitrary value of type T is one of them and [ValuesJSON] can list them.
// Register panics if two values are the same, or if a wire tag is not a number
// that T can hold.
func Register[T Kind, Cases any]() Cases {
	var values Cases
	rvalue := reflect.ValueOf(&values).Elem()
	rtype := rvalue.Type()
	entry := info{
		valid: make(map[any]struct{}, rtype.NumField()),
		json:  make([]json.RawMessage, 0, rtype.NumField()),
	}
	for i := 0; i < rtype.NumField(); i++ {
		field := rtype.Field(i)
		value := rvalue.Field(i)
		switch value.Kind() {
		case reflect.String:
			name, ok := field.Tag.Lookup("json")
			if !ok {
				name = field.Name
			}
			value.SetString(name)
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			n := int64(i)
			if tag, ok := lookupWire(field.Tag); ok {
				var err error
				if n, err = strconv.ParseInt(tag, 10, 64); err != nil || value.OverflowInt(n) {
					panic(fmt.Sprintf("enum.Register: %s.%s has an invalid wire tag %q", rtype, field.Name, tag))
				}
			}
			value.SetInt(n)
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			n := uint64(i)
			if tag, ok := lookupWire(field.Tag); ok {
				var err error
				if n, err = strconv.ParseUint(tag, 10, 64); err != nil || value.OverflowUint(n) {
					panic(fmt.Sprintf("enum.Register: %s.%s has an invalid wire tag %q", rtype, field.Name, tag))
				}
			}
			value.SetUint(n)
		}
		k, _ := key(value)
		if _, ok := entry.valid[k]; ok {
			panic(fmt.Sprintf("enum.Register: %s.%s repeats the value %v", rtype, field.Name, k))
		}
		entry.valid[k] = struct{}{}
		if b, err := json.Marshal(value.Interface()); err == nil {
			entry.json = append(entry.json, b)
		}
	}
	registry.Store(reflect.TypeFor[T](), entry)
	return values
}

// Is reports whether val is a value of a registered enum type. Because enum
// types are plain named string or integer types with no methods, this registry
// lookup is the only way to distinguish an enum from an ordinary string or
// number at runtime.
//
// A value of a type that was never passed to [Register] reports false.
func Is(val any) bool {
	rvalue := reflect.ValueOf(val)
	if _, ok := key(rvalue); !ok {
		return false
	}
	_, ok := registry.Load(rvalue.Type())
	return ok
}

// Validate reports an error if val is not one of the known values of its enum
// type, as recorded by [Register]. It returns nil only when val's type has been
// registered and val is one of that type's values; an unregistered type is
// itself an error, since there is no known value set to validate it against.
func Validate(val any) error {
	rvalue := reflect.ValueOf(val)
	k, ok := key(rvalue)
	if !ok {
		return fmt.Errorf("%T is not a registered enum", val)
	}
	entry, ok := registry.Load(rvalue.Type())
	if !ok {
		return fmt.Errorf("%s is not a registered enum", rvalue.Type().String())
	}
	if _, ok := entry.(info).valid[k]; ok {
		return nil
	}
	if rvalue.Kind() == reflect.String {
		return fmt.Errorf("%s: %q is not a valid value", rvalue.Type().String(), rvalue.String())
	}
	return fmt.Errorf("%s: %v is not a valid value", rvalue.Type().String(), k)
}

// ValuesJSON returns every value of val's enum type, JSON-encoded (names for
// string enums, numbers for integer enums), in declaration order, as recorded
// by [Register]. It returns nil if val's type was never registered. Callers
// may modify the result.
func ValuesJSON(val any) []json.RawMessage {
	rvalue := reflect.ValueOf(val)
	if _, ok := key(rvalue); !ok {
		return nil
	}
	entry, ok := registry.Load(rvalue.Type())
	if !ok {
		return nil
	}
	names := entry.(info).json
	values := make([]json.RawMessage, len(names))
	for i, name := range names {
		values[i] = slices.Clone(name)
	}
	return values
}

// lookupWire returns the value of the wire key of tag, reading it straight
// from the start of the tag when it is the first key, as it is by convention,
// before falling back to [reflect.StructTag.Lookup].
func lookupWire(tag reflect.StructTag) (string, bool) {
	const prefix = `wire:"`
	if s := string(tag); strings.HasPrefix(s, prefix) {
		if end := strings.IndexByte(s[len(prefix):], '"'); end >= 0 {
			if value := s[len(prefix) : len(prefix)+end]; !strings.Contains(value, `\`) {
				return value, true
			}
		}
	}
	return tag.Lookup("wire")
}
