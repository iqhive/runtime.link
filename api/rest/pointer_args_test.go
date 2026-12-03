package rest_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/iqhive/runtime.link/api"
	"github.com/iqhive/runtime.link/api/rest"
)

type pointerSearch struct {
	SPID     string `json:"SPID"`
	Customer string `json:"CustomerUUID"`
	Status   string `json:"Status"`
}

type pointerArgsAPI struct {
	api.Specification

	Search func(context.Context, *pointerSearch) (string, error) `rest:"GET /api/{SPID}/customer/{CustomerUUID}/search?%v"`
}

// TestPointerArgumentFromPathAndQuery pins that a struct pointer argument with
// no body to decode is allocated and filled from its path and query, rather
// than panicking (reflect.Value.Addr of unaddressable value) on the nil
// pointer.
func TestPointerArgumentFromPathAndQuery(t *testing.T) {
	echo := func(ctx context.Context, s *pointerSearch) (string, error) {
		return s.SPID + "/" + s.Customer + "/" + s.Status, nil
	}
	handler, err := rest.Handler(nil, pointerArgsAPI{Search: echo})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ method, target, want string }{
		{http.MethodGet, "/api/2/customer/abc/search?SPID=2&CustomerUUID=abc&Status=open", "2/abc/open"},
		{http.MethodGet, "/api/2/customer/abc/search", "2/abc/"},
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.target, nil))
		body, _ := io.ReadAll(rec.Body)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s: status %d: %s", tc.method, tc.target, rec.Code, body)
		}
		if got := string(body); got != tc.want {
			t.Errorf("%s %s: got %q, want %q", tc.method, tc.target, got, tc.want)
		}
	}
}
