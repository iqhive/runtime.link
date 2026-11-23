package fmts_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/iqhive/runtime.link/api"
	"github.com/iqhive/runtime.link/api/fmts"
)

func TestFormats(t *testing.T) {
	var FMT = api.Import[struct {
		api.Specification

		Parser func(string) any

		Default   func(string) string                         `fmts:"%v"`
		ColonPair func(string, string) string                 `fmts:"%v:%v"`
		SlashQuad func(string, string, string, string) string `fmts:"%v/%v/%v/%v"`

		ParseDefault   func(string) (string, error)                         `fmts:"%v"`
		ParseColonPair func(string) (string, string, error)                 `fmts:"%v:%v"`
		ParseSlashQuad func(string) (string, string, string, string, error) `fmts:"%v/%v/%v/%v"`
	}](fmts.API, fmt.Sprintf, func(value, format string, into ...any) (int, error) {
		pattern := regexp.MustCompile(strings.ReplaceAll(regexp.QuoteMeta(format), "%v", "(.*)"))
		matches := pattern.FindStringSubmatch(value)
		if len(matches) == 0 {
			return 0, fmt.Errorf("no match")
		}
		var done int
		for i, match := range matches[1:] {
			c, err := fmt.Sscan(match, into[i])
			if err != nil {
				return done, err
			}
			done += c
		}
		return done, nil
	})

	if FMT.ColonPair("a", "b") != "a:b" {
		t.Error("FMT.ColonPair failed")
	}
	if FMT.SlashQuad("a", "b", "c", "d") != "a/b/c/d" {
		t.Error("FMT.SlashQuad failed")
	}

	switch parser := FMT.Parser("a:b").(type) {
	case func() (string, string, error):
		a, b, err := parser()
		if err != nil {
			t.Error("FMT.Parse failed", err)
		}
		if a != "a" || b != "b" {
			t.Error("FMT.Parse failed", a, b)
		}
	default:
		t.Error("FMT.Parse failed", reflect.TypeOf(parser))
	}

	switch parser := FMT.Parser("a/b/c/d").(type) {
	case func() (string, string, string, string, error):
		a, b, c, d, err := parser()
		if err != nil {
			t.Error("FMT.Parse failed", err)
		}
		if a != "a" || b != "b" || c != "c" || d != "d" {
			t.Error("FMT.Parse failed", a, b, c, d)
		}
	default:
		t.Error("FMT.Parse failed", reflect.TypeOf(parser))
	}
}

func scan(value, format string, into ...any) (int, error) {
	pattern := regexp.MustCompile("^" + strings.ReplaceAll(regexp.QuoteMeta(format), "%v", "(.*)") + "$")
	matches := pattern.FindStringSubmatch(value)
	if len(matches) == 0 {
		return 0, errors.New("no match")
	}
	var done int
	for i, match := range matches[1:] {
		c, err := fmt.Sscan(match, into[i])
		if err != nil {
			return done, err
		}
		done += c
	}
	return done, nil
}

// A parser with a single format to choose from has always returned it, so
// callers can assert its type, and the format reports a value it cannot scan.
func TestParserWithOneFormatAlwaysReturnsIt(t *testing.T) {
	F := api.Import[struct {
		api.Specification
		Parser func(string) any
		Colon  func(string) (string, string, error) `fmts:"%v:%v"`
	}](fmts.API, fmt.Sprintf, scan)

	parser, ok := F.Parser("no-separator-here").(func() (string, string, error))
	if !ok {
		t.Fatal("selected no parser")
	}
	if _, _, err := parser(); err == nil {
		t.Error("the format scanned a value without its separator")
	}
	if _, ok := F.Parser("a:b").(func() (string, string, error)); !ok {
		t.Errorf("a:b selected no parser")
	}
}

// A format that does not match a value has always ranked with a catch-all,
// so the two tie and no parser is returned.
func TestParserCatchAllTiesWithFormatsThatDoNotMatch(t *testing.T) {
	F := api.Import[struct {
		api.Specification
		Parser  func(string) any
		Default func(string) (string, error)         `fmts:"%v"`
		Colon   func(string) (string, string, error) `fmts:"%v:%v"`
	}](fmts.API, fmt.Sprintf, scan)

	if got := F.Parser("plain"); got != nil {
		t.Errorf("selected a parser: %T", got)
	}
	if _, ok := F.Parser("a:b").(func() (string, string, error)); !ok {
		t.Error("a catch-all must lose to a format that matches more of the value")
	}
}

func TestParserAmbiguousCatchAlls(t *testing.T) {
	F := api.Import[struct {
		api.Specification
		Parser func(string) any
		First  func(string) (string, error) `fmts:"%v"`
		Second func(string) (int, error)    `fmts:"%v"`
	}](fmts.API, fmt.Sprintf, scan)

	if got := F.Parser("1"); got != nil {
		t.Errorf("selected one of two equal parsers: %T", got)
	}
}

