package call

import (
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"unsafe"

	"github.com/iqhive/runtime.link/api"
	"github.com/iqhive/runtime.link/api/call/internal/cgo"
	"github.com/iqhive/runtime.link/api/call/internal/cgo/dyncall"
	"github.com/iqhive/runtime.link/api/call/internal/dll"
	"github.com/iqhive/runtime.link/api/call/internal/ffi"
	"github.com/iqhive/runtime.link/api/call/internal/jit"
)

// Options
type Options struct {
	LookupSymbol func(string) (unsafe.Pointer, error)
}

// Make returns a Go function that calls the C function at jump, with the type
// described by tag, which has the format of a link tag without the symbol names.
// An error is returned if the Go function type cannot represent the tag.
func Make[T any](jump unsafe.Pointer, tag string) (T, error) {
	var fn T
	_, stype, err := ffi.ParseTag(" " + tag)
	if err != nil {
		return fn, err
	}
	compiled, err := compile(tag, jump, platform{}, reflect.TypeFor[T](), stype, nil, nil)
	if err != nil {
		return fn, err
	}
	return compiled.Interface().(T), nil
}

// API transport implements [api.Linker].
var API api.Linker[string, Options] = linker{}

type linker struct{}

// errNoCgo is why nothing can be linked by a program that was built without
// cgo, which is what makes every call: saying so when a function is made is
// what keeps it from being found out by the first call, as a panic.
var errNoCgo = errors.New("github.com/iqhive/runtime.link/api/call needs cgo to call C, and this program was built without it (CGO_ENABLED=0)")

func (linker) Link(structure api.Structure, lib string, opts Options) error {
	if !dyncall.Enabled {
		return errNoCgo
	}
	if opts.LookupSymbol != nil {
		link([]lookup{opts.LookupSymbol}, structure, false)
		return nil
	}
	if lib == "" {
		lib = structure.Host.Get("lib")
	}
	tables := openLibraries(lib)
	if len(tables) == 0 {
		return fmt.Errorf("library for %T not available on %s", lib, runtime.GOOS)
	}
	link(tables, structure, true)
	return nil
}

// openLibraries opens what lib names, which is either one library or a list of
// them separated by spaces. The whole of it is tried first, as the path of a
// library may have spaces of its own. A library that cannot be opened is left
// out.
func openLibraries(lib string) []lookup {
	names := strings.Split(lib, " ")
	if len(names) > 1 {
		if table, err := dll.Open(lib); err == nil {
			return []lookup{inTable(table)}
		}
	}
	var tables []lookup
	for _, name := range names {
		table, err := dll.Open(name)
		if err != nil {
			continue
		}
		tables = append(tables, inTable(table))
	}
	return tables
}

// lookup finds the address of a named symbol.
type lookup func(string) (unsafe.Pointer, error)

func inTable(table dll.SymbolTable) lookup {
	return func(name string) (unsafe.Pointer, error) { return dll.Sym(table, name) }
}

// resolve looks up each name in each library and returns the last address that
// is found, as that is the one 840f71d used. 840f71d also forgot an address when
// a later lookup missed, which is why the last address is kept, not the last lookup.
// An address is used even when its lookup also returned an error, as 840f71d did.
func resolve(finds []lookup, names []string) (unsafe.Pointer, string, error) {
	var (
		symbol unsafe.Pointer
		found  string
		last   error
	)
	for _, find := range finds {
		for _, name := range names {
			address, err := find(name)
			last = err
			if address != nil {
				symbol, found = address, name
			}
		}
	}
	switch {
	case symbol != nil:
		return symbol, found, nil
	case last != nil:
		return nil, "", last
	}
	// a lookup that returns neither an address nor an error has not found anything.
	return nil, "", fmt.Errorf("github.com/iqhive/runtime.link/api/call unable to find %s: no such symbol", strings.Join(names, ","))
}

// link makes each function of the structure and of its namespaces. libraries
// is whether find looks in libraries that were opened, rather than in the
// caller's own lookup, which is then the only place that anything is looked for.
func link(find []lookup, structure api.Structure, libraries bool) {
	for _, fn := range structure.Functions {
		fn := fn
		tag := fn.Tags.Get("call")
		if tag == "" {
			// a function without a call tag is for something else to implement. It's left as it
			// is, which when it is nil is what the rest of the module reads as not implemented.
			continue
		}
		names, stype, err := ffi.ParseTag(tag)
		if err != nil {
			fn.MakeError(err)
			continue
		}
		symbol, finalName, err := resolve(find, names)
		if err != nil {
			fn.MakeError(err)
			continue
		}
		compiled, err := compile(finalName, symbol, platform{}, fn.Type, stype, fn.Args, find)
		if err != nil {
			fn.MakeError(err)
			continue
		}
		fn.Make(compiled)
	}
	for _, namespace := range structure.Namespace {
		own := namespace.Host.Get("lib")
		if !libraries || own == "" {
			link(find, namespace, libraries)
			continue
		}
		// a namespace that names libraries is looked for in them as well. They come
		// before the libraries around it, so that as [resolve] keeps the last address
		// that it finds, a symbol that those have is still the one that is used.
		opened := openLibraries(own)
		if len(opened) == 0 {
			link(find, namespace, libraries)
			continue
		}
		link(append(opened, find...), namespace, libraries)
	}
}

