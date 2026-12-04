package grpc_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/iqhive/runtime.link/api"
	"github.com/iqhive/runtime.link/api/grpc"
)

type SPID int32

type Subscriber struct {
	Number string   `wire:"1"`
	Name   string   `wire:"3"`
	Tags   []string `wire:"4"`
}

type Filter struct {
	Name  string `wire:"2"`
	Limit int32  `wire:"3"`
}

type Voicemail struct {
	api.Specification `grpc:"voicemailproto.VoicemailRPC"`

	Find   func(context.Context, Subscriber) (Subscriber, error)             `grpc:"FindVoicemail"`
	Lookup func(context.Context, SPID, string) (Subscriber, error)           `grpc:"Lookup(SPID=1,Number=2)"`
	Search func(context.Context, SPID, *Filter) ([]Subscriber, int32, error) `grpc:"Search(SPID=1,...)"`
	Delete func(context.Context, SPID, string) error                         `grpc:"Delete(SPID=1,Number=2)"`
	Wait   func(context.Context) error                                       `grpc:"Wait"`
	Fail   func(context.Context, string) error                               `grpc:"Fail"`
	Local  func(context.Context) error

	Admin struct {
		Reset func(context.Context) (bool, error) `grpc:"Reset"`
	} `grpc:"voicemailproto.AdminRPC"`
}

type notFound string

func (e notFound) Error() string   { return string(e) }
func (e notFound) StatusHTTP() int { return 404 }

type exhausted struct{}

func (exhausted) Error() string   { return "slow down" }
func (exhausted) StatusGRPC() int { return int(grpc.ResourceExhausted) }
func (exhausted) StatusHTTP() int { return 400 }

type detailed struct{}

func (detailed) Error() string             { return "with details" }
func (detailed) StatusGRPC() int           { return int(grpc.NotFound) }
func (detailed) StatusDetailsGRPC() []byte { return []byte{0x08, 0x05, 0x00, 0xff} }

func implementation(t *testing.T) Voicemail {
	var impl Voicemail
	impl.Find = func(ctx context.Context, s Subscriber) (Subscriber, error) {
		s.Name = "found " + s.Number
		return s, nil
	}
	impl.Lookup = func(ctx context.Context, spid SPID, number string) (Subscriber, error) {
		if number == "missing" {
			return Subscriber{}, notFound("no subscriber ü\n100%")
		}
		return Subscriber{Number: number, Name: "spid", Tags: []string{string(rune('0' + spid))}}, nil
	}
	impl.Search = func(ctx context.Context, spid SPID, filter *Filter) ([]Subscriber, int32, error) {
		if filter == nil {
			t.Error("filter was not allocated")
			return nil, 0, nil
		}
		var found []Subscriber
		for i := range filter.Limit {
			found = append(found, Subscriber{Name: filter.Name, Number: string(rune('a' + i))})
		}
		return found, int32(spid) * 10, nil
	}
	impl.Delete = func(ctx context.Context, spid SPID, number string) error { return nil }
	impl.Wait = func(ctx context.Context) error {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("the server was not given the deadline")
		}
		<-ctx.Done()
		return ctx.Err()
	}
	impl.Fail = func(ctx context.Context, kind string) error {
		switch kind {
		case "exhausted":
			return exhausted{}
		case "denied":
			return api.ErrAccessDenied
		case "detailed":
			return detailed{}
		}
		return errors.New(kind)
	}
	impl.Admin.Reset = func(ctx context.Context) (bool, error) { return true, nil }
	return impl
}

// serve serves impl over HTTP/2 without TLS, as gRPC clients connect.
func serve(t *testing.T, auth api.Auth[*http.Request], impl any) string {
	t.Helper()
	handler, err := grpc.Handler(auth, impl)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(handler)
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetHTTP1(true)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	t.Cleanup(server.Close)
	return server.URL
}

func codeOf(t *testing.T, err error) grpc.Code {
	t.Helper()
	var status *grpc.Status
	if !errors.As(err, &status) {
		t.Fatalf("expected a *grpc.Status, got %T %v", err, err)
	}
	return status.Code
}

