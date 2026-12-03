package xyz_test

import (
	"encoding/json"
	"testing"

	"runtime.link/xyz"
)

func TestSwitch(t *testing.T) {
	type Animal xyz.Switch[int, struct {
		Cat Animal
		Dog Animal
	}]
	var Animals = xyz.AccessorFor(Animal.Values)

	var animal = Animals.Cat

	if animal.String() != "Cat" {
		t.Fatal("unexpected value")
	}

	switch animal {
	case Animals.Cat:
	case Animals.Dog:
		t.Fatal("unexpected value")
	default:
		t.Fatal("unexpected value")
	}

	var decoded Animal
	if err := decoded.UnmarshalJSON([]byte(`"Dog"`)); err != nil {
		t.Fatal(err)
	}
	if decoded != Animals.Dog {
		t.Fatal("unexpected value")
	}
}

func TestSwitchWireNumbers(t *testing.T) {
	type State xyz.Switch[int32, struct {
		Unknown State
		Active  State `json:"ACTIVE" wire:"31"`
		Offer   State `wire:"1"`
	}]
	var States = xyz.AccessorFor(State.Values)
	if States.Active.Raw() != 31 || States.Offer.Raw() != 1 || States.Unknown.Raw() != 0 {
		t.Fatalf("unexpected values %v %v %v", States.Unknown.Raw(), States.Active.Raw(), States.Offer.Raw())
	}
	b, err := json.Marshal(States.Active)
	if err != nil || string(b) != `"ACTIVE"` {
		t.Fatalf("got %s, %v", b, err)
	}
	var state State
	if err := json.Unmarshal([]byte(`"ACTIVE"`), &state); err != nil || state != States.Active {
		t.Fatalf("got %v, %v", state.Raw(), err)
	}
	if err := json.Unmarshal([]byte(`1`), &state); err != nil || state != States.Offer {
		t.Fatalf("got %v, %v", state.Raw(), err)
	}
	if n, ok := States.Active.EnumNumber(); !ok || n != 31 {
		t.Errorf("EnumNumber = %v, %v", n, ok)
	}
	if !state.SetEnumNumber(99) || state.Raw() != 99 {
		t.Errorf("numeric storage should hold any number, got %v", state.Raw())
	}

	type Status xyz.Switch[string, struct {
		Pending  Status `wire:"1"`
		Complete Status `wire:"4"`
	}]
	var Statuses = xyz.AccessorFor(Status.Values)
	if Statuses.Complete.Raw() != "Complete" {
		t.Fatalf("string storage should hold names, got %q", Statuses.Complete.Raw())
	}
	if n, ok := Statuses.Complete.EnumNumber(); !ok || n != 4 {
		t.Errorf("EnumNumber = %v, %v", n, ok)
	}
	var status Status
	if !status.SetEnumNumber(4) || status != Statuses.Complete {
		t.Errorf("SetEnumNumber(4) = %q", status.Raw())
	}
	if status.SetEnumNumber(2) {
		t.Error("string storage cannot hold an unnamed number")
	}
}