func normal(kind reflect.Kind) reflect.Type {
	switch kind {
	case reflect.Int8:
		return reflect.TypeOf(int8(0))
	case reflect.Int16:
		return reflect.TypeOf(int16(0))
	case reflect.Int32:
		return reflect.TypeOf(int32(0))
	case reflect.Int:
		return reflect.TypeOf(int(0))
	case reflect.Int64:
		return reflect.TypeOf(int64(0))
	case reflect.Uint8:
		return reflect.TypeOf(uint8(0))
	case reflect.Uint16:
		return reflect.TypeOf(uint16(0))
	case reflect.Uint32:
		return reflect.TypeOf(uint32(0))
	case reflect.Uint:
		return reflect.TypeOf(uint(0))
	case reflect.Uint64:
		return reflect.TypeOf(uint64(0))
	case reflect.Uintptr:
		return reflect.TypeOf(uintptr(0))
	case reflect.Float32:
		return reflect.TypeOf(float32(0))
	case reflect.Float64:
		return reflect.TypeOf(float64(0))
	case reflect.Complex64:
		return reflect.TypeOf(complex64(0))
	case reflect.Complex128:
		return reflect.TypeOf(complex128(0))
	case reflect.Bool:
		return reflect.TypeOf(false)
	case reflect.String:
		return reflect.TypeOf("")
	case reflect.UnsafePointer:
		return reflect.TypeOf(unsafe.Pointer(nil))
	default:
		return nil
	}
}

// isPointer reports whether a tag's markers make the C type a pointer, as the
// name that follows them only says what is being pointed to. '-' is a macro,
// it says nothing about the type.
func isPointer(rule ffi.Type) bool {
	switch rule.Free {
	case '$', '&', '*', '~', '+':
		return true
	}
	return rule.Hash || (rule.Test.Indirect > 0 && !rule.Test.Equality.Check)
}

func isError(t reflect.Type) bool { return t == reflect.TypeFor[error]() }

// isVoid reports whether a function with the given result returns nothing,
// where 'void' with a marker is a pointer to something unknown.
func isVoid(result *ffi.Type) bool {
	return result == nil || (result.Name == "void" && !isPointer(*result))
}

func compile(name string, symbol unsafe.Pointer, abi jit.ABI, goType reflect.Type, ldType ffi.Type, goNames []string, find []lookup) (reflect.Value, error) {
	plan, err := newPlan(name, abi, goType, ldType, goNames, find)
	if err != nil {
		return reflect.Value{}, err
	}
	return plan.bind(symbol)
}

// foreignFunc returns the conversion from a C function pointer into
// a Go function of type goType, with the C types taken from goType.
func foreignFunc(name string, abi jit.ABI, goType reflect.Type, find []lookup) (func(unsafe.Pointer) reflect.Value, error) {
	ldType, err := foreignFuncType(goType)
	if err != nil {
		return nil, err
	}
	return foreignFuncOf(name, abi, goType, ldType, find)
}

func foreignFuncOf(name string, abi jit.ABI, goType reflect.Type, ldType ffi.Type, find []lookup) (func(unsafe.Pointer) reflect.Value, error) {
	plan, err := newPlan(name, abi, goType, ldType, nil, find)
	if err != nil {
		return nil, err
	}
	return func(symbol unsafe.Pointer) reflect.Value {
		if symbol == nil {
			return reflect.Zero(goType)
		}
		fn, err := plan.bind(symbol)
		if err != nil {
			panic(err)
		}
		return fn
	}, nil
}

// plan is everything about a call that can be worked out from its types, so
// that a signature that cannot work is reported up front, not by its first call.
type plan struct {
	name   string
	abi    jit.ABI // how C functions are called.
	callee jit.ABI // how this one is called, which is abi unless it has variable arguments.
	goType reflect.Type
	ldType ffi.Type

	send    []encoder    // each C parameter, in order.
	before  []check      // assertions on the parameters.
	kind    reflect.Type // what the C function returns, nil for void.
	after   []check      // assertions on the result.
	result  decoder      // nil unless Go wants the value of the result.
	explain *explanation // nil unless the tag names a symbol to call when 'after' fails.

	positional bool // each C parameter has the Go argument in the same position.
}

// frame is the state of a single call.
type frame struct {
	asm    jit.Assembly
	pinner *jit.Pinner
	args   []jit.Value // as passed by Go.
	send   []jit.Value // as passed to C, for the parameters done so far.
	result jit.Value   // as returned by C.
	free   []func()    // resources that end with the call.
	unsent []func()    // releases what C would have owned, for when C isn't called.
}

// encoder returns the value of a C parameter.
type encoder func(*frame) (jit.Value, error)

// decoder converts the value returned by C into the Go result.
type decoder func(*frame, jit.Value) jit.Value

