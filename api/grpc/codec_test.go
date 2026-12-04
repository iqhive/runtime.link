package grpc

// These tests compare the codecs with the reference encoder and decoder that
// they replaced (see reference_test.go), which they must agree with exactly:
// the same bytes, the same decoded values and the same errors.

import (
	"bytes"
	"math"
	"math/rand/v2"
	"reflect"
	"strings"
	"sync"
	"testing"
	"unsafe"

	"github.com/iqhive/runtime.link/xyz"
)

type cEnum xyz.Switch[int32, struct {
	A cEnum `wire:"1"`
	B cEnum `wire:"2"`
	C cEnum `wire:"300"`
}]

type cNames xyz.Switch[string, struct {
	X cNames `wire:"1"`
	Y cNames `wire:"5"`
}]

type cLeaf struct {
	A bool
	B int8
	C int16
	D int32
	E int64
	F int
	G uint8
	H uint16
	I uint32
	J uint64
	K uint
	L float32
	M float64
	N string
	O []byte
}

type cRepeated struct {
	A []bool
	B []int32
	C []uint64
	D []float32
	E []float64
	F []string
	G [][]byte
	H []cLeaf
	I []*cLeaf
	J []cEnum
	K []int8
	L []cNames
}

type cNested struct {
	Leaf   cLeaf             `wire:"1"`
	Ptr    *cLeaf            `wire:"2"`
	Arr    [3]int32          `wire:"3"`
	Map    map[string]cLeaf  `wire:"4"`
	MapInt map[int64]string  `wire:"5"`
	Enum   cEnum             `wire:"6"`
	Names  cNames            `wire:"7"`
	Any    any               `wire:"8"`
	hidden int32             `wire:"9"`
	Leaves [2]cLeaf          `wire:"10"`
	MapPtr map[uint32]*cLeaf `wire:"11"`
	Enums  map[string]cEnum  `wire:"12"`
	Big    string            `wire:"200"`
	Far    int32             `wire:"1000"`
	Skip   string            `wire:"-"`
}

type cBase struct {
	X int32  `wire:"1"`
	Y string `wire:"2"`
}

type cEmbed struct {
	cBase
	Own  string  `wire:"3"`
	Deep cDeeper `wire:"4"`
}

type cDeeper struct {
	cBase
	Z []cBase `wire:"5"`
}

type cRecursive struct {
	V    int32
	Next *cRecursive
	Kids []cRecursive
}

type cUnexported struct {
	A int32
	b int32
	e cEnum
	S string
	l cLeaf
}

type cDup struct {
	A int32 `wire:"1"`
	B int32 `wire:"1"`
}

type cBad struct {
	A int32
	C chan int
}

type cNestedBad struct {
	A     int32
	Inner cDup
}

type cBadElem struct {
	A []map[string]int32
	B [][]int32
}

var codecTypes = []reflect.Type{
	reflect.TypeFor[cLeaf](),
	reflect.TypeFor[cRepeated](),
	reflect.TypeFor[cNested](),
	reflect.TypeFor[cEmbed](),
	reflect.TypeFor[cRecursive](),
	reflect.TypeFor[cUnexported](),
	reflect.TypeFor[cDup](),
	reflect.TypeFor[cBad](),
	reflect.TypeFor[cNestedBad](),
	reflect.TypeFor[cBadElem](),
}

var enumNumbers = []int64{0, 1, 2, 5, 7, 300}

