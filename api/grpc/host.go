package grpc

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"

	"github.com/iqhive/runtime.link/api"
)

// Handler returns a [http.Handler] that serves the functions of impl with grpc
// tags as gRPC methods. gRPC requires HTTP/2, so the handler must be served by
// a [http.Server] that supports it, either over TLS or, for clients that
// connect without TLS, with [http.Protocols.SetUnencryptedHTTP2]. If auth is
// nil, calls will not require any authentication.
func Handler(auth api.Auth[*http.Request], impl any) (http.Handler, error) {
	methods, err := methodsOf(api.StructureOf(impl))
	if err != nil {
		return nil, err
	}
	h := &handler{auth: auth, methods: make(map[string]method, len(methods))}
	for _, m := range methods {
		if _, ok := h.methods[m.path]; ok {
			return nil, errors.New("grpc: " + m.path + " is served by more than one function")
		}
		h.methods[m.path] = m
	}
	return h, nil
}

// ListenAndServe serves the functions of impl with grpc tags as gRPC methods
// on the given TCP address, over HTTP/2 without TLS. If auth is nil, calls
// will not require any authentication.
func ListenAndServe(addr string, auth api.Auth[*http.Request], impl any) error {
	handler, err := Handler(auth, impl)
	if err != nil {
		return err
	}
	server := &http.Server{Addr: addr, Handler: handler, Protocols: new(http.Protocols)}
	server.Protocols.SetHTTP1(true) // to answer HTTP/1 requests with an error.
	server.Protocols.SetUnencryptedHTTP2(true)
	return server.ListenAndServe()
}

type handler struct {
	auth    api.Auth[*http.Request]
	methods map[string]method
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "gRPC requires POST", http.StatusMethodNotAllowed)
		return
	}
	if r.ProtoMajor != 2 {
		http.Error(w, "gRPC requires HTTP/2", http.StatusHTTPVersionNotSupported)
		return
	}
	if !isGRPC(r.Header.Get("Content-Type")) {
		http.Error(w, "unsupported content type "+strconv.Quote(r.Header.Get("Content-Type")), http.StatusUnsupportedMediaType)
		return
	}
	defer r.Body.Close()
	ctx := r.Context()
	if timeout := r.Header.Get("Grpc-Timeout"); timeout != "" {
		d, ok := parseTimeout(timeout)
		if !ok {
			writeStatus(w, Internal, "invalid grpc-timeout "+strconv.Quote(timeout))
			return
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d)
		defer cancel()
	}
	m, ok := h.methods[r.URL.Path]
	if !ok {
		writeStatus(w, Unimplemented, "unknown method "+r.URL.Path)
		return
	}
	fail := func(ctx context.Context, err error) {
		if h.auth != nil {
			err = h.auth.Redact(ctx, err)
		}
		if err == nil {
			writeStatus(w, Internal, "internal error")
			return
		}
		code, message := statusOf(ctx, m.fn, err)
		if details := detailsOf(err); details != nil {
			w.Header().Set("Grpc-Status-Details-Bin", base64.RawStdEncoding.EncodeToString(details))
		}
		writeStatus(w, code, message)
	}
	if h.auth != nil {
		authenticated, err := h.auth.Authenticate(ctx, r, m.fn)
		if authenticated != nil {
			ctx = authenticated
		}
		if err != nil {
			fail(ctx, err)
			return
		}
	}
	msg, status := readFrame(r.Body, r.Header.Get("Grpc-Encoding"))
	if status != nil {
		writeStatus(w, status.Code, status.Message)
		return
	}
	if msg == nil {
		writeStatus(w, Internal, "missing request message")
		return
	}
	args := m.request.zero()
	if err := m.request.decode(msg, args); err != nil {
		fail(ctx, &api.TransportError{Err: err})
		return
	}
	if h.auth != nil {
		if err := h.auth.Authorize(ctx, r, m.fn, args); err != nil {
			fail(ctx, err)
			return
		}
	}
	results, err := m.fn.Call(ctx, args)
	if err != nil {
		fail(ctx, err)
		return
	}
	body, err := m.response.encode(results)
	if err != nil {
		fail(ctx, err)
		return
	}
	w.Header().Set("Content-Type", "application/grpc")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(appendFrame(nil, body)); err != nil {
		return // the client has gone.
	}
	w.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
}

// writeStatus answers a call with a status and no message, as a
// trailers-only response.
func writeStatus(w http.ResponseWriter, code Code, message string) {
	header := w.Header()
	header.Set("Content-Type", "application/grpc")
	header.Set("Grpc-Status", strconv.Itoa(int(code)))
	if message != "" {
		header.Set("Grpc-Message", encodeStatusMessage(message))
	}
	w.WriteHeader(http.StatusOK)
}
