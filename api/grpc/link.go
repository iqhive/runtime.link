package grpc

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/iqhive/runtime.link/api"
)

// API implements the [api.Linker] interface, linking the functions of an API
// structure with grpc tags to the gRPC methods served at a host. The host is
// a URL such as http://localhost:50051 (for HTTP/2 without TLS) or
// https://example.com, or just an address, which is treated as http://. If the
// host is empty, the API's grpc host tag is used. If the client is nil, a
// client is used that supports HTTP/2 both with and without TLS (see
// [Header]).
//
// Calls fail with a [*Status], unless the API registers an error type (with
// api.Register[error, T]) that a pointer to which has the method
//
//	UnmarshalStatusGRPC(code int, message string, details []byte) error
//
// in which case a status that the server answers with is decoded into a T,
// which the call fails with (a status that T fails to decode is returned as
// it is).
var API api.Linker[string, *http.Client] = linker{}

type linker struct{}

// Link implements the [api.Linker] interface.
func (linker) Link(structure api.Structure, host string, client *http.Client) error {
	methods, err := methodsOf(structure)
	if err != nil {
		return err
	}
	if host == "" {
		host = structure.Host.Get("grpc")
	}
	if host != "" && !strings.Contains(host, "://") {
		host = "http://" + host
	}
	host = strings.TrimSuffix(host, "/")
	if client == nil {
		client = defaultClient
	}
	decode := errorDecoderFor(structure)
	for _, m := range methods {
		m.fn.Make(func(ctx context.Context, args []reflect.Value) ([]reflect.Value, error) {
			if host == "" {
				return nil, &Status{Code: Unavailable, Message: "no host to call " + m.path + " on"}
			}
			return m.call(ctx, client, host, args, decode)
		})
	}
	return nil
}

// statusDecoder is an error type that can be decoded from a gRPC status.
type statusDecoder interface {
	UnmarshalStatusGRPC(code int, message string, details []byte) error
}

var (
	errType           = reflect.TypeFor[error]()
	statusDecoderType = reflect.TypeFor[statusDecoder]()
)

// errorDecoderFor returns a function that decodes a status that a server
// answers a call with into the error type the API registers (with
// api.Register[error, T]), if it registers one, and a pointer to it has an
// UnmarshalStatusGRPC method, as the rest linker decodes an error body into
// it. A status that the type cannot decode is returned as it is.
func errorDecoderFor(structure api.Structure) func(*Status) error {
	types := structure.Instances[errType]
	if len(types) != 1 || !types[0].Implements(errType) || !reflect.PointerTo(types[0]).Implements(statusDecoderType) {
		return func(status *Status) error { return status }
	}
	rtype := types[0]
	return func(status *Status) error {
		ptr := reflect.New(rtype)
		if ptr.Interface().(statusDecoder).UnmarshalStatusGRPC(int(status.Code), status.Message, status.Details) != nil {
			return status
		}
		return ptr.Elem().Interface().(error)
	}
}

var defaultClient = newClient(nil)

// Header returns a client for [API] that sends the given header with each
// call (such as an Authorization header), and that supports HTTP/2 both with
// and without TLS.
func Header(name, value string) *http.Client {
	return newClient(map[string]string{name: value})
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (fn roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

func newClient(headers map[string]string) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Protocols = new(http.Protocols)
	transport.Protocols.SetHTTP2(true)
	transport.Protocols.SetUnencryptedHTTP2(true)
	if len(headers) == 0 {
		return &http.Client{Transport: transport}
	}
	return &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		return transport.RoundTrip(withHeaders(r, headers))
	})}
}