// fillRandom fills v (including its unexported fields) with random values,
// leaving some of them zero.
func fillRandom(r *rand.Rand, v reflect.Value, depth int) {
	if !v.CanSet() {
		v = reflect.NewAt(v.Type(), unsafe.Pointer(v.UnsafeAddr())).Elem()
	}
	if isEnumeration(v.Type()) {
		if s, ok := v.Addr().Interface().(settableEnumeration); ok {
			s.SetEnumNumber(enumNumbers[r.IntN(len(enumNumbers))])
		}
		return
	}
	if r.IntN(6) == 0 {
		return
	}
	switch v.Kind() {
	case reflect.Bool:
		v.SetBool(r.IntN(2) == 0)
	case reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Int:
		v.SetInt(randInt(r))
	case reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uint:
		v.SetUint(uint64(randInt(r)))
	case reflect.Float32, reflect.Float64:
		v.SetFloat([]float64{0, 1.5, -2, math.Inf(1), math.MaxFloat32, r.Float64()}[r.IntN(6)])
	case reflect.String:
		v.SetString(strings.Repeat("x", randLen(r)))
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			b := make([]byte, randLen(r))
			for i := range b {
				b[i] = byte(r.IntN(256))
			}
			v.SetBytes(b)
			return
		}
		if depth <= 0 {
			return
		}
		n := r.IntN(4)
		v.Set(reflect.MakeSlice(v.Type(), n, n))
		for i := range n {
			fillRandom(r, v.Index(i), depth-1)
		}
	case reflect.Array:
		for i := range v.Len() {
			fillRandom(r, v.Index(i), depth-1)
		}
	case reflect.Map:
		if depth <= 0 {
			return
		}
		v.Set(reflect.MakeMap(v.Type()))
		if r.IntN(3) == 0 { // a single entry, so that the encoding has one order.
			key := reflect.New(v.Type().Key()).Elem()
			val := reflect.New(v.Type().Elem()).Elem()
			fillRandom(r, key, depth-1)
			fillRandom(r, val, depth-1)
			v.SetMapIndex(key, val)
		}
	case reflect.Pointer:
		if depth <= 0 {
			return
		}
		v.Set(reflect.New(v.Type().Elem()))
		fillRandom(r, v.Elem(), depth-1)
	case reflect.Interface:
		var inner reflect.Value
		switch r.IntN(4) {
		case 0:
			inner = reflect.New(reflect.TypeFor[cLeaf]()).Elem()
		case 1:
			inner = reflect.New(reflect.TypeFor[*cLeaf]()).Elem()
		case 2:
			inner = reflect.New(reflect.TypeFor[int32]()).Elem()
		case 3:
			inner = reflect.New(reflect.TypeFor[cEnum]()).Elem()
		}
		fillRandom(r, inner, depth-1)
		v.Set(inner)
	case reflect.Struct:
		for i := range v.NumField() {
			fillRandom(r, v.Field(i), depth-1)
		}
	}
}

func randInt(r *rand.Rand) int64 {
	return []int64{0, 1, -1, 127, 128, -129, 300, math.MaxInt64, math.MinInt64, r.Int64()}[r.IntN(10)]
}

func randLen(r *rand.Rand) int {
	switch r.IntN(10) {
	case 0:
		return 0
	case 1:
		return 127 + r.IntN(3)
	case 2:
		return 16383 + r.IntN(3)
	}
	return r.IntN(40)
}

// randomValue returns a pointer to a random value of the type, the same one
// for the same seed.
func randomValue(rtype reflect.Type, seed uint64) reflect.Value {
	v := reflect.New(rtype)
	fillRandom(rand.New(rand.NewPCG(seed, 1)), v.Elem(), 4)
	return v
}

func errString(err error) string {
	if err == nil {
		return "<nil>"
	}
	return err.Error()
}

// compareUnmarshal decodes data into two equal values of rtype, one with
// Unmarshal and the other with the reference, which must agree.
func compareUnmarshal(t *testing.T, rtype reflect.Type, data []byte, seed uint64, prefill bool) {
	t.Helper()
	got, want := reflect.New(rtype), reflect.New(rtype)
	if prefill { // decoded into, as fields are merged.
		got, want = randomValue(rtype, seed), randomValue(rtype, seed)
	}
	gotErr := Unmarshal(data, got.Interface())
	wantErr := refUnmarshal(data, want.Interface())
	if errString(gotErr) != errString(wantErr) {
		t.Fatalf("%s: Unmarshal(%x) = %v, reference %v", rtype, data, gotErr, wantErr)
	}
	if !equalValues(got.Elem(), want.Elem()) {
		t.Fatalf("%s: Unmarshal(%x) decoded\n%#v\nreference\n%#v", rtype, data, got.Elem(), want.Elem())
	}
}

