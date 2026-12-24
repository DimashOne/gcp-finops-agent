package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"gcp-finops-agent/internal/tools/costdata"
)

func TestLiveDataNeedsLoopbackOrIAP(t *testing.T) {
	const audience = "/projects/1/locations/europe-west2/services/finops"
	live := &costdata.Export{}
	ok := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	for _, tc := range []struct {
		addr, audience string
		open           bool
		export         *costdata.Export
		starts         bool
		status         int // without an IAP assertion
	}{
		{"127.0.0.1:8080", "", false, live, true, 200},
		{"0.0.0.0:8080", "", false, nil, false, 0},
		{"0.0.0.0:8080", "", true, nil, true, 200},
		{"0.0.0.0:8080", "", true, live, false, 0},
		{"0.0.0.0:8080", "", false, live, false, 0},
		{"0.0.0.0:8080", "not-an-audience", false, live, false, 0},
		{"0.0.0.0:8080", audience, false, live, true, 401},
		{"0.0.0.0:8080", audience, true, nil, true, 401},
	} {
		h, err := protect(tc.addr, tc.audience, tc.open, tc.export, ok)
		if (err == nil) != tc.starts {
			t.Errorf("%+v: err = %v", tc, err)
			continue
		}
		if err != nil {
			continue
		}
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Errorf("%+v: got %d", tc, rec.Code)
		}
	}
}
