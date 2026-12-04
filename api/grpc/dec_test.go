package grpc_test

import (
	"bytes"
	"errors"
	"io"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/iqhive/runtime.link/api/grpc"
)

type Level int32

type Inner struct {
	X int32  `wire:"5"`
	S string `wire:"6"`
}

type Base struct {
	ID int64 `wire:"1"`
}

type Everything struct {
	Base
	Bool    bool              `wire:"2"`
	Int8    int8              `wire:"3"`
	Int32   int32             `wire:"4"`
	Int64   int64             `wire:"7"`
	Uint8   uint8             `wire:"8"`
	Uint64  uint64            `wire:"9"`
	Float32 float32           `wire:"10"`
	Float64 float64           `wire:"11"`
	String  string            `wire:"12"`
	Bytes   []byte            `wire:"13"`
	Level   Level             `wire:"14"`
	Inner   Inner             `wire:"15"`
	Ptr     *Inner            `wire:"16"`
	Ints    []int32           `wire:"17"`
	Inners  []Inner           `wire:"18"`
	Strings []string          `wire:"19"`
	Map     map[string]int64  `wire:"20"`
	Structs map[int32]Inner   `wire:"21"`
	Array   [2]string         `wire:"22"`
	Opt     *int64            `wire:"23"`
	Blobs   [][]byte          `wire:"24"`
	Floats  []float64         `wire:"25"`
	Nested  map[string]*Inner `wire:"26"`
	Ignored string
}

func everything() Everything {
	opt := int64(-1)
	return Everything{
		Base: Base{ID: 1 << 40}, Bool: true, Int8: -3, Int32: math.MinInt32, Int64: math.MinInt64,
		Uint8: 255, Uint64: math.MaxUint64, Float32: 1.5, Float64: -2.25, String: "héllo",
		Bytes: []byte{0, 1, 2}, Level: -7, Inner: Inner{X: 9, S: "in"}, Ptr: &Inner{X: -1},
		Ints: []int32{1, -2, 3}, Inners: []Inner{{X: 1}, {S: "two"}}, Strings: []string{"a", "", "c"},
		Map: map[string]int64{"a": 1, "bbbb": -2}, Structs: map[int32]Inner{7: {S: "seven"}},
		Array: [2]string{"x", "y"}, Opt: &opt, Blobs: [][]byte{{1}, {}, {2, 3}},
		Floats: []float64{0.5, math.Inf(-1)}, Nested: map[string]*Inner{"n": {X: 3}},
	}
}

func TestRoundTripEncoder(t *testing.T) {
	in := everything()
	in.Ignored = "not on the wire"
	var buf bytes.Buffer
	if err := grpc.NewEncoder(&buf).Encode(in); err != nil {
		t.Fatal(err)
	}
	var out Everything
	if err := grpc.NewDecoder(&buf).Decode(&out); err != nil {
		t.Fatal(err)
	}
	in.Ignored = ""
	if !reflect.DeepEqual(in, out) {
		t.Fatalf("round trip:\n got %+v\nwant %+v", out, in)
	}
}

func TestRoundTripMarshal(t *testing.T) {
	in := everything()
	b, err := grpc.Marshal(&in)
	if err != nil {
		t.Fatal(err)
	}
	var out *Everything // Unmarshal allocates through pointers.
	if err := grpc.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(&in, out) {
		t.Fatalf("round trip:\n got %+v\nwant %+v", out, &in)
	}
}