func newPlan(name string, abi jit.ABI, goType reflect.Type, ldType ffi.Type, goNames []string, find []lookup) (*plan, error) {
	if !dyncall.Enabled {
		return nil, errNoCgo
	}
	if !cgo.Types.Known() {
		return nil, fmt.Errorf("github.com/iqhive/runtime.link/api/call has no type table for this program's C library")
	}
	p := &plan{name: name, abi: abi, callee: abi, goType: goType, ldType: ldType}
	if goType.Kind() != reflect.Func {
		return nil, fmt.Errorf("github.com/iqhive/runtime.link/api/call cannot link %s to the non-function type %s", name, goType)
	}
	if ldType.Name != "func" {
		// 840f71d called a symbol of any other type as a function with no parameters or result.
		p.ldType = ffi.Type{Name: "func"}
	}
	if goType.NumOut() > 1 {
		return nil, fmt.Errorf("github.com/iqhive/runtime.link/api/call does not support more than one result, as in %s", goType)
	}
	if first, ok := ffi.VariadicFrom(p.ldType); ok {
		// the platform's own convention is the only one there is, and it's what knows about variable arguments.
		p.callee = platform{variadic: true, fixed: first}
		p.ldType.Args = promoted(p.ldType.Args, first)
	}
	if err := p.prepareArguments(goNames); err != nil {
		return nil, err
	}
	if err := p.prepareResult(find); err != nil {
		return nil, err
	}
	p.prepareExplanation(find)
	return p, nil
}

// promoted returns the parameters with those from first on, which are the
// variable arguments of a C function, as the types that a C compiler passes
// them as. Such a function can only ask for a float as the double that it was
// promoted to. Integers narrower than an int are promoted too, which needs
// nothing done here, as [platform.Call] passes them as wide as an int anyway.
func promoted(args []ffi.Type, first int) []ffi.Type {
	args = slices.Clone(args)
	for i := first; i < len(args); i++ {
		if !isPointer(args[i]) && cgo.Types.LookupKind(args[i].Name) == reflect.Float32 {
			args[i].Name = "double"
		}
	}
	return args
}

func (p *plan) prepareArguments(goNames []string) error {
	var mapped, last int
	for i, arg := range p.ldType.Args {
		if arg.Maps > 0 {
			mapped++
			last = i + 1
		}
	}
	switch {
	case p.goType.NumIn() >= last:
		// 840f71d gave each C parameter the Go argument in its position, which a '-' one
		// ignored, as it did any Go arguments left over. A Go function with room for that
		// keeps working, and in one without, the '-' parameters have no Go argument.
		p.positional = true
		p.ldType.Args = inPosition(p.ldType.Args)
	case mapped > p.goType.NumIn():
		return fmt.Errorf("github.com/iqhive/runtime.link/api/call too many arguments for %s", p.name)
	}
	p.send = make([]encoder, len(p.ldType.Args))
	for i, arg := range p.ldType.Args {
		encode, err := p.encoder(i, arg, goNames)
		if err != nil {
			return err
		}
		p.send[i] = encode
	}
	for i, arg := range p.ldType.Args {
		// a '-' parameter's comparison says what to infer it from, which the
		// encoder has already turned into the value that is sent: only what is
		// about memory is left to be checked of it, while a comparison on any
		// other parameter is checked before the call.
		checks, err := p.assertions(arg, p.argument(i, arg), arg.Free != '-')
		if err != nil {
			desc := arg.Name
			if goName := goArgName(goNames, arg, i); goName != "" {
				desc = goName + ", " + arg.Name
			}
			return fmt.Errorf("github.com/iqhive/runtime.link/api/call cannot check the assertion on argument %d (%s): %w", i, desc, err)
		}
		p.before = append(p.before, checks...)
	}
	return nil
}

// inPosition returns the parameters with each mapped to the Go argument in its position.
func inPosition(args []ffi.Type) []ffi.Type {
	mapped := make([]ffi.Type, len(args))
	for i, arg := range args {
		if arg.Maps > 0 {
			arg.Maps = i + 1
		}
		mapped[i] = arg
	}
	return mapped
}

func (p *plan) encoder(i int, arg ffi.Type, goNames []string) (encoder, error) {
	if arg.Free == '-' {
		encode, err := p.inferred(arg)
		if err != nil {
			desc := arg.Name
			if goName := goArgName(goNames, arg, i); goName != "" {
				desc = goName + ", " + arg.Name
			}
			return nil, fmt.Errorf("github.com/iqhive/runtime.link/api/call unable to infer argument %d (%s): %w", i, desc, err)
		}
		return encode, nil
	}
	from := p.goType.In(arg.Maps - 1)
	switch {
	case arg.Name == "func":
		return funcArgument(p.name, arg, from)
	case isPointer(arg):
		return pointerArgument(arg, from)
	}
	return valueArgument(arg, from)
}

func unsupportedArgument(arg ffi.Type, from reflect.Type) error {
	return fmt.Errorf("github.com/iqhive/runtime.link/api/call does not support '%s' arguments for '%s'", from, arg.Name)
}

