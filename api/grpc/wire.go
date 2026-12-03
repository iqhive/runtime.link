package grpc

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// wireField is a struct field (possibly promoted from an embedded struct)
// together with the protobuf field number it is encoded as.
type wireField struct {
	num   wireNumber
	index []int
}

type wireFields struct {
	fields []wireField
	err    error
}

var wireCache sync.Map // map[reflect.Type]wireFields

// fieldsOf returns the fields of the struct type t in the order they should be
// encoded, along with their field numbers.
//
// If any field of t (or of a struct embedded in t without a wire tag) has a
// `wire:"N"` tag, then only tagged fields are encoded, each with field number N,
// and untagged embedded structs have their fields promoted. A `wire:"-"` tag
// always excludes the field. Otherwise, fields are numbered by their position
// in the struct, starting at 1.
func fieldsOf(t reflect.Type) ([]wireField, error) {
	if cached, ok := wireCache.Load(t); ok {
		wf := cached.(wireFields)
		return wf.fields, wf.err
	}
	var wf wireFields
	if hasWireTags(t) {
		wf.fields, wf.err = taggedFields(t, nil, nil)
		if wf.err == nil {
			slices.SortStableFunc(wf.fields, func(a, b wireField) int { return int(a.num - b.num) })
			for i := 1; i < len(wf.fields); i++ {
				if wf.fields[i].num == wf.fields[i-1].num {
					wf.err = fmt.Errorf("grpc: %s: duplicate wire number %d", t, wf.fields[i].num)
					break
				}
			}
		}
	} else {
		for i := range t.NumField() {
			if v, _ := lookupWire(t.Field(i).Tag); v == "-" {
				continue
			}
			wf.fields = append(wf.fields, wireField{num: wireNumber(i) + 1, index: []int{i}})
		}
	}
	if wf.err != nil {
		wf.fields = nil
	}
	actual, _ := wireCache.LoadOrStore(t, wf)
	wf = actual.(wireFields)
	return wf.fields, wf.err
}

// hasWireTags reports whether t, or any untagged struct embedded within it,
// has a field with a wire number tag.
func hasWireTags(t reflect.Type) bool {
	for i := range t.NumField() {
		field := t.Field(i)
		tag, ok := lookupWire(field.Tag)
		if ok && tag != "-" {
			return true
		}
		if !ok && field.Anonymous && field.Type.Kind() == reflect.Struct && hasWireTags(field.Type) {
			return true
		}
	}
	return false
}

func taggedFields(t reflect.Type, index []int, fields []wireField) ([]wireField, error) {
	for i := range t.NumField() {
		field := t.Field(i)
		tag, ok := lookupWire(field.Tag)
		if !ok {
			if field.Anonymous && field.Type.Kind() == reflect.Struct {
				var err error
				fields, err = taggedFields(field.Type, append(slices.Clip(index), i), fields)
				if err != nil {
					return nil, err
				}
			}
			continue
		}
		if tag == "-" {
			continue
		}
		num, err := parseWireNumber(tag)
		if err != nil {
			return nil, fmt.Errorf("grpc: %s.%s: %w", t, field.Name, err)
		}
		fields = append(fields, wireField{num: num, index: append(slices.Clip(index), i)})
	}
	return fields, nil
}

func parseWireNumber(tag string) (wireNumber, error) {
	tag, _, _ = strings.Cut(tag, ",") // leave room for future options.
	n, err := strconv.ParseInt(strings.TrimSpace(tag), 10, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid wire tag %q", tag)
	}
	num := wireNumber(n)
	if !num.IsValid() {
		return 0, fmt.Errorf("wire number %d out of range [%d, %d]", num, MinValidNumber, MaxValidNumber)
	}
	if num >= FirstReservedNumber && num <= LastReservedNumber {
		return 0, fmt.Errorf("wire number %d is reserved for the protobuf implementation", num)
	}
	return num, nil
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
