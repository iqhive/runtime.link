package ffi

import (
	"math"
	"reflect"
)

// reached adds up the memory of the host that the values behind handles refer
// to, each piece of it once however many of them do. It is how the bridge
// knows what a guest holds once the guest has moved it from the handle it was
// given for into something else: a string into a variable that pointer_new
// made, into an element of a slice, or into the arguments of a call.
type reached struct {
	bytes  int64
	seen   map[uintptr]uint64 // greatest byte extent met at each address
	walked map[uintptr]uint64 // greatest container extent already followed
}

func (r *reached) add(bytes uint64) {
	if bytes > uint64(math.MaxInt64-r.bytes) {
		r.bytes = math.MaxInt64
		return
	}
	r.bytes += int64(bytes)
}

// extent counts only the part of address..address+bytes not met before. A
// short string and a longer one can start at the same address; the short one
// must not hide what the longer one retains.
func (r *reached) extent(address uintptr, bytes uint64) {
	if bytes == 0 {
		return
	}
	if r.seen == nil {
		r.seen = make(map[uintptr]uint64)
	}
	previous := r.seen[address]
	if bytes <= previous {
		return
	}
	r.seen[address] = bytes
	r.add(bytes - previous)
}

// walk reports whether a container should be followed. Following a larger
// view of the same allocation again is necessary, as it has new elements;
// following the same view in a cycle is not.
func (r *reached) walk(address uintptr, bytes uint64) bool {
	if r.walked == nil {
		r.walked = make(map[uintptr]uint64)
	}
	previous, met := r.walked[address]
	if met && bytes <= previous {
		return false
	}
	r.walked[address] = bytes
	return true
}

// owns reports whether the value behind a handle is memory of its own that a
// charge of the handle counts: a string, or a slice that was made or taken of
// another. A variable holding either is addressable, and is charged for no
// more than itself.
func owns(value reflect.Value) bool {
	return !value.CanAddr() && (value.Kind() == reflect.String || value.Kind() == reflect.Slice)
}

// charged marks the memory covered by a handle's charge, so another value
// reaches only any part beyond it.
func (r *reached) charged(held any, bytes uint64) {
	value, ok := held.(reflect.Value)
	if !ok || !value.IsValid() || !owns(value) {
		return
	}
	r.extent(value.Pointer(), bytes)
}

// handle adds what the value behind one handle refers to. A type or a field is
// not a value, and has no memory that a guest made the host allocate.
func (r *reached) handle(held any) {
	value, ok := held.(reflect.Value)
	if !ok || !value.IsValid() {
		return
	}
	switch state := stateOf(value).(type) {
	case *statefulDecoder:
		r.add(state.held)
		if state.value.IsValid() {
			r.value(state.value)
		}
		for _, result := range state.results {
			r.value(result)
		}
		return
	case *statefulEncoder:
		r.add(state.held)
		for _, argument := range state.args {
			r.value(argument)
		}
		return
	}
	r.value(value)
}

// stateOf returns the decoder or encoder behind a handle, or nil if the handle
// is of anything else. What they hold is behind fields of the bridge's own,
// whether the handle is the one they were given with or one that a guest had
// made of what that points to.
func stateOf(value reflect.Value) any {
	pointer := value
	if value.Kind() != reflect.Pointer {
		if !value.CanAddr() {
			return nil
		}
		pointer = value.Addr()
	}
	if pointer.IsNil() || !pointer.CanInterface() {
		return nil
	}
	switch pointer.Type() {
	case reflect.TypeFor[*statefulDecoder](), reflect.TypeFor[*statefulEncoder]():
		return pointer.Interface()
	}
	return nil
}

// reachFrame is one value in the explicit traversal stack. Map iterators keep
// one value pending while their key is visited, so a map never expands into a
// second collection of its entries.
type reachFrame struct {
	value   reflect.Value
	index   int
	ready   bool
	entries *reflect.MapIter
	pending reflect.Value
}