func TestParserInNamespace(t *testing.T) {
	var F struct {
		api.Specification
		Sub struct {
			Parser func(string) any
			Colon  func(string) (string, string, error) `fmts:"%v:%v"`
			Format func(string, string) string          `fmts:"%v:%v"`
		}
	}
	if err := fmts.API.Link(api.StructureOf(&F), fmt.Sprintf, scan); err != nil {
		t.Fatal(err)
	}
	if _, ok := F.Sub.Parser("a:b").(func() (string, string, error)); !ok {
		t.Error("a parser in a namespace found no candidates")
	}
	if got := F.Sub.Format("a", "b"); got != "a:b" {
		t.Errorf("got %q", got)
	}
}

// A function in a namespace that cannot be linked has always been left nil
// without failing the link, so an API that never calls it still links.
func TestLinkLeavesBadFunctionInNamespaceUnlinked(t *testing.T) {
	var Nested struct {
		api.Specification
		Good func(string) string `fmts:"<%v>"`
		Sub  struct {
			Deeper struct {
				Bad func(string) int `fmts:"%v"`
			}
		}
	}
	if err := fmts.API.Link(api.StructureOf(&Nested), fmt.Sprintf, scan); err != nil {
		t.Fatal(err)
	}
	if got := Nested.Good("a"); got != "<a>" {
		t.Errorf("got %q", got)
	}
	if Nested.Sub.Deeper.Bad != nil {
		t.Error("the function was linked")
	}

	var Top struct {
		api.Specification
		Bad func(string) int `fmts:"%v"`
	}
	if err := fmts.API.Link(api.StructureOf(&Top), fmt.Sprintf, scan); err == nil {
		t.Error("a function at the top was left nil with no error")
	}
}

func TestParserUsesSeparatorOrder(t *testing.T) {
	F := api.Import[struct {
		api.Specification
		Parser     func(string) any
		ColonFirst func(string) (int, int, int, error) `fmts:"%v:%v/%v"`
		SlashFirst func(string) (int, int, int, error) `fmts:"%v/%v:%v"`
	}](fmts.API, fmt.Sprintf, fmt.Sscanf)
	for _, input := range []string{"1:2/3", "1/2:3"} {
		parser, ok := F.Parser(input).(func() (int, int, int, error))
		if !ok {
			t.Errorf("no parser for %q", input)
			continue
		}
		if a, b, c, err := parser(); a != 1 || b != 2 || c != 3 || err != nil {
			t.Errorf("parsed %q as %d %d %d, %v", input, a, b, c, err)
		}
	}
}

func TestParserSeparatesAffixesFromDelimiters(t *testing.T) {
	F := api.Import[struct {
		api.Specification
		Parser  func(string) any
		Bounded func(string) (int, int, error) `fmts:"/%v/%v/"`
		Default func(string) (string, error)   `fmts:"%v"`
	}](fmts.API, fmt.Sprintf, fmt.Sscanf)
	parser, ok := F.Parser("/1/2/").(func() (int, int, error))
	if !ok {
		t.Fatal("no parser for /1/2/")
	}
	if a, b, err := parser(); a != 1 || b != 2 || err != nil {
		t.Fatalf("parsed %d %d, %v", a, b, err)
	}
	if got := F.Parser("/1/2/3/"); got != nil {
		t.Fatalf("selected %T with an extra delimiter", got)
	}
}

func TestParserAcceptsContext(t *testing.T) {
	var F struct {
		api.Specification
		Parser func(context.Context, string) any
		Value  func(context.Context, string) (int, error) `fmts:"value=%v"`
	}
	if err := fmts.API.Link(api.StructureOf(&F), fmt.Sprintf, fmt.Sscanf); err != nil {
		t.Fatal(err)
	}
	if n, err := F.Value(t.Context(), "value=7"); err != nil || n != 7 {
		t.Fatalf("direct parser returned %d, %v", n, err)
	}
	type key struct{}
	ctx := context.WithValue(t.Context(), key{}, 42)
	// The selected function must receive the selector's calling context.
	F.Value = func(ctx context.Context, _ string) (int, error) { return ctx.Value(key{}).(int), nil }
	parser, ok := F.Parser(ctx, "value=7").(func() (int, error))
	if !ok {
		t.Fatal("no parser for value=7")
	}
	if n, err := parser(); err != nil || n != 42 {
		t.Fatalf("selected parser returned %d, %v", n, err)
	}
}

func TestParserWithOverlappingDelimiterNames(t *testing.T) {
	F := api.Import[struct {
		api.Specification
		Parser func(string) any
		Mixed  func(string) (int, int, int, error) `fmts:"%v::%v:%v"`
		Single func(string) (int, int, error)      `fmts:"%v:%v"`
	}](fmts.API, fmt.Sprintf, fmt.Sscanf)
	parser, ok := F.Parser("1::2:3").(func() (int, int, int, error))
	if !ok {
		t.Fatal("no parser for 1::2:3")
	}
	if a, b, c, err := parser(); a != 1 || b != 2 || c != 3 || err != nil {
		t.Fatalf("parsed %d %d %d, %v", a, b, c, err)
	}
}