func TestMarshalIsBare(t *testing.T) {
	b, err := grpc.Marshal(Inner{X: 1, S: "s"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []byte{0x28, 0x01, 0x32, 0x01, 's'}; !bytes.Equal(b, want) {
		t.Fatalf("got % x, want % x", b, want)
	}
}

func TestRoundTripPositional(t *testing.T) {
	type Message struct {
		A int32
		B []string
		C map[string]bool
	}
	in := Message{A: 1, B: []string{"x"}, C: map[string]bool{"y": true}}
	var buf bytes.Buffer
	if err := grpc.NewEncoder(&buf).Encode(in); err != nil {
		t.Fatal(err)
	}
	var out Message
	if err := grpc.NewDecoder(&buf).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(in, out) {
		t.Fatalf("got %+v, want %+v", out, in)
	}
}

func TestRoundTripTopLevel(t *testing.T) {
	var buf bytes.Buffer
	if err := grpc.NewEncoder(&buf).Encode([]int{1, 2, 3}); err != nil {
		t.Fatal(err)
	}
	var out []int
	if err := grpc.NewDecoder(&buf).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(out, []int{1, 2, 3}) {
		t.Fatalf("got %v", out)
	}
}

// Encodings that protobuf produces, but the Encoder does not.
func TestUnmarshalProtobuf(t *testing.T) {
	type Message struct {
		Ints   []int32           `wire:"1"`
		Floats []float32         `wire:"2"`
		Inner  Inner             `wire:"3"`
		Name   string            `wire:"4"`
		Map    map[string]string `wire:"5"`
	}
	b := []byte{
		0x0a, 0x03, 0x01, 0x02, 0x03, // 1: packed [1, 2, 3]
		0x08, 0x04, // 1: unpacked 4, appended
		0x12, 0x04, 0x00, 0x00, 0xc0, 0x3f, // 2: packed [1.5]
		0x1a, 0x02, 0x28, 0x01, // 3: {X: 1}
		0x1a, 0x03, 0x32, 0x01, 's', // 3: {S: "s"}, merged
		0x22, 0x01, 'a', // 4: "a"
		0x22, 0x01, 'b', // 4: "b", last wins
		0x98, 0x06, 0x01, // 99: unknown varint, skipped
		0x9a, 0x06, 0x01, 'z', // 99: unknown bytes, skipped
		0x9b, 0x06, 0x08, 0x01, 0x9c, 0x06, // 99: unknown group, skipped
		0x2a, 0x03, 0x12, 0x01, 'v', // 5: entry without a key
	}
	var out Message
	if err := grpc.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	want := Message{
		Ints: []int32{1, 2, 3, 4}, Floats: []float32{1.5}, Inner: Inner{X: 1, S: "s"},
		Name: "b", Map: map[string]string{"": "v"},
	}
	if !reflect.DeepEqual(out, want) {
		t.Fatalf("got %+v, want %+v", out, want)
	}
}

func TestUnmarshalNegativeInt32(t *testing.T) {
	// protobuf sign-extends a negative int32 to ten bytes.
	b := []byte{0x28, 0xfb, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01}
	var out Inner
	if err := grpc.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if out.X != -5 {
		t.Fatalf("got %d", out.X)
	}
}

func TestUnmarshalUnexported(t *testing.T) {
	type Message struct {
		A      int32
		hidden int32
		C      int32
	}
	var out Message
	if err := grpc.Unmarshal([]byte{0x08, 0x01, 0x10, 0x02, 0x18, 0x03}, &out); err != nil {
		t.Fatal(err)
	}
	if out != (Message{A: 1, C: 3}) {
		t.Fatalf("got %+v", out)
	}
}

type Node struct {
	Next *Node `wire:"1"`
}

func TestUnmarshalErrors(t *testing.T) {
	deep := []byte{}
	for range grpc.DefaultRecursionLimit + 2 {
		deep = append(append([]byte{0x0a}, varint(len(deep))...), deep...)
	}
	for name, test := range map[string]struct {
		data []byte
		into any
		want string
	}{
		"truncated":  {[]byte{0x32, 0x05, 'a'}, new(Inner), io.ErrUnexpectedEOF.Error()},
		"wire type":  {[]byte{0x2a, 0x01, 'a'}, new(Inner), "wire type 2 cannot be decoded into int32"},
		"field zero": {[]byte{0x00}, new(Inner), "invalid field number"},
		"tags": {[]byte{}, &struct {
			A int32 `wire:"x"`
		}{}, "invalid wire tag"},
		"recursion":  {deep, new(Node), "exceeded maximum recursion depth"},
		"not struct": {[]byte{}, new(int), "requires a pointer to a struct"},
		"nil":        {[]byte{}, (*Inner)(nil), "requires a non-nil pointer"},
	} {
		t.Run(name, func(t *testing.T) {
			err := grpc.Unmarshal(test.data, test.into)
			if err == nil || !strings.HasPrefix(err.Error(), "grpc: ") || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("got %v, want an error containing %q", err, test.want)
			}
		})
	}
}

func TestUnmarshalTruncatedIsUnexpectedEOF(t *testing.T) {
	err := grpc.Unmarshal([]byte{0x32, 0x05, 'a'}, new(Inner))
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("got %v", err)
	}
}

func varint(n int) []byte {
	var b []byte
	for n >= 0x80 {
		b = append(b, byte(n)|0x80)
		n >>= 7
	}
	return append(b, byte(n))
}