// funcArgument passes a Go function to C through a thunk, which is a real C
// function that calls back into Go. The address of a Go function itself is of
// no use to C: it follows Go's calling convention and expects Go's stacks.
func funcArgument(name string, arg ffi.Type, from reflect.Type) (encoder, error) {
	if err := unchecked(arg); err != nil {
		return nil, fmt.Errorf("github.com/iqhive/runtime.link/api/call %s: %w", name, err)
	}
	if isCallback(from) {
		fn, err := callbackType(from)
		if err == nil {
			err = matchesTag(fn, arg)
		}
		if err != nil {
			return nil, fmt.Errorf("github.com/iqhive/runtime.link/api/call %s: %w", name, err)
		}
		return pointerArgument(arg, from)
	}
	if from.Kind() != reflect.Func {
		return pointerArgument(arg, from)
	}
	err := matchesTag(from, arg)
	var signature dyncall.Signature
	if err == nil {
		signature, err = newSignature(from)
	}
	if err != nil {
		return nilFunction(arg, fmt.Errorf("github.com/iqhive/runtime.link/api/call %s: %w", name, err)), nil
	}
	// '$' and '~' say that C keeps the pointer, so it can't be freed by the return of the
	// call. It is C's from when C is given it, so until then it is still Go's to free.
	retained := ownedByC(arg)
	return func(f *frame) (jit.Value, error) {
		var failed error
		pointer := f.asm.Foreign(f.args[arg.Maps-1], func(fn reflect.Value) unsafe.Pointer {
			if fn.IsNil() {
				return nil
			}
			thunk := dyncall.NewCallback(signature, newCallback(signature, fn))
			if thunk == nil {
				failed = errors.New("github.com/iqhive/runtime.link/api/call unable to allocate a callback")
				return nil
			}
			switch {
			case retained:
				f.unsent = append(f.unsent, thunk.Free)
			default:
				f.free = append(f.free, thunk.Free)
			}
			return unsafe.Pointer(thunk)
		})
		return pointer, failed
	}, nil
}

// nilFunction is the encoder for a Go function that C can't call. 840f71d
// passed any Go function, which C could only make use of when it was nil.
func nilFunction(arg ffi.Type, cause error) encoder {
	index := arg.Maps - 1
	return func(f *frame) (jit.Value, error) {
		if !f.args[index].Reflect().IsNil() {
			return jit.Value{}, cause
		}
		return f.asm.Foreign(f.args[index], func(reflect.Value) unsafe.Pointer { return nil }), nil
	}
}

// callbackType returns the function type of a [Back], if C is able to call it.
func callbackType(back reflect.Type) (reflect.Type, error) {
	fn := reflect.Zero(back).Interface().(callback).funcType()
	if fn.Kind() != reflect.Func {
		return nil, fmt.Errorf("%s is not a function type", fn)
	}
	if _, err := newSignature(fn); err != nil {
		return nil, err
	}
	return fn, nil
}

// matchesTag checks a Go function that C will call against the tag that
// describes it, since C reads each argument with the type that it was told about.
func matchesTag(fn reflect.Type, tag ffi.Type) error {
	if tag.Name != "func" {
		return nil
	}
	args := tag.Args
	if first, variadic := ffi.VariadicFrom(tag); variadic {
		if variadicOnTheStack {
			// C passes variable arguments its own way, which here isn't where a callback finds its arguments.
			return fmt.Errorf("%s cannot be called by C as a function with variable arguments", fn)
		}
		// C passes a 'float' among them as a double, so that is what the Go function has to take.
		args = promoted(args, first)
	}
	if fn.NumIn() != len(args) {
		return fmt.Errorf("%s doesn't match a C function with %d parameters", fn, len(args))
	}
	for i, arg := range args {
		if err := matchesType(fn.In(i), handed(fn.In(i), arg)); err != nil {
			return err
		}
	}
	if isVoid(tag.Func) != (fn.NumOut() == 0) {
		return fmt.Errorf("%s doesn't match the result of the C function", fn)
	}
	if isVoid(tag.Func) {
		return nil
	}
	return matchesType(fn.Out(0), *tag.Func)
}

// unchecked returns an error if the type of a function that C calls makes a
// safety assertion. What C passes to that function and what it returns are not
// seen by a call that could check them, and a tag that promises a check that
// cannot be made is refused, here as it is for any other assertion.
func unchecked(tag ffi.Type) error {
	if tag.Name != "func" {
		return nil
	}
	types := tag.Args
	if tag.Func != nil {
		types = append(slices.Clone(types), *tag.Func)
	}
	for _, rule := range types {
		if asserts(rule) {
			return fmt.Errorf("the assertion on '%s' cannot be checked, as it is in the type of a function that C calls", rule.Name)
		}
		if err := unchecked(rule); err != nil {
			return err
		}
	}
	return nil
}

