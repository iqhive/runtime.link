package grpc

import (
	"bytes"
	"compress/gzip"
	"reflect"
	"testing"
	"time"
)

type layoutFilter struct {
	ID      string `wire:"7"`
	Search  string `wire:"10"`
	Deleted bool   `wire:"11"`
}

func layout(t *testing.T, tag string, values ...any) []byte {
	t.Helper()
	_, overrides, err := parseTag(tag)
	if err != nil {
		t.Fatal(err)
	}
	types := make([]reflect.Type, len(values))
	rvalues := make([]reflect.Value, len(values))
	for i, v := range values {
		rvalues[i] = reflect.ValueOf(v)
		types[i] = rvalues[i].Type()
	}
	m, err := newMessage(types, overrides)
	if err != nil {
		t.Fatal(err)
	}
	b, err := m.encode(rvalues)
	if err != nil {
		t.Fatal(err)
	}
	decoded := m.zero()
	if err := m.decode(b, decoded); err != nil {
		t.Fatal(err)
	}
	for i := range decoded {
		if !reflect.DeepEqual(decoded[i].Interface(), values[i]) {
			t.Fatalf("value %d: got %#v, want %#v", i, decoded[i].Interface(), values[i])
		}
	}
	return b
}

// Layouts as makeproto generates their request messages.
func TestLayouts(t *testing.T) {
	for name, test := range map[string]struct {
		got  []byte
		want []byte
	}{
		// LookupMobileCollectionRequest { int32 SPID = 1; string ID = 2; }
		"named": {layout(t, "Lookup(SPID=1,ID=2)", int32(5), "id"),
			[]byte{0x08, 0x05, 0x12, 0x02, 'i', 'd'}},
		// SearchMobileCollectionsRequest { int32 SPID = 1; string ID = 7; string SmartSearch = 10; bool IncludeDeleted = 11; }
		"inlined": {layout(t, "Search(SPID=1,...)", int32(5), layoutFilter{ID: "x", Search: "s", Deleted: true}),
			[]byte{0x08, 0x05, 0x3a, 0x01, 'x', 0x52, 0x01, 's', 0x58, 0x01}},
		"numbered": {layout(t, "Fn", int32(1), "a", true),
			[]byte{0x08, 0x01, 0x12, 0x01, 'a', 0x18, 0x01}},
		"nested": {layout(t, "Fn(...,Filter=4)", int32(1), layoutFilter{ID: "x"}),
			[]byte{0x08, 0x01, 0x22, 0x07, 0x3a, 0x01, 'x', 0x52, 0x00, 0x58, 0x00}},
		"bare number": {layout(t, "Fn(3)", "a"),
			[]byte{0x1a, 0x01, 'a'}},
		"empty": {layout(t, "Fn"), nil},
	} {
		if !bytes.Equal(test.got, test.want) {
			t.Errorf("%s: got % x, want % x", name, test.got, test.want)
		}
	}
}

func TestParseTag(t *testing.T) {
	name, overrides, err := parseTag(" Get ( SPID=1, 2 ,... ) ")
	if err != nil || name != "Get" || !reflect.DeepEqual(overrides, []override{1, 2, 0}) {
		t.Fatalf("got %q %v %v", name, overrides, err)
	}
	for _, tag := range []string{"Get(", "Get(SPID=x)", "Get(0)", "Get(SPID)"} {
		if _, _, err := parseTag(tag); err == nil {
			t.Errorf("%q: expected an error", tag)
		}
	}
}

func TestTimeouts(t *testing.T) {
	for _, d := range []time.Duration{1, time.Millisecond, 1500 * time.Millisecond, 100 * 24 * time.Hour, 200000 * time.Hour} {
		s := formatTimeout(d)
		if len(s) > 9 {
			t.Errorf("%v: %q is too long", d, s)
		}
		parsed, ok := parseTimeout(s)
		if !ok || parsed < d {
			t.Errorf("%v: %q parsed as %v", d, s, parsed)
		}
	}
	for _, s := range []string{"", "1", "1x", "-1S", "123456789S"} {
		if _, ok := parseTimeout(s); ok {
			t.Errorf("%q: expected to be invalid", s)
		}
	}
}

func TestStatusMessages(t *testing.T) {
	for _, s := range []string{"plain", "100%", "ü\nnew line", "%zz", ""} {
		encoded := encodeStatusMessage(s)
		for i := 0; i < len(encoded); i++ {
			if encoded[i] < 0x20 || encoded[i] > 0x7e {
				t.Fatalf("%q: %q is not printable ASCII", s, encoded)
			}
		}
		if decoded := decodeStatusMessage(encoded); decoded != s {
			t.Errorf("%q: decoded as %q", s, decoded)
		}
	}
	if got := decodeStatusMessage("bad %zz and 100%"); got != "bad %zz and 100%" {
		t.Errorf("malformed escapes: %q", got)
	}
}

func TestCompressedFrames(t *testing.T) {
	var zipped bytes.Buffer
	zw := gzip.NewWriter(&zipped)
	zw.Write([]byte("hello"))
	zw.Close()
	frame := appendFrame(nil, zipped.Bytes())
	frame[0] = 1
	msg, status := readFrame(bytes.NewReader(frame), "gzip")
	if status != nil || string(msg) != "hello" {
		t.Fatalf("gzip: %q %v", msg, status)
	}
	if _, status := readFrame(bytes.NewReader(frame), "snappy"); status == nil || status.Code != Unimplemented {
		t.Fatalf("snappy: %v", status)
	}
	if _, status := readFrame(bytes.NewReader(frame), ""); status == nil || status.Code != Internal {
		t.Fatalf("no encoding: %v", status)
	}
	big := appendFrame(nil, nil)
	big[1] = 0xff
	if _, status := readFrame(bytes.NewReader(big), ""); status == nil || status.Code != ResourceExhausted {
		t.Fatalf("too large: %v", status)
	}
	if msg, status := readFrame(bytes.NewReader(nil), ""); msg != nil || status != nil {
		t.Fatalf("no message: %v %v", msg, status)
	}
	if msg, status := readFrame(bytes.NewReader(appendFrame(nil, nil)), ""); msg == nil || status != nil {
		t.Fatalf("empty message: %v %v", msg, status)
	}
}
