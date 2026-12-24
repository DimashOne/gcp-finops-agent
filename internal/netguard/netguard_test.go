package netguard

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestIsLoopback(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:8080": true, "localhost:80": true, "[::1]:80": true,
		":8080": false, "0.0.0.0:8080": false, "192.168.1.5:80": false, "127.0.0.1.evil.example:80": false, "bad": false,
	} {
		if got := IsLoopback(addr); got != want {
			t.Errorf("IsLoopback(%q) = %v", addr, got)
		}
	}
}

func TestProtect(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	cases := []struct {
		name, listen, host, origin string
		want                       int
	}{
		{"local browser", "127.0.0.1:8080", "127.0.0.1:8080", "http://127.0.0.1:8080", 200},
		{"local CLI", "127.0.0.1:8080", "localhost:8080", "", 200},
		{"cross-site post", "127.0.0.1:8080", "127.0.0.1:8080", "https://evil.example", 403},
		{"DNS rebinding", "127.0.0.1:8080", "evil.example:8080", "http://evil.example:8080", 403},
		{"public listener", "0.0.0.0:8080", "finops.example", "https://finops.example", 200},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodPost, "/api/chat", nil)
		r.Host = c.host
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		rec := httptest.NewRecorder()
		Protect(c.listen, ok).ServeHTTP(rec, r)
		if rec.Code != c.want {
			t.Errorf("%s: %d, want %d", c.name, rec.Code, c.want)
		}
	}
}