func matchesType(t reflect.Type, rule ffi.Type) error {
	t = unwrapped(t)
	if rule.Name == "func" {
		if fn, ok := functionType(t); ok {
			// a function pointer that is handed on is called with the type that it is
			// declared with, by Go or by whatever C function a Back is passed to next.
			return matchesTag(fn, rule)
		}
		switch t.Kind() {
		case reflect.Pointer, reflect.UnsafePointer, reflect.Uintptr:
			return nil
		}
		return fmt.Errorf("go type %s doesn't match a C function pointer", t)
	}
	if isPointer(rule) {
		if isCallback(t) && rule.Name == "void" {
			// a Back is the opaque function pointer that it holds.
			return nil
		}
		switch t.Kind() {
		case reflect.String:
			if rule.Name == "char" || rule.Name == "void" {
				return nil
			}
		case reflect.Func:
			if rule.Name == "void" {
				return nil
			}
		case reflect.Pointer, reflect.UnsafePointer, reflect.Uintptr:
			return nil
		}
		return fmt.Errorf("go type %s doesn't match the C pointer '%s'", t, rule.Name)
	}
	if t.Kind() == reflect.Func || t.Kind() == reflect.String {
		return fmt.Errorf("go type %s doesn't match the non-pointer C type '%s'", t, rule.Name)
	}
	if size := cgo.Types.LookupSize(rule.Name); size == 0 || size != t.Size() {
		return fmt.Errorf("go type %s doesn't match the C type '%s'", t, rule.Name)
	}
	if normal(cgo.Types.LookupKind(rule.Name)) == nil {
		// a long double is as wide as some Go type on every platform, and C passes it like none of them.
		return fmt.Errorf("a Go function cannot be passed or return the C type '%s'", rule.Name)
	}
	// C passes a floating point value in another register than every other value of its size.
	if isFloat(t.Kind()) != isFloat(cgo.Types.LookupKind(rule.Name)) {
		return fmt.Errorf("go type %s doesn't match the C type '%s'", t, rule.Name)
	}
	return nil
}

// handed returns the tag of a function pointer that C hands to a Go function, as
// the Go parameter that takes it has to match it. The Go function is the one
// that calls it, or passes it on, so it may leave out a result that it has no
// use for, which is then left where C returned it.
func handed(parameter reflect.Type, rule ffi.Type) ffi.Type {
	if fn, ok := functionType(unwrapped(parameter)); ok && rule.Name == "func" && fn.NumOut() == 0 {
		rule.Func = nil
	}
	return rule
}

// functionType returns the type of the function that t holds a pointer to,
// which a Go func does and a [Back] of one does.
func functionType(t reflect.Type) (reflect.Type, bool) {
	if isCallback(t) {
		t = reflect.Zero(t).Interface().(callback).funcType()
	}
	return t, t.Kind() == reflect.Func
}

func isFloat(kind reflect.Kind) bool {
	return kind == reflect.Float32 || kind == reflect.Float64
}

// variadicOnTheStack reports whether the platform passes the variable arguments
// of a C function on the stack, where the named ones of a callback are not: Apple's
// arm64 does, so a Go function cannot be called by C as one with variable arguments.
const variadicOnTheStack = runtime.GOOS == "darwin" && runtime.GOARCH == "arm64"

func pointerArgument(arg ffi.Type, from reflect.Type) (encoder, error) {
	index := arg.Maps - 1
	switch {
	case pointsToCallback(from):
		return nil, errPointerToBack(from)
	case isCallback(from):
		if _, err := callbackType(from); err != nil {
			return nil, fmt.Errorf("github.com/iqhive/runtime.link/api/call does not support '%s' arguments: %w", from, err)
		}
		return func(f *frame) (jit.Value, error) {
			return f.asm.Foreign(f.args[index], func(back reflect.Value) unsafe.Pointer {
				return back.Interface().(callback).pointer()
			}), nil
		}, nil
	case from.Kind() == reflect.String && arg.Name == "char":
		return stringArgument(arg)
	case from.Kind() == reflect.Slice && (arg.Name == "void" || arg.Name == "char") && ownedByC(arg):
		return nil, fmt.Errorf("github.com/iqhive/runtime.link/api/call cannot pass Go memory for '%c%s', which C may free or keep, pass memory from C as an unsafe.Pointer", arg.Free, arg.Name)
	case from.Kind() == reflect.Slice && (arg.Name == "void" || arg.Name == "char"),
		from.Kind() == reflect.UnsafePointer, from.Kind() == reflect.Pointer:
		return func(f *frame) (jit.Value, error) {
			f.pinner.Pin(f.args[index])
			return f.args[index].UnsafePointer(), nil
		}, nil
	case from.Kind() == reflect.Uintptr:
		return func(f *frame) (jit.Value, error) { return f.args[index], nil }, nil
	case isInteger(from.Kind()) && isInteger(cgo.Types.LookupKind(arg.Name)):
		// 840f71d passed an integer as the address of an integer, such as 0 for NULL. It's
		// passed whole, where 840f71d cut it down to the size of the integer pointed to.
		return func(f *frame) (jit.Value, error) {
			return f.asm.Convert(f.args[index], reflect.TypeFor[uintptr]()), nil
		}, nil
	}
	return nil, unsupportedArgument(arg, from)
}

// ownedByC reports whether C takes the pointer from the caller: with '$' it may
// free it, and with '~' it may keep it for good. Neither is valid for Go memory,
// which Go frees once Go has no use for it.
func ownedByC(arg ffi.Type) bool {
	return arg.Free == '$' || arg.Free == '~'
}

