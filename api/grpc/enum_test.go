package grpc_test

import (
	"bytes"
	"reflect"
	"testing"

	"github.com/iqhive/runtime.link/api/grpc"
	"github.com/iqhive/runtime.link/xyz"
)

type MatrixxState xyz.Switch[int32, struct {
	Unknown MatrixxState
	Active  MatrixxState `wire:"31"`
	Offer   MatrixxState `wire:"1"`
}]

var MatrixxStates = xyz.AccessorFor(MatrixxState.Values)

type Provisioning xyz.Switch[string, struct {
	Pending  Provisioning `wire:"1"`
	Complete Provisioning `wire:"4"`
}]

var Provisionings = xyz.AccessorFor(Provisioning.Values)

type Enums struct {
	State   MatrixxState   `wire:"1"`
	Status  Provisioning   `wire:"2"`
	History []MatrixxState `wire:"3"`
}

// TestSwitchesAreEnums checks that switch types are encoded as the numbers
// of their cases, as protobuf encodes enums.
func TestSwitchesAreEnums(t *testing.T) {
	value := Enums{
		State:   MatrixxStates.Active,
		Status:  Provisionings.Complete,
		History: []MatrixxState{MatrixxStates.Offer, MatrixxStates.Active},
	}
	b, err := grpc.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	want := []byte{
		0x08, 31, // State: 31
		0x10, 4, // Status: 4
		0x18, 1, 0x18, 31, // History: 1, 31
	}
	if !bytes.Equal(b, want) {
		t.Fatalf("got % x, want % x", b, want)
	}
	var decoded Enums
	if err := grpc.Unmarshal(b, &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded, value) {
		t.Errorf("got %+v, want %+v", decoded, value)
	}

	// packed, as protobuf encodes repeated enums by default.
	var packed Enums
	if err := grpc.Unmarshal([]byte{0x1a, 2, 1, 31}, &packed); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(packed.History, value.History) {
		t.Errorf("got %v from packed", packed.History)
	}

	// a number that names no case of a switch of names is dropped.
	var unknown Enums
	if err := grpc.Unmarshal([]byte{0x10, 3}, &unknown); err != nil {
		t.Fatal(err)
	}
	if unknown.Status.Raw() != "" {
		t.Errorf("got %q for an unknown number", unknown.Status.Raw())
	}
	// and a name that is no case is not encoded.
	b, err = grpc.Marshal(Enums{Status: xyz.Raw[Provisioning]("Nope")})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b, []byte{0x08, 0}) {
		t.Errorf("got % x", b)
	}
}
