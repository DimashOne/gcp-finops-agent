package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	demodata "gcp-finops-agent/demo-data"
	"gcp-finops-agent/internal/tools/costdata"
	"gcp-finops-agent/internal/tools/uploads"
)

// TestRunTurnCallsAnalyzer drives a whole turn against a scripted OpenAI-compatible server: the
// model asks for the anomaly tool, gets its result, and answers.
func TestRunTurnCallsAnalyzer(t *testing.T) {
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		requests = append(requests, string(raw))
		w.Header().Set("Content-Type", "text/event-stream")
		chunk := func(delta map[string]any, finish any) {
			b, _ := json.Marshal(map[string]any{"id": "c", "object": "chat.completion.chunk", "created": 1, "model": "m",
				"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}})
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
		if len(requests) == 1 {
			chunk(map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"index": 0, "id": "call_1", "type": "function",
				"function": map[string]any{"name": "analyze_cost_anomalies", "arguments": "{}"}}}}, nil)
			chunk(map[string]any{}, "tool_calls")
		} else {
			chunk(map[string]any{"role": "assistant", "content": "BigQuery spiked."}, nil)
			chunk(map[string]any{}, "stop")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	store := uploads.NewStore()
	if _, err := store.Add("s", "daily.csv", demodata.FocusDailySampleCSV); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	rt, err := NewRuntime(ctx, Config{Provider: ProviderOpenAI, Model: "m", OpenAIAPIKey: "k", OpenAIBaseURL: srv.URL + "/v1", OpenAIAPI: "chat_completions"}, store, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var answer strings.Builder
	toolOK := false
	if err := rt.RunTurn(ctx, "u", "s", "What spiked?", func(ev TurnEvent) {
		answer.WriteString(ev.Text)
		if ev.Type == "tool_result" && ev.ToolName == "analyze_cost_anomalies" {
			toolOK = ev.OK != nil && *ev.OK
		}
	}); err != nil {
		t.Fatal(err)
	}
	if !toolOK || answer.String() != "BigQuery spiked." {
		t.Fatalf("tool ok = %v, answer = %q", toolOK, answer.String())
	}
	if len(requests) != 2 || !strings.Contains(requests[1], "analytics-adhoc") {
		t.Fatalf("the tool result did not reach the model (%d requests)", len(requests))
	}
	for _, name := range []string{"analyze_cost_breakdown", "analyze_cost_allocation", "query_pricing_catalog", "load_skill"} {
		if !strings.Contains(requests[0], name) {
			t.Errorf("tool %s is not offered to the model", name)
		}
	}
}

func TestTurnWithoutUploadsSaysSo(t *testing.T) {
	var request string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		request = string(raw)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	ctx := context.Background()
	cfg := Config{Provider: ProviderOpenAI, Model: "m", OpenAIAPIKey: "k", OpenAIBaseURL: srv.URL + "/v1", OpenAIAPI: "chat_completions"}
	for want, export := range map[string]*costdata.Export{"live Cloud Billing export is connected": {}, "no live billing export is configured": nil} {
		rt, err := NewRuntime(ctx, cfg, uploads.NewStore(), nil, export)
		if err != nil {
			t.Fatal(err)
		}
		if err := rt.RunTurn(ctx, "u", "s", "Spend?", func(TurnEvent) {}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(request, want) {
			t.Errorf("the model is not told %q", want)
		}
	}
}