// equalValues reports whether the values are deeply equal, including their
// unexported fields, with NaNs equal to each other.
func equalValues(a, b reflect.Value) bool {
	canonicalNaN(a)
	canonicalNaN(b)
	return reflect.DeepEqual(a.Interface(), b.Interface())
}

// canonicalNaN replaces the NaNs in v (which is addressable) with zero.
func canonicalNaN(v reflect.Value) {
	if v.CanAddr() && !v.CanSet() {
		v = reflect.NewAt(v.Type(), unsafe.Pointer(v.UnsafeAddr())).Elem()
	}
	switch v.Kind() {
	case reflect.Float32, reflect.Float64:
		if math.IsNaN(v.Float()) {
			v.SetFloat(0)
		}
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			canonicalNaN(v.Index(i))
		}
	case reflect.Pointer:
		if !v.IsNil() {
			canonicalNaN(v.Elem())
		}
	case reflect.Interface:
		if !v.IsNil() && v.Elem().Kind() == reflect.Pointer {
			canonicalNaN(v.Elem())
		} else if !v.IsNil() && v.CanSet() {
			elem := reflect.New(v.Elem().Type()).Elem()
			elem.Set(v.Elem())
			canonicalNaN(elem)
			v.Set(elem)
		}
	case reflect.Struct:
		for i := range v.NumField() {
			canonicalNaN(v.Field(i))
		}
	case reflect.Map:
		for iter := v.MapRange(); iter.Next(); {
			elem := reflect.New(v.Type().Elem()).Elem()
			elem.Set(iter.Value())
			canonicalNaN(elem)
			v.SetMapIndex(iter.Key(), elem)
		}
	}
}

func TestCodecMarshal(t *testing.T) {
	for _, rtype := range codecTypes {
		for seed := range uint64(300) {
			v := randomValue(rtype, seed)
			got, gotErr := Marshal(v.Interface())
			want, wantErr := refMarshal(v.Interface())
			if errString(gotErr) != errString(wantErr) {
				t.Fatalf("%s seed %d: Marshal = %v, reference %v", rtype, seed, gotErr, wantErr)
			}
			if !bytes.Equal(got, want) || (got == nil) != (want == nil) {
				t.Fatalf("%s seed %d: Marshal =\n%x\nreference\n%x", rtype, seed, got, want)
			}
		}
	}
}

func TestCodecEncoder(t *testing.T) {
	values := []any{
		int32(-5), "s", []byte("b"), []int32{1, 2}, [2]string{"a", "b"},
		map[string]int32{"k": 1}, (*cLeaf)(nil), &cLeaf{D: 3}, cEnum{}, cDup{}, cBad{}, make(chan int),
	}
	for seed := range uint64(100) {
		for _, rtype := range codecTypes {
			values = append(values, randomValue(rtype, seed).Interface(), randomValue(rtype, seed).Elem().Interface())
		}
	}
	for _, v := range values {
		var got, want bytes.Buffer
		gotErr := NewEncoder(&got).Encode(v)
		wantErr := refNewEncoder(&want).Encode(v)
		if errString(gotErr) != errString(wantErr) {
			t.Fatalf("%T: Encode = %v, reference %v", v, gotErr, wantErr)
		}
		if gotErr == nil && !bytes.Equal(got.Bytes(), want.Bytes()) {
			t.Fatalf("%T: Encode =\n%x\nreference\n%x", v, got.Bytes(), want.Bytes())
		}
	}
}

// packed returns the encodings of the repeated fields of cRepeated packed,
// as protobuf encodes them by default (and as Marshal does not).
func packed() [][]byte {
	var out [][]byte
	for num, elems := range map[wireNumber][]byte{
		1:  appendVarint(appendVarint(nil, 1), 0),
		2:  appendVarint(appendVarint(appendVarint(nil, 1), encodeInt(-1)), 300),
		3:  appendVarint(nil, math.MaxUint64),
		4:  appendFixed32(appendFixed32(nil, math.Float32bits(1.5)), 0),
		5:  appendFixed64(nil, math.Float64bits(-2)),
		10: appendVarint(appendVarint(appendVarint(nil, 2), 300), 7),
		11: appendVarint(nil, 200),
		12: appendVarint(appendVarint(nil, 5), 1),
	} {
		field := appendTag(nil, num, typeBytes)
		field = appendVarint(field, uint64(len(elems)))
		field = append(field, elems...)
		out = append(out, field, field[:len(field)-1], append(append([]byte{}, field...), field...))
	}
	return out
}

