// Package grpc provides a gRPC transport for runtime.link API structures, along
// with the Protocol Buffers encoding it uses, so that a runtime.link API can be
// called by, and can call, gRPC services generated from .proto files.
//
// Each function with a grpc tag is a unary gRPC method of the service named by
// the grpc tag of the API's [api.Specification] (by default, the name of the
// structure). Nested structures may name their own service.
//
//	type Voicemail struct {
//		api.Specification `grpc:"voicemailproto.VoicemailRPC"`
//
//		FindVoicemail func(context.Context, VoicemailRequest) (VoicemailSubscriber, error) `grpc:"FindVoicemail"`
//		Lookup        func(context.Context, SPID, ID) (Subscriber, error)                   `grpc:"GetSubscriber(SPID=1,ID=2)"`
//	}
//
// The grpc tag of a function is the name of its method, optionally followed by
// a parenthesised list with an entry for each argument, in order:
//
//	NAME=N or N   the argument is the field numbered N of the request message.
//	...           the argument takes its default field number.
//
// By default, the fields of a struct argument (or a pointer to one) make up
// the request message, numbered by their wire tags (see [Encoder]), and each
// other argument is a field numbered from 1 upwards, in order. The results of
// the function make up the response message in the same way, so a function
// that takes and returns a single struct has that struct as its request and
// response messages. A function without results responds with an empty
// message. The linker could use [api.Function.Args] for named request fields
// when the API implements [api.WithSource].
//
// Errors returned by a function are answered with a gRPC status: an error can
// choose its code with a StatusGRPC() int method, or by matching an
// [api.Scenario] with a grpc tag (a code number, or a name like NOT_FOUND),
// otherwise the code is derived from its HTTP status (see [Code.StatusHTTP]).
// An error with a StatusDetailsGRPC() []byte method is also sent with the
// serialized google.rpc.Status it returns, as other gRPC implementations send
// their error details. Calls that fail return a [*Status], with those details.
//
// Only unary methods are supported, functions that send or receive channels
// or iterators cannot yet be served or called over gRPC.
package grpc

import (
	"cmp"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/iqhive/runtime.link/api"
)

// slot is where a field of a request or response message is found amongst
// the arguments or results of a function.
type slot struct {
	num   wireNumber
	value int   // index of the argument or result.
	index []int // index of the field within a struct value, nil for the value itself.
}

// message is the layout of a request or response message.
type message struct {
	types []reflect.Type
	slots []slot // sorted by field number.
}

// override is the field number given to an argument by a grpc tag, zero
// to keep the default.
type override wireNumber

func newMessage(types []reflect.Type, overrides []override) (message, error) {
	if len(overrides) > len(types) {
		return message{}, fmt.Errorf("%d field numbers given for %d arguments", len(overrides), len(types))
	}
	m := message{types: types}
	next := wireNumber(1)
	for i, rtype := range types {
		switch rtype.Kind() {
		case reflect.Chan, reflect.Func, reflect.UnsafePointer:
			return message{}, fmt.Errorf("%s values are not supported (only unary methods are)", rtype)
		}
		if i < len(overrides) && overrides[i] != 0 {
			m.slots = append(m.slots, slot{num: wireNumber(overrides[i]), value: i})
			continue
		}
		if structure := structOf(rtype); structure != nil {
			fields, err := fieldsOf(structure)
			if err != nil {
				return message{}, err
			}
			for _, field := range fields {
				if !structure.FieldByIndex(field.index).IsExported() { // never sent, see [Encoder].
					continue
				}
				m.slots = append(m.slots, slot{num: field.num, value: i, index: field.index})
			}
			continue
		}
		m.slots = append(m.slots, slot{num: next, value: i})
		next++
	}
	slices.SortStableFunc(m.slots, func(a, b slot) int { return cmp.Compare(a.num, b.num) })
	for i := 1; i < len(m.slots); i++ {
		if m.slots[i].num == m.slots[i-1].num {
			return message{}, fmt.Errorf("duplicate field number %d", m.slots[i].num)
		}
	}
	return m, nil
}

// structOf returns the struct type of a struct or a pointer to a struct,
// whose fields are part of the message rather than a field of it.
func structOf(rtype reflect.Type) reflect.Type {
	if rtype.Kind() == reflect.Pointer {
		rtype = rtype.Elem()
	}
	if rtype.Kind() == reflect.Struct {
		return rtype
	}
	return nil
}

