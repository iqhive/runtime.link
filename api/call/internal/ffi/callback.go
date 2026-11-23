//go:build (linux && (amd64 || arm64)) || (darwin && (amd64 || arm64)) || (windows && amd64)

package ffi

import (
	"errors"
	"fmt"
	"reflect"
	"unsafe"

	"github.com/iqhive/runtime.link/api/call/internal/cgo/dyncall"
	"github.com/iqhive/runtime.link/api/call/internal/cpu"
	"github.com/iqhive/runtime.link/api/xray"
)

func sigRune(t reflect.Type) rune {
	switch t.Kind() {
	case reflect.Bool:
		return dyncall.Bool
	case reflect.Int8:
		return dyncall.Char
	case reflect.Uint8:
		return dyncall.UnsignedChar
	case reflect.Int16:
		return dyncall.Short
	case reflect.Uint16:
		return dyncall.UnsignedShort
	case reflect.Int32:
		return dyncall.Int
	case reflect.Uint32:
		return dyncall.Uint
	case reflect.Int, reflect.Int64:
		return dyncall.LongLong
	case reflect.Uint, reflect.Uint64:
		return dyncall.UnsignedLongLong
	case reflect.Float32:
		return dyncall.Float
	case reflect.Float64:
		return dyncall.Double
	case reflect.String:
		return dyncall.String
	case reflect.Pointer, reflect.UnsafePointer:
		return dyncall.Pointer
	default:
		panic("unsupported callback argument type " + t.String())
	}
}

func newSignature(ftype reflect.Type) dyncall.Signature {
	var sig dyncall.Signature
	for i := 0; i < ftype.NumIn(); i++ {
		sig.Args = append(sig.Args, sigRune(ftype.In(i)))
	}
	sig.Returns = dyncall.Void
	if ftype.NumOut() >= 1 {
		sig.Returns = sigRune(ftype.Out(0))
	}
	return sig
}

// callable reports whether [newSignature] can represent a Go function, and whether
// foreign code can make use of its result: nothing can keep a Go string alive for it.
func callable(ftype reflect.Type) bool {
	if ftype.IsVariadic() || ftype.NumOut() > 1 {
		return false
	}
	types := make([]reflect.Type, 0, ftype.NumIn()+ftype.NumOut())
	for i := 0; i < ftype.NumIn(); i++ {
		types = append(types, ftype.In(i))
	}
	for i := 0; i < ftype.NumOut(); i++ {
		if ftype.Out(i).Kind() == reflect.String {
			return false
		}
		types = append(types, ftype.Out(i))
	}
	for _, t := range types {
		switch t.Kind() {
		case reflect.Bool, reflect.String, reflect.Pointer, reflect.UnsafePointer, reflect.Float32, reflect.Float64,
			reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		default:
			return false
		}
	}
	return true
}

// pointerRule reports whether a rule describes a pointer rather than a
// value. A '*' with a comparison is an assertion about what is pointed to.
func pointerRule(rule Type) bool {
	switch rule.Free {
	case '$', '&', '*', '~', '+':
		return true
	}
	return rule.Hash || (rule.Test.Indirect > 0 && !rule.Test.Equality.Check)
}

// callbackAssertion reports whether a rule promises a runtime check. Foreign
// code calls a callback directly, so the call that passed it cannot make one.
func callbackAssertion(rule Type) bool {
	test := rule.Test
	return test.Capacity || test.Lifetime.Check || test.Overlaps.Check ||
		test.Equality.Check || test.MoreThan.Check || test.LessThan.Check
}