func (m method) call(ctx context.Context, client *http.Client, host string, args []reflect.Value, decode func(*Status) error) ([]reflect.Value, error) {
	body, err := m.request.encode(args)
	if err != nil {
		return nil, &Status{Code: Internal, Message: "encoding request: " + err.Error(), err: err}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, host+m.path, bytes.NewReader(appendFrame(nil, body)))
	if err != nil {
		return nil, &Status{Code: Internal, Message: err.Error(), err: err}
	}
	req.Header.Set("Content-Type", "application/grpc")
	req.Header.Set("Te", "trailers")
	req.Header.Set("User-Agent", "github.com/iqhive/runtime.link/api/grpc")
	if deadline, ok := ctx.Deadline(); ok {
		timeout := time.Until(deadline)
		if timeout <= 0 {
			return nil, &Status{Code: DeadlineExceeded, Message: context.DeadlineExceeded.Error(), err: context.DeadlineExceeded}
		}
		req.Header.Set("Grpc-Timeout", formatTimeout(timeout))
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, contextStatus(ctx, &Status{Code: Unavailable, Message: err.Error(), err: err})
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &Status{Code: codeForResponse(resp.StatusCode), Message: "unexpected HTTP status " + resp.Status}
	}
	if !isGRPC(resp.Header.Get("Content-Type")) {
		return nil, &Status{Code: Unknown, Message: "unexpected content type " + strconv.Quote(resp.Header.Get("Content-Type"))}
	}
	if status := statusIn(resp.Header); status != nil { // trailers-only.
		if status.Code != OK {
			return nil, decode(status)
		}
		return nil, &Status{Code: Internal, Message: "missing response message"}
	}
	msg, status := readFrame(resp.Body, resp.Header.Get("Grpc-Encoding"))
	if status != nil {
		return nil, contextStatus(ctx, status)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil { // trailers follow the body.
		return nil, contextStatus(ctx, &Status{Code: Internal, Message: "reading response: " + err.Error(), err: err})
	}
	status = statusIn(resp.Trailer)
	if status == nil {
		return nil, &Status{Code: Internal, Message: "response ended without a grpc-status"}
	}
	if status.Code != OK {
		return nil, decode(status)
	}
	if msg == nil {
		return nil, &Status{Code: Internal, Message: "missing response message"}
	}
	results := m.response.zero()
	if err := m.response.decode(msg, results); err != nil {
		return nil, &Status{Code: Internal, Message: "decoding response: " + err.Error(), err: err}
	}
	return results, nil
}

// statusIn returns the status in the given headers or trailers, if any.
func statusIn(header http.Header) *Status {
	value := header.Get("Grpc-Status")
	if value == "" {
		return nil
	}
	code, err := strconv.Atoi(value)
	if err != nil {
		return &Status{Code: Unknown, Message: "invalid grpc-status " + strconv.Quote(value)}
	}
	status := &Status{Code: Code(code), Message: decodeStatusMessage(header.Get("Grpc-Message"))}
	if details := header.Get("Grpc-Status-Details-Bin"); details != "" {
		// binary headers may be sent with or without padding.
		status.Details, _ = base64.RawStdEncoding.DecodeString(strings.TrimRight(details, "="))
	}
	return status
}

// contextStatus reports a failure caused by the context ending as such.
func contextStatus(ctx context.Context, status *Status) *Status {
	switch err := ctx.Err(); {
	case errors.Is(err, context.DeadlineExceeded):
		return &Status{Code: DeadlineExceeded, Message: err.Error(), err: err}
	case errors.Is(err, context.Canceled):
		return &Status{Code: Canceled, Message: err.Error(), err: err}
	}
	return status
}

// withHeaders returns a copy of req with the headers set, unless req is a
// redirect that left the scheme and host it was first sent to, which must not
// be handed the credentials the headers carry. The request itself is not
// modified, as a RoundTripper must not.
func withHeaders(req *http.Request, headers map[string]string) *http.Request {
	first := req
	for first.Response != nil && first.Response.Request != nil {
		first = first.Response.Request
	}
	if first.URL.Scheme != req.URL.Scheme || !strings.EqualFold(first.URL.Host, req.URL.Host) {
		return req
	}
	req = req.Clone(req.Context())
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	return req
}