// stringArgument passes a Go string as a NUL-terminated copy of it. A copy that
// C takes is made with malloc, so that it's valid for C to free or keep. Only
// a string that C has said it won't write to, with '#', is passed without one.
func stringArgument(arg ffi.Type) (encoder, error) {
	index := arg.Maps - 1
	switch {
	case arg.Free == '+':
		return nil, fmt.Errorf("github.com/iqhive/runtime.link/api/call cannot pass a Go string for '+char', which C writes to")
	case ownedByC(arg):
		return func(f *frame) (jit.Value, error) {
			return f.asm.Foreign(f.args[index], func(s reflect.Value) unsafe.Pointer {
				copied := dyncall.CString(s.String())
				f.unsent = append(f.unsent, func() { dyncall.Free(copied) })
				return copied
			}), nil
		}, nil
	}
	return func(f *frame) (jit.Value, error) {
		s := f.asm.NullTerminated(f.args[index], arg.Hash)
		f.pinner.Pin(s)
		return s.UnsafePointer(), nil
	}, nil
}

// passedAs returns the type that a Go argument is converted to for a C parameter
// that takes a number, and nil if it is passed without one, as a pointer is.
func passedAs(arg ffi.Type, from reflect.Type) reflect.Type {
	if arg.Name == "func" || arg.Name == "void" || isPointer(arg) {
		return nil
	}
	target := normal(cgo.Types.LookupKind(arg.Name))
	if target == nil {
		return nil
	}
	if from.Kind() == target.Kind() || from.ConvertibleTo(target) {
		return target
	}
	return nil
}

func valueArgument(arg ffi.Type, from reflect.Type) (encoder, error) {
	index := arg.Maps - 1
	into := cgo.Types.LookupKind(arg.Name)
	target := normal(into)
	if target == nil || arg.Name == "void" {
		return nil, fmt.Errorf("github.com/iqhive/runtime.link/api/call does not support the C type '%s'", arg.Name)
	}
	switch {
	case from.Kind() == into:
		return func(f *frame) (jit.Value, error) { return f.args[index], nil }, nil
	case from.ConvertibleTo(target):
		return func(f *frame) (jit.Value, error) { return f.asm.Convert(f.args[index], target), nil }, nil
	case isAddress(from) && isInteger(into):
		// 840f71d passed the address for an integer of any size, C reads as much of it as fits.
		// A double is as wide as an address, but C reads it from a register of its own.
		return func(f *frame) (jit.Value, error) {
			f.pinner.Pin(f.args[index])
			return f.args[index].UnsafePointer(), nil
		}, nil
	}
	return nil, unsupportedArgument(arg, from)
}

func isAddress(t reflect.Type) bool {
	return t.Kind() == reflect.UnsafePointer || t.Kind() == reflect.Pointer
}

// inferred returns the encoder of a '-' flagged argument within a tag.
// for example consider the call tag `call:"read func(&char,-int=@1)"`
// the second argument can be inferred from the underlying capacity of
// the Go value passed as the first argument.
func (p *plan) inferred(rule ffi.Type) (encoder, error) {
	if rule.Test.Inverted {
		return nil, errors.New("cannot infer a value from a negated assertion")
	}
	// void is no value that can be passed, and a number converted to one panics.
	target := normal(cgo.Types.LookupKind(rule.Name))
	if target == nil || rule.Name == "void" {
		return nil, fmt.Errorf("does not support the C type '%s'", rule.Name)
	}
	literal := func(value number) encoder {
		return func(f *frame) (jit.Value, error) { return converted(f, value.value(f.asm), target), nil }
	}
	eq := rule.Test.Equality
	switch {
	case !eq.Check:
		return nil, errors.New("no assertion to infer it from")
	case eq.Const != "":
		value, err := constant(eq.Const)
		if err != nil {
			return nil, err
		}
		return literal(value), nil
	case eq.Index == 0:
		return literal(numberOf(eq.Value)), nil
	}
	from, index, err := p.source(eq)
	if err != nil {
		return nil, err
	}
	if rule.Test.Indirect > 0 {
		size, err := elementSize(from)
		if err != nil {
			return nil, err
		}
		return literal(number{magnitude: uint64(size)}), nil
	}
	switch {
	case from.Kind() == reflect.Slice:
		return func(f *frame) (jit.Value, error) {
			return converted(f, f.asm.SliceLen(f.args[index]), target), nil
		}, nil
	case from.Kind() == reflect.String:
		return func(f *frame) (jit.Value, error) {
			return converted(f, f.asm.StringLen(f.args[index]), target), nil
		}, nil
	case isInteger(from.Kind()):
		return func(f *frame) (jit.Value, error) { return converted(f, f.args[index], target), nil }, nil
	}
	return nil, fmt.Errorf("does not support inferring from '%s'", from.Kind())
}

// converted returns a number as the C type target. A C bool is whether
// the number isn't zero, which is not a conversion that Go has.
func converted(f *frame, value jit.Value, target reflect.Type) jit.Value {
	if target.Kind() == reflect.Bool {
		return f.asm.Convert(f.asm.Not(f.asm.IsZero(value)), target)
	}
	return f.asm.Convert(value, target)
}

// source returns the Go argument that '@n' refers to. n counts the
// parameters in the tag, which includes those without a Go argument.
func (p *plan) source(arg ffi.Argument) (reflect.Type, int, error) {
	if int(arg.Index) > len(p.ldType.Args) {
		return nil, 0, fmt.Errorf("@%d is out of range", arg.Index)
	}
	maps := p.ldType.Args[arg.Index-1].Maps
	if p.positional {
		maps = int(arg.Index) // 840f71d read '@n' from the nth Go argument, even for a '-' parameter.
	}
	if maps == 0 || maps > p.goType.NumIn() {
		return nil, 0, fmt.Errorf("@%d has no Go argument", arg.Index)
	}
	return p.goType.In(maps - 1), maps - 1, nil
}

