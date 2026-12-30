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
	if err := rt.RunTurn(ctx, "s", "chat", "What spiked?", func(ev TurnEvent) {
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
	for want, export := range map[string]*costdata.Export{"live Cloud Billing export is connected": {}, "No live billing export is configured": nil} {
		rt, err := NewRuntime(ctx, cfg, uploads.NewStore(), nil, export)
		if err != nil {
			t.Fatal(err)
		}
		if err := rt.RunTurn(ctx, "s", "chat", "Spend?", func(TurnEvent) {}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(request, want) {
			t.Errorf("the model is not told %q", want)
		}
	}
}

func TestTwoTabsDoNotMix(t *testing.T) {
	inTab1, release := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		if strings.Contains(body, "question of tab 1") && strings.Contains(body, "question of tab 2") {
			t.Error("the model got the messages of both tabs")
		}
		if !strings.Contains(body, "shared.csv") {
			t.Error("both tabs must see the uploaded file")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		delta, finish := `{"role":"assistant","content":"done"}`, "stop"
		switch {
		case strings.Contains(body, `"tool_call_id"`):
		case strings.Contains(body, "question of tab 2"):
			delta, finish = `{"role":"assistant","tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"render_chart","arguments":"{\"type\":\"bar\",\"title\":\"Tab 2\",\"series_name\":\"Cost\",\"data\":[{\"name\":\"a\",\"value\":1}]}"}}]}`, "tool_calls"
		default:
			close(inTab1)
			<-release
		}
		fmt.Fprintf(w, "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":%s,\"finish_reason\":%q}]}\n\ndata: [DONE]\n\n", delta, finish)
	}))
	defer srv.Close()
	store := uploads.NewStore()
	if _, err := store.Add("owner", "shared.csv", []byte("cost\n1\n")); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	rt, err := NewRuntime(ctx, Config{Provider: ProviderOpenAI, Model: "m", OpenAIAPIKey: "k", OpenAIBaseURL: srv.URL + "/v1", OpenAIAPI: "chat_completions"}, store, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	charts := func(chat, prompt string) (n int, err error) {
		err = rt.RunTurn(ctx, "owner", chat, prompt, func(ev TurnEvent) {
			if ev.Type == "artifact" {
				n++
			}
		})
		return n, err
	}
	type result struct {
		charts int
		err    error
	}
	tab1 := make(chan result, 1)
	go func() {
		n, err := charts("tab-1", "question of tab 1")
		tab1 <- result{n, err}
	}()
	<-inTab1
	if n, err := charts("tab-2", "question of tab 2"); err != nil || n != 1 {
		t.Errorf("tab 2: %d charts, %v", n, err)
	}
	if _, err := charts("tab-1", "too early"); err != ErrChatBusy {
		t.Errorf("a busy chat took a second question: %v", err)
	}
	close(release)
	if got := <-tab1; got.err != nil || got.charts != 0 {
		t.Errorf("tab 1: %+v, want no chart of tab 2", got)
	}
}
