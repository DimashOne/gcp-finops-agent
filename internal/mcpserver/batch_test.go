package mcpserver

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestOneCallPerRequest(t *testing.T) {
	h := HTTPHandler(mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil))
	const list = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	for body, want := range map[string]int{
		list:                          http.StatusOK,
		" \r\n" + list:                http.StatusOK,
		"[" + list + "," + list + "]": http.StatusBadRequest,
		" \n\t [" + list + "]":        http.StatusBadRequest,
	} {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("%q: got %d, want %d: %s", body, rec.Code, want, rec.Body)
		}
	}
}