// constant returns the value of a C constant that is named by a tag. It need
// not fit an int64, as SIZE_MAX doesn't, nor be an integer, as DBL_MAX isn't.
func constant(name string) (number, error) {
	text := ffi.Const(name)
	if text == "" {
		return number{}, fmt.Errorf("unknown C constant '%s'", name)
	}
	if value, err := strconv.ParseInt(text, 10, 64); err == nil {
		return numberOf(value), nil
	}
	if value, err := strconv.ParseUint(text, 10, 64); err == nil {
		return number{magnitude: value}, nil
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return number{}, fmt.Errorf("C constant '%s' isn't a usable number: %w", name, err)
	}
	return number{floating: true, real: value}, nil
}

func (p *plan) prepareResult(find []lookup) error {
	rule := p.ldType.Func
	wanted := p.goType.NumOut() == 1
	if isVoid(rule) {
		if wanted {
			return fmt.Errorf("github.com/iqhive/runtime.link/api/call %s has no result for %s to return", p.name, p.goType)
		}
		if rule != nil && asserts(*rule) {
			return fmt.Errorf("github.com/iqhive/runtime.link/api/call cannot check an assertion on the void result of %s", p.name)
		}
		if asserts(p.ldType) {
			return fmt.Errorf("github.com/iqhive/runtime.link/api/call cannot check a second assertion on the void result of %s", p.name)
		}
		return nil
	}
	pointer := rule.Name == "func" || isPointer(*rule)
	p.kind = reflect.TypeFor[unsafe.Pointer]()
	if !pointer {
		p.kind = normal(cgo.Types.LookupKind(rule.Name))
	}
	if p.kind == nil {
		return fmt.Errorf("github.com/iqhive/runtime.link/api/call does not support '%s' results", rule.Name)
	}
	// a failed comparison of the result is the failure that C reported, which goes in the error.
	returned := subject{from: p.kind, read: func(f *frame) jit.Value { return f.result }}
	for _, asserted := range p.resultRules() {
		after, err := p.assertions(asserted, returned, p.hasError())
		if err == nil && compares(asserted) && !p.hasError() {
			// without an error to report it in, the comparison is not made. It still has to be one
			// that could be, or the tag that is refused with an error result is accepted without one.
			_, err = p.comparison(asserted, returned)
		}
		if err != nil {
			return fmt.Errorf("github.com/iqhive/runtime.link/api/call cannot check the assertion on the result of %s: %w", p.name, err)
		}
		p.after = append(p.after, after...)
	}
	if !wanted || p.hasError() {
		return nil
	}
	result, err := p.decoder(*rule, pointer, p.goType.Out(0), find)
	p.result = result
	return err
}

// resultRules returns the result of the function once for each assertion that
// the tag makes of it. A type takes one assertion, so a second one that follows
// the result, as the '<5' of 'int>0<5' does, is parsed as one on the function
// itself. That is no value of its own, so it is the result that it is about.
func (p *plan) resultRules() []ffi.Type {
	rules := []ffi.Type{*p.ldType.Func}
	if asserts(p.ldType) {
		second := *p.ldType.Func
		second.Test = p.ldType.Test
		rules = append(rules, second)
	}
	return rules
}

// hasError reports whether the Go function has an error result.
func (p *plan) hasError() bool {
	return p.goType.NumOut() == 1 && isError(p.goType.Out(0))
}

func (p *plan) decoder(rule ffi.Type, pointer bool, into reflect.Type, find []lookup) (decoder, error) {
	nonZero := func(f *frame, value jit.Value) jit.Value {
		return f.asm.Convert(f.asm.Not(f.asm.IsZero(value)), into)
	}
	convert := func(f *frame, value jit.Value) jit.Value { return f.asm.Convert(value, into) }
	unsupported := fmt.Errorf("github.com/iqhive/runtime.link/api/call does not support %s -> %s results", rule.Name, into)
	if !pointer {
		switch {
		case into.Kind() == reflect.Bool:
			return nonZero, nil
		case into.Kind() == reflect.String: // numbers convert to a string as a rune, which C didn't return.
			return nil, unsupported
		case p.kind.ConvertibleTo(into):
			return convert, nil
		}
		return nil, unsupported
	}
	if pointsToCallback(into) {
		return nil, errPointerToBack(into)
	}
	switch into.Kind() {
	case reflect.Bool:
		return nonZero, nil
	case reflect.Uintptr, reflect.UnsafePointer, reflect.Pointer:
		return convert, nil
	case reflect.String:
		// the result has to be copied, which leaves nowhere to keep the pointer that the caller must free.
		if rule.Name != "char" || rule.Free == '$' {
			return nil, unsupported
		}
		return func(f *frame, value jit.Value) jit.Value {
			return f.asm.Go(value, func(pointer unsafe.Pointer) reflect.Value {
				return reflect.ValueOf(dyncall.GoString(pointer)).Convert(into)
			})
		}, nil
	case reflect.Func:
		if rule.Name != "func" {
			return nil, unsupported
		}
		function, err := foreignFuncOf(p.name, p.abi, into, rule, find)
		if err != nil {
			return nil, err
		}
		return func(f *frame, value jit.Value) jit.Value { return f.asm.Go(value, function) }, nil
	}
	if isInteger(into.Kind()) {
		// 840f71d returned the address as an integer, which was all of it for a pointer to an integer as wide.
		return func(f *frame, value jit.Value) jit.Value {
			return f.asm.Convert(f.asm.Convert(value, reflect.TypeFor[uintptr]()), into)
		}, nil
	}
	return nil, unsupported
}