// callbackTypeMatches checks the representation that foreign code and Go use
// for one value. Signed and unsigned integers of one width are interchangeable,
// as C's ABI passes them alike; width and floating-point register class are not.
func callbackTypeMatches(from reflect.Type, into Type) error {
	if callbackAssertion(into) {
		return fmt.Errorf("the assertion on '%s' cannot be checked in a callback", into.Name)
	}
	if into.Name == "func" {
		switch from.Kind() {
		case reflect.Func, reflect.Pointer, reflect.UnsafePointer, reflect.Uintptr:
			return nil
		}
		return fmt.Errorf("go type %s doesn't match a C function pointer", from)
	}
	if pointerRule(into) {
		switch from.Kind() {
		case reflect.String:
			if into.Name == "char" || into.Name == "void" {
				return nil
			}
		case reflect.Func:
			if into.Name == "void" {
				return nil
			}
		case reflect.Pointer, reflect.UnsafePointer, reflect.Uintptr:
			return nil
		}
		return fmt.Errorf("go type %s doesn't match the C pointer '%s'", from, into.Name)
	}
	if from.Kind() == reflect.Func || from.Kind() == reflect.String {
		return fmt.Errorf("go type %s doesn't match the non-pointer C type '%s'", from, into.Name)
	}
	kind := Kind(into.Name)
	if kind == reflect.Invalid || kind == reflect.Array || kind == reflect.Struct || Sizeof(into.Name) != from.Size() {
		return fmt.Errorf("go type %s doesn't match the C type '%s'", from, into.Name)
	}
	if isFloat(from.Kind()) != isFloat(kind) {
		return fmt.Errorf("go type %s doesn't match the C type '%s'", from, into.Name)
	}
	return nil
}

func callbackSignatureMatches(from reflect.Type, into Type) error {
	if _, variadic := VariadicFrom(into); variadic {
		return fmt.Errorf("unsupported variadic foreign callback %s", from)
	}
	if from.NumIn() != len(into.Args) {
		return fmt.Errorf("%s doesn't match a C function with %d parameters", from, len(into.Args))
	}
	for i, arg := range into.Args {
		if err := callbackTypeMatches(from.In(i), arg); err != nil {
			return err
		}
	}
	void := into.Func == nil || (into.Func.Name == "void" && !pointerRule(*into.Func))
	if void != (from.NumOut() == 0) {
		return fmt.Errorf("%s doesn't match the result of the C function", from)
	}
	if void {
		return nil
	}
	return callbackTypeMatches(from.Out(0), *into.Func)
}