func TestTransport(t *testing.T) {
	client := api.Import[Voicemail](grpc.API, serve(t, nil, implementation(t)), nil)
	ctx := context.Background()

	found, err := client.Find(ctx, Subscriber{Number: "6421", Tags: []string{"a", "b"}})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(found, Subscriber{Number: "6421", Name: "found 6421", Tags: []string{"a", "b"}}) {
		t.Fatalf("Find: %+v", found)
	}

	looked, err := client.Lookup(ctx, 3, "6421")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(looked, Subscriber{Number: "6421", Name: "spid", Tags: []string{"3"}}) {
		t.Fatalf("Lookup: %+v", looked)
	}

	list, total, err := client.Search(ctx, 2, &Filter{Name: "n", Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if total != 20 || !reflect.DeepEqual(list, []Subscriber{{Name: "n", Number: "a"}, {Name: "n", Number: "b"}}) {
		t.Fatalf("Search: %+v %d", list, total)
	}
	if _, _, err := client.Search(ctx, 2, nil); err != nil { // a nil filter is sent as empty.
		t.Fatal(err)
	}

	if err := client.Delete(ctx, 1, "6421"); err != nil {
		t.Fatal(err)
	}
	reset, err := client.Admin.Reset(ctx)
	if err != nil || !reset {
		t.Fatalf("Reset: %v %v", reset, err)
	}
	if client.Local != nil {
		t.Fatal("a function without a grpc tag was linked")
	}
}

func TestTransportErrors(t *testing.T) {
	client := api.Import[Voicemail](grpc.API, serve(t, nil, implementation(t)), nil)
	ctx := context.Background()

	_, err := client.Lookup(ctx, 1, "missing")
	if code := codeOf(t, err); code != grpc.NotFound {
		t.Fatalf("got %v", code)
	}
	if err.Error() != "no subscriber ü\n100%" {
		t.Fatalf("message %q", err.Error())
	}
	if status := err.(interface{ StatusHTTP() int }).StatusHTTP(); status != 404 {
		t.Fatalf("StatusHTTP %d", status)
	}
	for kind, want := range map[string]grpc.Code{
		"exhausted": grpc.ResourceExhausted, // StatusGRPC wins over StatusHTTP.
		"denied":    grpc.PermissionDenied,
		"other":     grpc.Unknown,
	} {
		if code := codeOf(t, client.Fail(ctx, kind)); code != want {
			t.Errorf("%s: got %v, want %v", kind, code, want)
		}
	}

	err = client.Fail(ctx, "detailed")
	var status *grpc.Status
	if !errors.As(err, &status) || status.Code != grpc.NotFound || !bytes.Equal(status.Details, []byte{0x08, 0x05, 0x00, 0xff}) {
		t.Fatalf("details: %#v", err)
	}
	if code := codeOf(t, client.Fail(ctx, "other")); code != grpc.Unknown {
		t.Fatalf("no details: %v", code)
	}

	timeout, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if code := codeOf(t, client.Wait(timeout)); code != grpc.DeadlineExceeded {
		t.Fatalf("Wait: %v", code)
	}
}

func TestTransportUnimplemented(t *testing.T) {
	impl := implementation(t)
	impl.Delete = nil
	type Other struct {
		api.Specification `grpc:"voicemailproto.VoicemailRPC"`
		Missing           func(context.Context) error `grpc:"Missing"`
	}
	url := serve(t, nil, impl)
	other := api.Import[Other](grpc.API, url, nil)
	if code := codeOf(t, other.Missing(context.Background())); code != grpc.Unimplemented {
		t.Fatalf("unknown method: %v", code)
	}
	client := api.Import[Voicemail](grpc.API, url, nil)
	if code := codeOf(t, client.Delete(context.Background(), 1, "x")); code != grpc.Unimplemented {
		t.Fatalf("nil function: %v", code)
	}
}

type auth struct{}

type refused struct{ status int }

func (e refused) Error() string   { return "refused" }
func (e refused) StatusHTTP() int { return e.status }

func (auth) Authenticate(ctx context.Context, r *http.Request, fn api.Function) (context.Context, error) {
	if r.Header.Get("Authorization") != "secret" {
		return ctx, refused{401}
	}
	return ctx, nil
}

func (auth) Authorize(ctx context.Context, r *http.Request, fn api.Function, args []reflect.Value) error {
	if fn.Name == "Delete" && args[0].Interface().(SPID) != 1 {
		return refused{403}
	}
	return nil
}

func (auth) Redact(ctx context.Context, err error) error {
	var r refused
	if errors.As(err, &r) {
		return err
	}
	return errors.New("redacted")
}

func TestTransportAuth(t *testing.T) {
	url := serve(t, auth{}, implementation(t))
	ctx := context.Background()

	anonymous := api.Import[Voicemail](grpc.API, url, nil)
	if code := codeOf(t, anonymous.Delete(ctx, 1, "x")); code != grpc.Unauthenticated {
		t.Fatalf("anonymous: %v", code)
	}
	client := api.Import[Voicemail](grpc.API, url, grpc.Header("Authorization", "secret"))
	if err := client.Delete(ctx, 1, "x"); err != nil {
		t.Fatal(err)
	}
	if code := codeOf(t, client.Delete(ctx, 2, "x")); code != grpc.PermissionDenied {
		t.Fatalf("unauthorized: %v", code)
	}
	err := client.Fail(ctx, "secret detail")
	if code := codeOf(t, err); code != grpc.Unknown || err.Error() != "redacted" {
		t.Fatalf("redact: %v %v", code, err)
	}
}

func TestTransportRejectsNonGRPC(t *testing.T) {
	url := serve(t, nil, implementation(t))
	path := url + "/voicemailproto.VoicemailRPC/FindVoicemail"

	resp, err := http.Post(path, "application/grpc", strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusHTTPVersionNotSupported {
		t.Fatalf("HTTP/1: %s", resp.Status)
	}

	h2c := &http.Client{Transport: &http.Transport{Protocols: new(http.Protocols)}}
	h2c.Transport.(*http.Transport).Protocols.SetUnencryptedHTTP2(true)
	resp, err = h2c.Post(path, "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("JSON: %s", resp.Status)
	}
}

func TestTransportInvalidAPIs(t *testing.T) {
	for name, impl := range map[string]any{
		"duplicate": &struct {
			api.Specification
			Fn func(context.Context, int32, int32) error `grpc:"Fn(1,1)"`
		}{},
		"overflowing": &struct {
			api.Specification
			Fn func(context.Context, int32) error `grpc:"Fn(1,2)"`
		}{},
		"syntax": &struct {
			api.Specification
			Fn func(context.Context, int32) error `grpc:"Fn(1"`
		}{},
		"streaming": &struct {
			api.Specification
			Fn func(context.Context) (chan int32, error) `grpc:"Fn"`
		}{},
		"same path": &struct {
			api.Specification
			A func(context.Context) error `grpc:"Fn"`
			B func(context.Context) error `grpc:"Fn"`
		}{},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := grpc.Handler(nil, impl); err == nil || !strings.HasPrefix(err.Error(), "grpc: ") {
				t.Fatalf("expected an error, got %v", err)
			}
		})
	}
}

// Failure is an error type that an API registers, which is encoded in, and
// decoded from, the details of a status.
type Failure struct {
	Code   int
	Reason string
}

func (f Failure) Error() string             { return f.Reason }
func (f Failure) StatusGRPC() int           { return f.Code }
func (f Failure) StatusDetailsGRPC() []byte { return []byte(f.Reason) }

func (f *Failure) UnmarshalStatusGRPC(code int, message string, details []byte) error {
	if len(details) == 0 {
		return errors.New("no details")
	}
	f.Code, f.Reason = code, string(details)
	return nil
}

type Failing struct {
	api.Specification `grpc:"failing.Failing"`
	api.Register[error, Failure]

	Fail func(context.Context, string) error `grpc:"Fail"`
}

func TestTransportDecodesRegisteredErrors(t *testing.T) {
	url := serve(t, nil, &Failing{Fail: func(ctx context.Context, reason string) error {
		if reason == "" {
			return errors.New("no reason") // answered without details.
		}
		return Failure{Code: int(grpc.FailedPrecondition), Reason: reason}
	}})
	client := api.Import[Failing](grpc.API, url, nil)
	err := client.Fail(context.Background(), "out of credit")
	var failure Failure
	if !errors.As(err, &failure) {
		t.Fatalf("expected a Failure, got %T %v", err, err)
	}
	if failure.Code != int(grpc.FailedPrecondition) || failure.Reason != "out of credit" {
		t.Errorf("got %+v", failure)
	}
	if code := codeOf(t, client.Fail(context.Background(), "")); code != grpc.Unknown {
		t.Errorf("a status without details should be returned as it is, got %v", code)
	}
}