// mutations returns data, each truncation of it, and some of it with bytes
// changed.
func mutations(data []byte, seed uint64) [][]byte {
	r := rand.New(rand.NewPCG(seed, 2))
	out := [][]byte{data}
	step := 1 + len(data)/64
	for i := 0; i < len(data); i += step {
		out = append(out, data[:i])
	}
	for range 16 {
		if len(data) == 0 {
			break
		}
		changed := bytes.Clone(data)
		for range 1 + r.IntN(3) {
			changed[r.IntN(len(changed))] = byte(r.IntN(256))
		}
		out = append(out, changed)
	}
	return out
}

func TestCodecUnmarshal(t *testing.T) {
	for _, rtype := range codecTypes {
		var inputs [][]byte
		for seed := range uint64(60) {
			// encoded by the reference, as types that Marshal fails on are
			// decoded into too.
			data, _ := refMarshal(randomValue(rtype, seed).Interface())
			inputs = append(inputs, mutations(data, seed)...)
		}
		inputs = append(inputs, packed()...)
		for i, data := range inputs {
			compareUnmarshal(t, rtype, data, uint64(i), false)
			compareUnmarshal(t, rtype, data, uint64(i), true)
		}
	}
}

func TestCodecUnmarshalDepth(t *testing.T) {
	// A chain of DefaultRecursionLimit + 5 cRecursive values {V: 1, Next: ...},
	// as Marshal would write it if it did not refuse to nest a value this deep.
	data := []byte{0x08, 0x01}
	for range DefaultRecursionLimit + 4 {
		data = append(appendVarint([]byte{0x08, 0x01, 0x12}, uint64(len(data))), data...)
	}
	for _, n := range []int{len(data), len(data) - 1} {
		compareUnmarshal(t, reflect.TypeFor[cRecursive](), data[:n], 0, false)
	}
}

func TestCodecUnmarshalInterface(t *testing.T) {
	data, _ := refMarshal(&cNested{Any: cLeaf{D: 4, N: "n"}})
	got, want := &cNested{Any: &cLeaf{E: 1}}, &cNested{Any: &cLeaf{E: 1}}
	if errString(Unmarshal(data, got)) != errString(refUnmarshal(data, want)) || !reflect.DeepEqual(got, want) {
		t.Fatalf("decoded %#v, reference %#v", got.Any, want.Any)
	}
}

func TestCodecUnmarshalSpareCapacity(t *testing.T) {
	backing := []cBase{{X: 9, Y: "stale"}, {X: 8, Y: "stale"}}
	v := &cDeeper{Z: backing[:0]}
	data, _ := refMarshal(&cDeeper{Z: []cBase{{Y: "new"}}})
	if err := Unmarshal(data, v); err != nil {
		t.Fatal(err)
	}
	if len(v.Z) != 1 || v.Z[0] != (cBase{Y: "new"}) {
		t.Fatalf("decoded %+v into spare capacity", v.Z)
	}
}

func TestCodecConcurrent(t *testing.T) {
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, rtype := range codecTypes {
				v := randomValue(rtype, uint64(i))
				data, err := Marshal(v.Interface())
				if err == nil {
					Unmarshal(data, reflect.New(rtype).Interface())
				}
			}
		}()
	}
	wg.Wait()
}

func FuzzCodecUnmarshal(f *testing.F) {
	for _, rtype := range codecTypes {
		for seed := range uint64(5) {
			data, _ := refMarshal(randomValue(rtype, seed).Interface())
			f.Add(data, uint8(0))
		}
	}
	for _, data := range packed() {
		f.Add(data, uint8(1))
	}
	f.Fuzz(func(t *testing.T, data []byte, which uint8) {
		rtype := codecTypes[int(which)%len(codecTypes)]
		compareUnmarshal(t, rtype, data, uint64(which), false)
		compareUnmarshal(t, rtype, data, uint64(which), true)
	})
}