// value adds the memory that value refers to outside itself, and what that
// refers to in turn. The explicit stack keeps a guest's object depth from
// becoming Go call-stack depth. A channel can't be asked what it holds, see
// [handle.sink], and a function holds nothing a guest made.
func (r *reached) value(value reflect.Value) {
	if !value.IsValid() {
		return
	}
	stack := []reachFrame{{value: value}}
	for len(stack) > 0 {
		top := &stack[len(stack)-1]
		if !top.ready {
			top.ready = true
			current := top.value
			if !current.IsValid() {
				stack = stack[:len(stack)-1]
				continue
			}
			switch current.Kind() {
			case reflect.String:
				r.extent(current.Pointer(), uint64(current.Len()))
				stack = stack[:len(stack)-1]
				continue
			case reflect.Slice:
				bytes := uint64(current.Cap()) * uint64(current.Type().Elem().Size())
				r.extent(current.Pointer(), bytes)
				if current.Cap() == 0 || !refers(current.Type().Elem()) || !r.walk(current.Pointer(), bytes) {
					stack = stack[:len(stack)-1]
					continue
				}
				top.value = current.Slice(0, current.Cap())
			case reflect.Array:
				if !refers(current.Type().Elem()) {
					stack = stack[:len(stack)-1]
					continue
				}
			case reflect.Struct:
				// A reflect.Value is one of the bridge's own, not a guest's value.
				if current.Type() == reflect.TypeFor[reflect.Value]() {
					stack = stack[:len(stack)-1]
					continue
				}
			case reflect.Pointer:
				if current.IsNil() || !r.walk(current.Pointer(), 1) {
					stack = stack[:len(stack)-1]
					continue
				}
				r.extent(current.Pointer(), uint64(current.Type().Elem().Size()))
			case reflect.Interface:
				if current.IsNil() {
					stack = stack[:len(stack)-1]
					continue
				}
			case reflect.Map:
				if current.IsNil() || !r.walk(current.Pointer(), 1) {
					stack = stack[:len(stack)-1]
					continue
				}
				top.entries = current.MapRange()
			default:
				stack = stack[:len(stack)-1]
				continue
			}
		}

		if top.entries != nil {
			if top.pending.IsValid() {
				value := top.pending
				top.pending = reflect.Value{}
				stack = append(stack, reachFrame{value: value})
				continue
			}
			if !top.entries.Next() {
				stack = stack[:len(stack)-1]
				continue
			}
			r.add(uint64(top.value.Type().Key().Size()))
			r.add(uint64(top.value.Type().Elem().Size()))
			top.pending = top.entries.Value()
			key := top.entries.Key()
			stack = append(stack, reachFrame{value: key})
			continue
		}

		current := top.value
		switch current.Kind() {
		case reflect.Slice, reflect.Array:
			if top.index >= current.Len() {
				stack = stack[:len(stack)-1]
				continue
			}
			child := current.Index(top.index)
			top.index++
			stack = append(stack, reachFrame{value: child})
		case reflect.Struct:
			if top.index >= current.NumField() {
				stack = stack[:len(stack)-1]
				continue
			}
			child := current.Field(top.index)
			top.index++
			stack = append(stack, reachFrame{value: child})
		case reflect.Pointer, reflect.Interface:
			if top.index > 0 {
				stack = stack[:len(stack)-1]
				continue
			}
			top.index++
			stack = append(stack, reachFrame{value: current.Elem()})
		default:
			stack = stack[:len(stack)-1]
		}
	}
}

// refers reports whether a value of the type can refer to memory outside
// itself, so that the bytes and numbers of a large slice are not walked.
func refers(rtype reflect.Type) bool {
	switch rtype.Kind() {
	case reflect.String, reflect.Slice, reflect.Pointer, reflect.Interface, reflect.Map:
		return true
	case reflect.Array:
		return refers(rtype.Elem())
	case reflect.Struct:
		for i := range rtype.NumField() {
			if refers(rtype.Field(i).Type) {
				return true
			}
		}
	}
	return false
}
