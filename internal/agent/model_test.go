package agent

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/model/gemini"
	"google.golang.org/genai"
)

func TestGeminiRetriesTemporaryErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		status    int
		wantCalls int32
		wantText  string
	}{
		"rate limit":  {http.StatusTooManyRequests, 2, "done"},
		"unavailable": {http.StatusServiceUnavailable, 2, "done"},
		"bad request": {http.StatusBadRequest, 1, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					w.WriteHeader(tc.status)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"done"}]},"finishReason":"STOP"}]}` + "\n\n"))
			}))
			defer srv.Close()

			gcfg := geminiConfig(Config{Provider: ProviderGemini, GoogleAPIKey: "test"})
			gcfg.HTTPOptions.BaseURL = srv.URL
			llm, err := gemini.NewModel(t.Context(), "gemini-test", gcfg)
			if err != nil {
				t.Fatal(err)
			}
			var text strings.Builder
			var lastErr error
			req := &model.LLMRequest{Contents: genai.Text("hi")}
			for resp, err := range llm.GenerateContent(t.Context(), req, true) {
				if err != nil {
					lastErr = err
					break
				}
				if resp.Partial && resp.Content != nil {
					for _, p := range resp.Content.Parts {
						text.WriteString(p.Text)
					}
				}
			}
			if calls.Load() != tc.wantCalls || text.String() != tc.wantText || (lastErr == nil) != (tc.wantText != "") {
				t.Fatalf("calls=%d text=%q err=%v", calls.Load(), text.String(), lastErr)
			}
		})
	}
}