// callback is a lazy way to convert a Go function into an ABI-compatible one. It is slow and unsafe.
// A more performant callback could be written that uses unsafe cpu.Registers to pass arguments and fetch
// the return value on supported Go runtimes.
//
// Each conversion allocates the C function that foreign code calls, along with
// a handle that keeps the Go function reachable from it. They belong to the call
// that the Go function is an argument of, so the conversion returns how to free
// them once that call has returned. A function passed as '$' or '~' is the
// exception: foreign code may keep it, so nothing ever frees it.
func callback(from reflect.Type, into Type) (func(cpu.Register) (cpu.Register, func()), error) {
	if into.Name != "func" {
		return nil, xray.New(errors.New("Go function can only be passed as a function type, not a " + into.Name))
	}
	if !callable(from) {
		return nil, xray.New(errors.New("unsupported callback type " + from.String()))
	}
	if err := callbackSignatureMatches(from, into); err != nil {
		return nil, xray.New(err)
	}
	signature := newSignature(from)
	retained := into.Free == '$' || into.Free == '~'
	return func(reg cpu.Register) (cpu.Register, func()) {
		ptr := reg.UnsafePointer()
		function := reflect.NewAt(from, unsafe.Pointer(&ptr)).Elem()
		if function.IsNil() {
			reg.SetUnsafePointer(nil)
			return reg, nil
		}
		compatible := dyncall.NewCallback(signature, func(cb *dyncall.Callback, args *dyncall.Args, result unsafe.Pointer) rune {
			var values = make([]reflect.Value, len(signature.Args))
			for i := range values {
				values[i] = reflect.New(function.Type().In(i)).Elem()
			}
			for i := 0; i < len(signature.Args); i++ {
				switch signature.Args[i] {
				case dyncall.Bool:
					switch args.Bool() {
					case 0:
						values[i].SetBool(false)
					default:
						values[i].SetBool(true)
					}
				case dyncall.Char:
					values[i].SetInt(int64(args.Char()))
				case dyncall.UnsignedChar:
					values[i].SetUint(uint64(args.UnsignedChar()))
				case dyncall.Short:
					values[i].SetInt(int64(args.Short()))
				case dyncall.UnsignedShort:
					values[i].SetUint(uint64(args.UnsignedShort()))
				case dyncall.Int:
					values[i].SetInt(int64(args.Int()))
				case dyncall.Uint:
					values[i].SetUint(uint64(args.UnsignedInt()))
				case dyncall.Long:
					values[i].SetInt(int64(args.Long()))
				case dyncall.UnsignedLong:
					values[i].SetUint(uint64(args.UnsignedLong()))
				case dyncall.LongLong:
					values[i].SetInt(int64(args.LongLong()))
				case dyncall.UnsignedLongLong:
					values[i].SetUint(uint64(args.UnsignedLongLong()))
				case dyncall.Float:
					values[i].SetFloat(float64(args.Float()))
				case dyncall.Double:
					values[i].SetFloat(float64(args.Double()))
				case dyncall.String:
					switch values[i].Kind() {
					case reflect.String:
						values[i].SetString(dyncall.GoString(unsafe.Pointer(args.Pointer())))
					default:
						panic("unsupported type " + values[i].Type().String())
					}
				case dyncall.Pointer:
					switch values[i].Kind() {
					case reflect.UnsafePointer:
						values[i].SetPointer(unsafe.Pointer(args.Pointer()))
					default:
						values[i].Set(reflect.NewAt(from.In(i).Elem(), unsafe.Pointer(args.Pointer())).Convert(from.In(i)))
					}
				default:
					panic("unsupported type " + string(signature.Args[i]))
				}
			}
			results := function.Call(values)
			switch signature.Returns {
			case dyncall.Void:
			case dyncall.Bool:
				var b c_bool
				if results[0].Bool() {
					b = 1
				}
				*(*c_bool)(result) = b
			case dyncall.Char:
				*(*c_char)(result) = c_char(results[0].Int())
			case dyncall.UnsignedChar:
				*(*c_unsigned_char)(result) = c_unsigned_char(results[0].Uint())
			case dyncall.Short:
				*(*c_short)(result) = c_short(results[0].Int())
			case dyncall.UnsignedShort:
				*(*c_unsigned_short)(result) = c_unsigned_short(results[0].Uint())
			case dyncall.Int:
				*(*c_int)(result) = c_int(results[0].Int())
			case dyncall.Uint:
				*(*c_unsigned_int)(result) = c_unsigned_int(results[0].Uint())
			case dyncall.Long:
				*(*c_long)(result) = c_long(results[0].Int())
			case dyncall.UnsignedLong:
				*(*c_unsigned_long)(result) = c_unsigned_long(results[0].Uint())
			case dyncall.LongLong:
				*(*c_longlong)(result) = c_longlong(results[0].Int())
			case dyncall.UnsignedLongLong:
				*(*c_unsigned_longlong)(result) = c_unsigned_longlong(results[0].Uint())
			case dyncall.Float:
				*(*c_float)(result) = c_float(results[0].Float())
			case dyncall.Double:
				*(*c_double)(result) = c_double(results[0].Float())
			case dyncall.Pointer:
				*(*unsafe.Pointer)(result) = results[0].UnsafePointer()
			default:
				panic("unsupported type " + results[0].Type().String())
			}
			return signature.Returns
		})
		reg.SetUnsafePointer(unsafe.Pointer(compatible))
		if retained || compatible == nil {
			return reg, nil
		}
		return reg, compatible.Free
	}, nil
}