// zero returns new values for each part of the message, with pointers to
// structs allocated, ready to be decoded into.
func (m message) zero() []reflect.Value {
	values := make([]reflect.Value, len(m.types))
	for i, rtype := range m.types {
		values[i] = reflect.New(rtype).Elem()
		if rtype.Kind() == reflect.Pointer && rtype.Elem().Kind() == reflect.Struct {
			values[i].Set(reflect.New(rtype.Elem()))
		}
	}
	return values
}

// field returns the value of the slot, invalid if it is a field of a nil
// pointer to a struct.
func (s slot) field(values []reflect.Value) reflect.Value {
	value := values[s.value]
	if s.index == nil {
		return value
	}
	if value.Kind() == reflect.Pointer {
		if value.IsNil() {
			return reflect.Value{}
		}
		value = value.Elem()
	}
	return value.FieldByIndex(s.index)
}

func (m message) encode(values []reflect.Value) ([]byte, error) {
	b := make([]byte, 0, 64)
	for _, slot := range m.slots {
		value := slot.field(values)
		if !value.IsValid() {
			continue
		}
		var err error
		if b, err = codecOf(value.Type()).append(b, slot.num, value, 0); err != nil {
			return nil, err
		}
	}
	return b, nil
}

func (m message) decode(data []byte, values []reflect.Value) error {
	return decodeMessage(data, DefaultRecursionLimit, func(num wireNumber) (reflect.Value, bool) {
		i, ok := slices.BinarySearchFunc(m.slots, num, func(s slot, n wireNumber) int {
			return cmp.Compare(s.num, n)
		})
		if !ok {
			return reflect.Value{}, false
		}
		value := m.slots[i].field(values)
		return value, value.IsValid() && value.CanSet()
	})
}

// method is a function of the API, as a gRPC method.
type method struct {
	fn       api.Function
	path     string // of the form /package.Service/Method
	request  message
	response message
}

// methodsOf returns the gRPC methods of the functions with grpc tags.
func methodsOf(structure api.Structure) ([]method, error) {
	var methods []method
	var walk func(structure api.Structure, service string) error
	walk = func(structure api.Structure, service string) error {
		if name := structure.Tags.Get("grpc"); name != "" {
			service = name
		}
		for _, fn := range structure.Functions {
			tag, ok := fn.Tags.Lookup("grpc")
			if !ok || tag == "-" {
				continue
			}
			m, err := methodOf(fn, service, tag)
			if err != nil {
				return fmt.Errorf("grpc: %s: %w", fn.Name, err)
			}
			methods = append(methods, m)
		}
		for _, name := range slices.Sorted(maps.Keys(structure.Namespace)) {
			if err := walk(structure.Namespace[name], service); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(structure, structure.Name); err != nil {
		return nil, err
	}
	return methods, nil
}

func methodOf(fn api.Function, service, tag string) (method, error) {
	name, overrides, err := parseTag(tag)
	if err != nil {
		return method{}, err
	}
	if name == "" {
		name = fn.Name
	}
	args := make([]reflect.Type, fn.NumIn())
	for i := range args {
		args[i] = fn.In(i)
	}
	results := make([]reflect.Type, fn.NumOut())
	for i := range results {
		results[i] = fn.Type.Out(i)
	}
	request, err := newMessage(args, overrides)
	if err != nil {
		return method{}, fmt.Errorf("request: %w", err)
	}
	response, err := newMessage(results, nil)
	if err != nil {
		return method{}, fmt.Errorf("response: %w", err)
	}
	return method{
		fn:       fn,
		path:     "/" + service + "/" + name,
		request:  request,
		response: response,
	}, nil
}

// parseTag parses a grpc tag of the form Name(SPID=1,2,...).
func parseTag(tag string) (string, []override, error) {
	name, list, ok := strings.Cut(strings.TrimSpace(tag), "(")
	name = strings.TrimSpace(name)
	if !ok {
		return name, nil, nil
	}
	list, ok = strings.CutSuffix(strings.TrimSpace(list), ")")
	if !ok {
		return "", nil, fmt.Errorf("invalid grpc tag %q, missing a closing parenthesis", tag)
	}
	if strings.TrimSpace(list) == "" {
		return name, nil, nil
	}
	var overrides []override
	for _, entry := range strings.Split(list, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "..." {
			overrides = append(overrides, 0)
			continue
		}
		if _, number, ok := strings.Cut(entry, "="); ok {
			entry = number
		}
		num, err := parseWireNumber(entry)
		if err != nil {
			return "", nil, fmt.Errorf("invalid grpc tag %q: %w", tag, err)
		}
		overrides = append(overrides, override(num))
	}
	return name, overrides, nil
}
