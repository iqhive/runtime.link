package xyz

import (
	"reflect"
	"testing"
)

func TestLookupWire(t *testing.T) {
	for tag, want := range map[reflect.StructTag]string{
		`wire:"31" json:"ACTIVE"`: "31",
		`json:"ACTIVE" wire:"31"`: "31", // not first, so looked up.
		`wire:"7"`:                "7",
		`json:"ACTIVE"`:           "",
	} {
		got, ok := lookupWire(tag)
		if got != want || ok != (want != "") {
			t.Errorf("lookupWire(%q) = %q, %v", tag, got, ok)
		}
	}
}

func BenchmarkLookupWire(b *testing.B) {
	first := reflect.StructTag(`wire:"31" json:"Subscriber_Service_Active" docs:"is the legacy default."`)
	last := reflect.StructTag(`json:"Subscriber_Service_Active" docs:"is the legacy default." wire:"31"`)
	b.Run("First", func(b *testing.B) {
		for b.Loop() {
			lookupWire(first)
		}
	})
	b.Run("Lookup", func(b *testing.B) {
		for b.Loop() {
			last.Lookup("wire")
		}
	})
}
