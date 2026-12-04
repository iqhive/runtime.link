package grpc_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/iqhive/runtime.link/api/grpc"
)

func encode(t *testing.T, v any) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := grpc.NewEncoder(&buf).Encode(v); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func expect(t *testing.T, v any, want ...byte) {
	t.Helper()
	if got := encode(t, v); !bytes.Equal(got, want) {
		t.Fatalf("got % x, want % x", got, want)
	}
}

func TestWirePositional(t *testing.T) {
	type Message struct {
		A int32
		B string
	}
	expect(t, Message{A: 1, B: "x"},
		0x0a, 0x05, // field 1, length 5
		0x08, 0x01, // 1: varint 1
		0x12, 0x01, 'x', // 2: "x"
	)
}

func TestWireTags(t *testing.T) {
	type Message struct {
		Status string `wire:"10"` // declared out of order.
		Name   string `wire:"11"`
		ID     int64  `wire:"1"`
		Notes  string // untagged, omitted.
	}
	expect(t, Message{Status: "a", Name: "b", ID: 3, Notes: "ignored"},
		0x0a, 0x08,
		0x08, 0x03, // 1: varint 3 (sorted first)
		0x52, 0x01, 'a', // 10: "a"
		0x5a, 0x01, 'b', // 11: "b"
	)
}

func TestWireSkip(t *testing.T) {
	type Message struct {
		A int32
		B int32 `wire:"-"`
		C int32
	}
	expect(t, Message{A: 1, B: 2, C: 3},
		0x0a, 0x04,
		0x08, 0x01, // 1
		0x18, 0x03, // 3: C keeps its position
	)
}

func TestWireLargeNumber(t *testing.T) {
	type Message struct {
		A bool `wire:"300"`
	}
	expect(t, Message{A: true},
		0x0a, 0x03,
		0xe0, 0x12, 0x01, // (300<<3)|0 = 2400 = varint e0 12
	)
}

func TestWireEmbedded(t *testing.T) {
	type Base struct {
		ID int32 `wire:"1"`
	}
	type Message struct {
		Base
		Name string `wire:"2"`
	}
	expect(t, Message{Base: Base{ID: 7}, Name: "n"},
		0x0a, 0x05,
		0x08, 0x07, // 1: promoted from Base
		0x12, 0x01, 'n', // 2
	)
}

func TestWireNested(t *testing.T) {
	type Inner struct {
		X int32 `wire:"5"`
	}
	type Message struct {
		In   Inner   `wire:"3"`
		List []Inner `wire:"4"`
	}
	expect(t, Message{In: Inner{X: 1}, List: []Inner{{X: 2}, {X: 3}}},
		0x0a, 0x0c,
		0x1a, 0x02, 0x28, 0x01, // 3: {5: 1}
		0x22, 0x02, 0x28, 0x02, // 4: {5: 2}
		0x22, 0x02, 0x28, 0x03, // 4: {5: 3}
	)
}

func TestWireErrors(t *testing.T) {
	for name, v := range map[string]any{
		"duplicate": struct {
			A int32 `wire:"1"`
			B int32 `wire:"1"`
		}{},
		"zero": struct {
			A int32 `wire:"0"`
		}{},
		"reserved": struct {
			A int32 `wire:"19000"`
		}{},
		"syntax": struct {
			A int32 `wire:"one"`
		}{},
		"nested": struct {
			A struct {
				B int32 `wire:"x"`
			} `wire:"1"`
		}{},
	} {
		t.Run(name, func(t *testing.T) {
			err := grpc.NewEncoder(new(bytes.Buffer)).Encode(v)
			if err == nil || !strings.HasPrefix(err.Error(), "grpc: ") {
				t.Fatalf("expected a grpc error, got %v", err)
			}
		})
	}
}