// prepareExplanation looks up the symbol that explains a failure, where there
// is an error to explain it in. 840f71d never called it, so a symbol that can't
// be called is left out, rather than being a reason the function can't be made.
func (p *plan) prepareExplanation(find []lookup) {
	why := p.ldType.Call
	if why.Name == "" || len(find) == 0 || !p.hasError() {
		return
	}
	symbol, _, err := resolve(find, []string{why.Name})
	if err != nil {
		return
	}
	explain := &explanation{name: why.Name, symbol: symbol}
	for _, arg := range why.Args {
		switch {
		case arg.Index > 0:
			if int(arg.Index) > len(p.ldType.Args) {
				return
			}
			index := int(arg.Index) - 1
			explain.args = append(explain.args, func(f *frame) jit.Value { return f.send[index] })
		case arg.Const != "":
			value, err := constant(arg.Const)
			if err != nil {
				return
			}
			explain.args = append(explain.args, func(f *frame) jit.Value { return value.value(f.asm) })
		default:
			explain.args = append(explain.args, func(f *frame) jit.Value { return f.asm.Int64(arg.Value) })
		}
	}
	p.explain = explain
}

// explanation is the symbol that a tag says to call when the result fails an assertion.
type explanation struct {
	name   string
	symbol unsafe.Pointer
	args   []func(*frame) jit.Value
}

// describe returns the error extended with what the symbol had to say about it.
func (why *explanation) describe(f *frame, abi jit.ABI, cause error) error {
	send := make([]jit.Value, len(why.args))
	for i, arg := range why.args {
		send[i] = arg(f)
	}
	info, _, err := f.asm.UnsafeCall(abi, why.symbol, send, reflect.TypeFor[int32]())
	if err != nil {
		return fmt.Errorf("%w (%s failed: %w)", cause, why.name, err)
	}
	return fmt.Errorf("%w (%s returned %v)", cause, why.name, info[0].Reflect().Int())
}

func (p *plan) bind(symbol unsafe.Pointer) (reflect.Value, error) {
	return jit.MakeFunc(p.goType, func(asm jit.Assembly, args []jit.Value) ([]jit.Value, error) {
		return p.call(symbol, asm, args)
	})
}

func (p *plan) call(symbol unsafe.Pointer, asm jit.Assembly, args []jit.Value) ([]jit.Value, error) {
	f := frame{asm: asm, pinner: asm.Pinner(), args: args, send: make([]jit.Value, len(p.send))}
	defer f.pinner.Unpin()
	defer func() {
		for _, free := range f.free {
			free()
		}
	}()
	called := false
	defer func() {
		if called {
			return
		}
		for _, release := range f.unsent {
			release()
		}
	}()
	for i, encode := range p.send {
		value, err := encode(&f)
		if err != nil {
			return nil, err
		}
		f.send[i] = value
	}
	if err := firstFailure(&f, p.name, p.before); err != nil {
		return p.fail(&f, err)
	}
	called = true
	if p.explain != nil {
		// what explains a failure is kept by C for each thread, as errno is, and a goroutine
		// can be moved to another thread between the call that fails and the one that asks why.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
	}
	call, _, err := asm.UnsafeCall(p.callee, symbol, f.send, p.kind)
	if err != nil {
		return nil, err
	}
	if p.kind == nil {
		return nil, nil
	}
	f.result = call[0]
	failure := firstFailure(&f, p.name, p.after)
	if failure != nil && p.explain != nil {
		failure = p.explain.describe(&f, p.abi, failure)
	}
	if failure != nil {
		return p.fail(&f, failure)
	}
	switch {
	case p.goType.NumOut() == 0:
		return nil, nil
	case p.result == nil:
		return []jit.Value{asm.NewError(nil)}, nil
	}
	return []jit.Value{p.result(&f, call[0])}, nil
}

// fail hands an assertion failure to Go as the function's error, for
// a function that doesn't have one [jit.MakeFunc] will turn it into a panic.
func (p *plan) fail(f *frame, err error) ([]jit.Value, error) {
	if p.hasError() {
		return []jit.Value{f.asm.NewError(err)}, nil
	}
	return nil, err
}

func goArgName(goNames []string, arg ffi.Type, i int) string {
	if arg.Maps > 0 && int(arg.Maps) <= len(goNames) {
		return goNames[arg.Maps-1]
	}
	if i >= 0 && i < len(goNames) {
		return goNames[i]
	}
	return ""
}
