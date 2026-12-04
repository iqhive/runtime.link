package grpc

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/iqhive/runtime.link/api"
	api_http "github.com/iqhive/runtime.link/api/internal/http"
)

// Code is a gRPC status code.
type Code int

// gRPC status codes, see https://grpc.io/docs/guides/status-codes/
const (
	OK                 Code = 0
	Canceled           Code = 1
	Unknown            Code = 2
	InvalidArgument    Code = 3
	DeadlineExceeded   Code = 4
	NotFound           Code = 5
	AlreadyExists      Code = 6
	PermissionDenied   Code = 7
	ResourceExhausted  Code = 8
	FailedPrecondition Code = 9
	Aborted            Code = 10
	OutOfRange         Code = 11
	Unimplemented      Code = 12
	Internal           Code = 13
	Unavailable        Code = 14
	DataLoss           Code = 15
	Unauthenticated    Code = 16
)

var codeNames = [...]string{
	"OK", "CANCELLED", "UNKNOWN", "INVALID_ARGUMENT", "DEADLINE_EXCEEDED", "NOT_FOUND",
	"ALREADY_EXISTS", "PERMISSION_DENIED", "RESOURCE_EXHAUSTED", "FAILED_PRECONDITION",
	"ABORTED", "OUT_OF_RANGE", "UNIMPLEMENTED", "INTERNAL", "UNAVAILABLE", "DATA_LOSS",
	"UNAUTHENTICATED",
}

// String returns the canonical name of the code, such as NOT_FOUND.
func (c Code) String() string {
	if c >= 0 && int(c) < len(codeNames) {
		return codeNames[c]
	}
	return "CODE(" + strconv.Itoa(int(c)) + ")"
}

// parseCode parses a code given by number or by its canonical name.
func parseCode(s string) (Code, bool) {
	s = strings.TrimSpace(s)
	if n, err := strconv.Atoi(s); err == nil {
		return Code(n), n >= 0 && n < len(codeNames)
	}
	for i, name := range codeNames {
		if strings.EqualFold(s, name) {
			return Code(i), true
		}
	}
	return 0, false
}

// StatusHTTP returns the HTTP status that corresponds to the code.
func (c Code) StatusHTTP() int {
	switch c {
	case OK:
		return http.StatusOK
	case Canceled:
		return 499
	case InvalidArgument, FailedPrecondition, OutOfRange:
		return http.StatusBadRequest
	case DeadlineExceeded:
		return http.StatusGatewayTimeout
	case NotFound:
		return http.StatusNotFound
	case AlreadyExists, Aborted:
		return http.StatusConflict
	case PermissionDenied:
		return http.StatusForbidden
	case Unauthenticated:
		return http.StatusUnauthorized
	case ResourceExhausted:
		return http.StatusTooManyRequests
	case Unimplemented:
		return http.StatusNotImplemented
	case Unavailable:
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}

// codeForHTTP returns the code a server reports for an error that has the
// given HTTP status.
func codeForHTTP(status int) Code {
	switch status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return InvalidArgument
	case http.StatusUnauthorized:
		return Unauthenticated
	case http.StatusForbidden:
		return PermissionDenied
	case http.StatusNotFound, http.StatusGone:
		return NotFound
	case http.StatusConflict:
		return AlreadyExists
	case http.StatusPreconditionFailed:
		return FailedPrecondition
	case http.StatusRequestEntityTooLarge, http.StatusTooManyRequests:
		return ResourceExhausted
	case 499:
		return Canceled
	case http.StatusNotImplemented:
		return Unimplemented
	case http.StatusBadGateway, http.StatusServiceUnavailable:
		return Unavailable
	case http.StatusGatewayTimeout:
		return DeadlineExceeded
	case http.StatusInternalServerError:
		return Internal
	}
	return Unknown
}

// codeForResponse returns the code a client reports for a response that is
// not a gRPC response, as the gRPC specification maps them.
func codeForResponse(status int) Code {
	switch status {
	case http.StatusBadRequest:
		return Internal
	case http.StatusUnauthorized:
		return Unauthenticated
	case http.StatusForbidden:
		return PermissionDenied
	case http.StatusNotFound:
		return Unimplemented
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return Unavailable
	}
	return Unknown
}

// Status is the error returned by a gRPC call that did not succeed.
type Status struct {
	Code    Code
	Message string

	// Details is the serialized google.rpc.Status sent with the status in
	// the grpc-status-details-bin header, if any, which carries the
	// error details of the server's gRPC implementation.
	Details []byte

	err error // the transport failure behind the status, if any.
}

func (s *Status) Error() string {
	if s.Message == "" {
		return s.Code.String()
	}
	return s.Message
}

// StatusGRPC returns the gRPC status code.
func (s *Status) StatusGRPC() int { return int(s.Code) }

// StatusHTTP returns the HTTP status that corresponds to the code.
func (s *Status) StatusHTTP() int { return s.Code.StatusHTTP() }

// StatusDetailsGRPC returns the serialized google.rpc.Status of the call.
func (s *Status) StatusDetailsGRPC() []byte { return s.Details }

func (s *Status) Unwrap() error { return s.err }

// detailsOf returns the serialized google.rpc.Status an error provides with
// a StatusDetailsGRPC() []byte method, to send in grpc-status-details-bin.
func detailsOf(err error) []byte {
	var details interface{ StatusDetailsGRPC() []byte }
	if errors.As(err, &details) {
		return details.StatusDetailsGRPC()
	}
	return nil
}

// statusOf returns the status a server answers err with. An error can choose
// its code with a StatusGRPC() int method, or by matching a [api.Scenario]
// with a grpc tag (a code number or name), otherwise it is derived from the
// HTTP status of the error.
func statusOf(ctx context.Context, fn api.Function, err error) (Code, string) {
	message := err.Error()
	if errors.Is(err, api_http.ErrNotImplemented) {
		return Unimplemented, "not implemented"
	}
	var explicit interface{ StatusGRPC() int }
	if errors.As(err, &explicit) {
		return Code(explicit.StatusGRPC()), message
	}
	for _, scenario := range fn.Root.Scenarios {
		if scenario.Test == nil || !scenario.Test(err) {
			continue
		}
		if scenario.Text != "" {
			message = scenario.Text
		}
		if code, ok := parseCode(scenario.Tags.Get("grpc")); ok {
			return code, message
		}
		if status, err := strconv.Atoi(scenario.Tags.Get("http")); err == nil {
			return codeForHTTP(status), message
		}
		break
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return DeadlineExceeded, message
	case errors.Is(err, context.Canceled):
		return Canceled, message
	}
	var status api_http.WithStatus
	if errors.As(err, &status) {
		return codeForHTTP(status.StatusHTTP()), message
	}
	return Unknown, message
}

// encodeStatusMessage percent-encodes a grpc-message, as the gRPC protocol requires.
func encodeStatusMessage(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c > 0x7e || c == '%' {
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&0xf])
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

// decodeStatusMessage percent-decodes a grpc-message, leaving any malformed
// escapes as they are.
func decodeStatusMessage(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
				b.WriteByte(byte(v))
				i += 2
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
