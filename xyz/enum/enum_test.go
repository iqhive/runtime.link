package enum_test

import (
	"testing"

	"runtime.link/xyz/enum"
)

func TestEnum(t *testing.T) {
	type Animal string
	var Animals = enum.Register[Animal, struct {
		Dog Animal
		Cat Animal
	}]()

	if Animals.Dog != "Dog" {
		t.Errorf("Expected Dog to be 'Dog', got '%s'", Animals.Dog)
	}
	if Animals.Cat != "Cat" {
		t.Errorf("Expected Cat to be 'Cat', got '%s'", Animals.Cat)
	}

	if err := enum.Validate(Animals.Dog); err != nil {
		t.Errorf("expected Dog to be valid, got %v", err)
	}
	if err := enum.Validate(Animal("Fish")); err == nil {
		t.Errorf("expected Fish to be invalid, got nil error")
	}

	// A string type that was never registered has no known value set, so
	// validating it is itself an error.
	type Unregistered string
	if err := enum.Validate(Unregistered("anything")); err == nil {
		t.Errorf("expected unregistered type to error, got nil")
	}
	// Non-string values are never registered enums.
	if err := enum.Validate(42); err == nil {
		t.Errorf("expected non-string to error, got nil")
	}

	// ValuesJSON returns the value names, JSON-encoded, in declaration order.
	values := enum.ValuesJSON(Animals.Dog)
	if len(values) != 2 {
		t.Fatalf("expected 2 values, got %d", len(values))
	}
	if string(values[0]) != `"Dog"` || string(values[1]) != `"Cat"` {
		t.Errorf("unexpected values order: %q, %q", values[0], values[1])
	}
	// An unregistered type has no values.
	if enum.ValuesJSON(Unregistered("x")) != nil {
		t.Errorf("expected nil values for unregistered type")
	}
}

func TestIntegerEnum(t *testing.T) {
	type Status int32
	var Statuses = enum.Register[Status, struct {
		Unknown   Status
		Pending   Status
		Active    Status `wire:"31"`
		Suspended Status `wire:"32"`
	}]()
	if Statuses.Unknown != 0 || Statuses.Pending != 1 || Statuses.Active != 31 || Statuses.Suspended != 32 {
		t.Fatalf("unexpected values %+v", Statuses)
	}
	if !enum.Is(Statuses.Active) {
		t.Error("expected Status to be an enum")
	}
	if err := enum.Validate(Status(31)); err != nil {
		t.Errorf("expected 31 to be valid, got %v", err)
	}
	if err := enum.Validate(Status(2)); err == nil {
		t.Error("expected 2 to be invalid")
	}
	if err := enum.Validate(int32(0)); err == nil {
		t.Error("expected an unregistered integer type to error")
	}
	values := enum.ValuesJSON(Statuses.Unknown)
	if len(values) != 4 || string(values[0]) != "0" || string(values[2]) != "31" {
		t.Errorf("unexpected values %q", values)
	}

	type Code uint8
	var Codes = enum.Register[Code, struct {
		OK  Code
		Bad Code `wire:"255"`
	}]()
	if Codes.Bad != 255 || enum.Validate(Code(255)) != nil {
		t.Errorf("unexpected unsigned values %+v", Codes)
	}
}

func TestRegisterPanics(t *testing.T) {
	type Small int8
	type Repeated int
	for name, register := range map[string]func(){
		"overflow": func() {
			enum.Register[Small, struct {
				Big Small `wire:"300"`
			}]()
		},
		"repeat": func() {
			enum.Register[Repeated, struct {
				A Repeated `wire:"1"`
				B Repeated
			}]()
		},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Error("expected a panic")
				}
			}()
			register()
		})
	}
}
