package web

import (
	"bytes"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"gcp-finops-agent/internal/agent"
	"gcp-finops-agent/internal/netguard"
	"gcp-finops-agent/internal/tools/uploads"
)

func TestUploadsLeaveNoTemporaryFiles(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	srv, err := NewServer("test", agent.Config{}, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv.ServeHTTP(w, r.WithContext(netguard.WithUser(r.Context(), netguard.User{ID: "u"})))
	}))
	defer ts.Close()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for range 2 { // the second part does not fit in memory
		part, _ := form.CreateFormFile("file", "a.csv")
		_, _ = part.Write(bytes.Repeat([]byte("1\n"), uploads.MaxUploadBytes/4+100))
	}
	_ = form.Close()
	res, err := http.Post(ts.URL+"/api/uploads", form.FormDataContentType(), &body)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	ts.Close()
	if left, _ := os.ReadDir(dir); len(left) > 0 {
		t.Errorf("status %d, %d temporary files stay", res.StatusCode, len(left))
	}
}

func TestRemoteUsersDoNotSeeModelErrors(t *testing.T) {
	err := errors.New("403 on projects/secret-project")
	if got := errorText(err, true); strings.Contains(got, "secret") {
		t.Errorf("got %q", got)
	}
	if errorText(err, false) != err.Error() || errorText(agent.ErrChatBusy, true) != agent.ErrChatBusy.Error() {
		t.Error("the local user needs the details, and a busy chat is no secret")
	}
}
