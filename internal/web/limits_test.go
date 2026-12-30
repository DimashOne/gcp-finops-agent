package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gcp-finops-agent/internal/agent"
	"gcp-finops-agent/internal/netguard"
)

func TestQuotaIsPerUser(t *testing.T) {
	h := newQuota(1, 2, 1).limit(func(http.ResponseWriter, *http.Request) {})
	call := func(user string) int {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.RemoteAddr = "127.0.0.1:5000"
		if user == "remote" {
			req.RemoteAddr = "203.0.113.7:5000"
		} else if user != "" {
			req = req.WithContext(netguard.WithUser(req.Context(), netguard.User{ID: user}))
		}
		rec := httptest.NewRecorder()
		h(rec, req)
		return rec.Code
	}
	for i, want := range []int{200, 200, 429} {
		if got := call("alice"); got != want {
			t.Errorf("call %d: %d, want %d", i, got, want)
		}
	}
	if call("bob") != 200 {
		t.Error("another user has an own limit")
	}
	if call("remote") != 200 || call("remote") != 200 || call("remote") != 429 {
		t.Error("an open server limits each address")
	}
	for range 5 {
		if call("") != 200 {
			t.Error("the local server has no limit")
		}
	}
	q := newQuota(100, 100, 1)
	if q.start("a") != "" || !strings.Contains(q.start("a"), "wait until one finishes") {
		t.Error("only one request at once")
	}
	q.finish("a")
	if q.start("a") != "" {
		t.Error("a finished request frees its place")
	}
}

func TestOnlyThePagesOwnScriptsRun(t *testing.T) {
	srv, err := NewServer("test", agent.Config{}, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	page, csp := rec.Body.String(), rec.Header().Get("Content-Security-Policy")
	_, rest, _ := strings.Cut(csp, "'nonce-")
	nonce, _, _ := strings.Cut(rest, "'")
	if len(nonce) < 20 || strings.Count(page, "<script") != strings.Count(page, `<script nonce="`+nonce+`"`) {
		t.Errorf("every script needs the nonce of the header: %s", csp)
	}
	for _, handler := range []string{"onclick=", "onchange=", "onkeydown=", "onerror="} {
		if strings.Contains(page, handler) {
			t.Errorf("the policy blocks inline %s", handler)
		}
	}
}

func TestLongMessagesAreRefused(t *testing.T) {
	srv, err := NewServer("test", agent.Config{}, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	body := `{"message":"` + strings.Repeat("x", maxChatBody) + `"}`
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(body)))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("got %d", rec.Code)
	}
}
