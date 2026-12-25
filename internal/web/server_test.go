package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"gcp-finops-agent/internal/agent"
	"gcp-finops-agent/internal/netguard"
	"gcp-finops-agent/internal/tools/artifacts"
	"gcp-finops-agent/internal/tools/costdata"
	"gcp-finops-agent/internal/tools/uploads"
)

func TestWebServerHealthDemoAndArtifactDownload(t *testing.T) {
	t.Parallel()

	up := uploads.NewStore()
	art := artifacts.NewStore()
	cfg := agent.Config{Provider: agent.ProviderGemini, Model: "test-model"}
	srv, err := NewServer("v0.1.0-test", cfg, nil, nil, up, art, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "GCP FinOps Agent") {
		t.Fatalf("GET / unexpected response: %d", rec.Code)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/demo/load", nil)
	req.Header.Set("X-Session-ID", "test-session-1234")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/demo/load = %d: %s", rec.Code, rec.Body.String())
	}
	var summary uploads.Dataset
	if err := json.Unmarshal(rec.Body.Bytes(), &summary); err != nil {
		t.Fatalf("unmarshal demo summary: %v", err)
	}
	if summary.RowCount != 30 {
		t.Fatalf("expected 30 demo FOCUS rows, got %d", summary.RowCount)
	}

	created, err := art.CreateScript("test-session-1234", artifacts.ScriptInput{
		Filename: "cleanup.tf",
		Language: "terraform",
		Content:  "# review only\n",
	})
	if err != nil {
		t.Fatalf("CreateScript: %v", err)
	}

	dlReq := httptest.NewRequest(http.MethodGet, "/api/artifacts/"+created.ID, nil)
	dlReq.Header.Set("X-Session-ID", "test-session-1234")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, dlReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET artifact same session = %d", rec.Code)
	}

	otherReq := httptest.NewRequest(http.MethodGet, "/api/artifacts/"+created.ID, nil)
	otherReq.Header.Set("X-Session-ID", "other-session-9999")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, otherReq)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET artifact other session = %d, want 404", rec.Code)
	}
}

func TestPageReadsTheChartFieldTheServerSends(t *testing.T) {
	raw, err := json.Marshal(artifacts.Artifact{ChartOption: map[string]any{"series": 1}})
	if err != nil {
		t.Fatal(err)
	}
	page, err := os.ReadFile("templates/index.html")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"chart_option"`) || !strings.Contains(string(page), "art.chart_option") {
		t.Fatal("the page and the artifact JSON disagree on the chart field")
	}
}

func TestThePageDrawsTheChartTitle(t *testing.T) {
	page, err := os.ReadFile("templates/index.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"const { title, ...option } = art.chart_option;", "heading.textContent = title?.text", "chart.setOption({ ...option,"} {
		if !strings.Contains(string(page), want) {
			t.Errorf("%q is missing: ECharts cuts long titles on narrow screens", want)
		}
	}
}

func TestStartersMatchTheDataSource(t *testing.T) {
	for _, export := range []*costdata.Export{nil, {}} {
		srv, err := NewServer("test", agent.Config{}, nil, nil, nil, nil, export)
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if live := export != nil; strings.Contains(rec.Body.String(), "uploaded FOCUS dataset") == live || strings.Contains(rec.Body.String(), "live billing export") != live {
			t.Errorf("live = %v: wrong starters", live)
		}
	}
}

func TestSessionsBelongToTheIAPUser(t *testing.T) {
	srv, err := NewServer("test", agent.Config{}, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, user string) string {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("X-Session-ID", "same-session-1234")
		if user != "" {
			req = req.WithContext(netguard.WithUser(req.Context(), netguard.User{ID: user}))
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec.Body.String()
	}
	call(http.MethodPost, "/api/demo/load", "alice")
	if !strings.Contains(call(http.MethodGet, "/api/uploads", "alice"), "gcp-focus-sample.csv") {
		t.Error("the owner must see the files")
	}
	for _, other := range []string{"bob", ""} {
		if strings.Contains(call(http.MethodGet, "/api/uploads", other), "gcp-focus-sample.csv") {
			t.Errorf("user %q sees another user's files", other)
		}
	}
}

func TestNarrowScreensHideTheEvidencePanel(t *testing.T) {
	page, err := os.ReadFile("templates/index.html")
	if err != nil {
		t.Fatal(err)
	}
	base := strings.Index(string(page), "\n    .evidence {")
	hide := strings.Index(string(page), ".evidence { display: none; }")
	if base < 0 || hide < base {
		t.Fatal("the rule that hides the panel must come after the panel's base rule, or it has no effect")
	}
}
