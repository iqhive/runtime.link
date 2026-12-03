package grpc_test

import (
	"bytes"
	"testing"
)

func TestEncodeBytes(t *testing.T) {
	expect(t, struct{ B []byte }{[]byte("hi")},
		0x0a, 0x04,
		0x0a, 0x02, 'h', 'i', // 1: bytes "hi", not repeated varints
	)
}

func TestEncodeEmptyMap(t *testing.T) {
	expect(t, struct{ M map[string]string }{map[string]string{}}, 0x0a, 0x00)
}

func TestEncodeMapInStruct(t *testing.T) {
	expect(t, struct {
		M map[string]string
		X int32
	}{map[string]string{"a": "1"}, 1},
		0x0a, 0x0a,
		0x0a, 0x06, 0x0a, 0x01, 'a', 0x12, 0x01, '1', // 1: entry {1: "a", 2: "1"}
		0x10, 0x01, // 2: 1
	)
}

func TestEncodeMapEntrySizes(t *testing.T) {
	small := []byte{0x0a, 0x06, 0x0a, 0x01, 'a', 0x12, 0x01, '1'}
	large := append([]byte{0x0a, 0x14, 0x0a, 0x08}, []byte("bbbbbbbb\x12\x0822222222")...)
	got := encode(t, struct{ M map[string]string }{map[string]string{"a": "1", "bbbbbbbb": "22222222"}})
	head := []byte{0x0a, byte(len(small) + len(large))}
	if !bytes.Equal(got, append(append(head, small...), large...)) &&
		!bytes.Equal(got, append(append(head, large...), small...)) {
		t.Fatalf("got % x", got)
	}
}
