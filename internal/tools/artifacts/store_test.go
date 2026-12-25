package artifacts

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/xuri/excelize/v2"
)

func TestArtifactStoreChartsScriptsAndReports(t *testing.T) {
	t.Parallel()

	store := NewStore()

	ch, err := store.CreateChart("sess-a", ChartInput{
		Type:       "horizontal_bar",
		Title:      "Top GCP Services",
		SeriesName: "Monthly USD",
		Data: []ChartPoint{
			{Name: "Vertex AI", Value: 7890.4},
			{Name: "Compute Engine", Value: 7270.0},
		},
	})
	if err != nil {
		t.Fatalf("CreateChart failed: %v", err)
	}
	if _, ok := store.Get("sess-b", ch.ID); ok {
		t.Fatal("expected artifact isolation across sessions")
	}

	sc, err := store.CreateScript("sess-a", ScriptInput{
		Language:    "terraform",
		Description: "Add FinOps labels to GKE cluster",
		Content:     "resource \"google_container_cluster\" \"primary\" {}\n",
	})
	if err != nil {
		t.Fatalf("CreateScript failed: %v", err)
	}
	if !strings.HasSuffix(sc.Filename, ".tf") {
		t.Fatalf("got filename %q, want .tf suffix", sc.Filename)
	}

	rep, err := store.CreateDataReport("sess-a", ReportInput{
		Format: "xlsx",
		Title:  "Monthly Spend Summary",
		Sheets: []ReportSheet{
			{
				Name:    "Services",
				Notes:   "FOCUS export sample",
				Columns: []string{"Service", "USD"},
				Rows:    [][]any{{"Vertex AI", 7890.4}, {"BigQuery", 4510.0}},
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateDataReport xlsx failed: %v", err)
	}
	xl, err := excelize.OpenReader(bytes.NewReader(rep.Data))
	if err != nil {
		t.Fatalf("generated xlsx unreadable: %v", err)
	}
	defer xl.Close()
	val, err := xl.GetCellValue("Services", "A2")
	if err != nil || val != "Vertex AI" {
		t.Fatalf("got cell A2=%q err=%v, want Vertex AI", val, err)
	}
}

func TestCSVReportsHoldNoFormulas(t *testing.T) {
	art, err := NewStore().CreateDataReport("s", ReportInput{Format: "csv", Sheets: []ReportSheet{{
		Columns: []string{"=name", "cost"},
		Rows:    [][]any{{`=HYPERLINK("https://evil.example")`, -5.25}, {"@x", "-7"}, {"-cmd", 1}, {"plain", 2}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	want := "'=name,cost\n\"'=HYPERLINK(\"\"https://evil.example\"\")\",-5.25\n'@x,-7\n'-cmd,1\nplain,2\n"
	if string(art.Data) != want {
		t.Errorf("got\n%s\nwant\n%s", art.Data, want)
	}
}

func TestOldReportsMakeRoom(t *testing.T) {
	s := NewStore()
	var last *Artifact
	for range maxArtifacts + 5 {
		last = s.put(&Artifact{ID: uuid.NewString(), SessionID: "s", CreatedAt: time.Now()})
	}
	if len(s.items) != maxArtifacts {
		t.Errorf("%d reports are kept", len(s.items))
	}
	if _, ok := s.Get("s", last.ID); !ok {
		t.Error("the newest report must stay")
	}
}

func TestValueAxisLabelsDoNotOverlap(t *testing.T) {
	for chartType, axis := range map[string]string{"bar": "yAxis", "line": "yAxis", "horizontal_bar": "xAxis"} {
		art, err := NewStore().CreateChart("session", ChartInput{Type: chartType, Data: []ChartPoint{{Name: "a", Value: 1}}})
		if err != nil {
			t.Fatal(err)
		}
		label, _ := art.ChartOption[axis].(map[string]any)["axisLabel"].(map[string]any)
		if label["hideOverlap"] != true {
			t.Errorf("%s: labels on %s can overlap", chartType, axis)
		}
	}
}

func TestNarrowPieListsTheNames(t *testing.T) {
	art, err := NewStore().CreateChart("session", ChartInput{Type: "pie", Data: []ChartPoint{{Name: "a", Value: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	media, _ := art.ChartOption["media"].([]map[string]any)
	if len(media) < 2 || media[0]["query"] == nil || media[len(media)-1]["query"] != nil {
		t.Fatalf("want narrow layouts and then a default one, got %v", media)
	}
	for i, show := range map[int]bool{0: true, len(media) - 1: false} {
		if got := media[i]["option"].(map[string]any)["legend"].(map[string]any)["show"]; got != show {
			t.Errorf("layout %d: legend shown = %v, want %v", i, got, show)
		}
	}
}

func TestPieColorsDoNotRepeat(t *testing.T) {
	data := []ChartPoint{{"Other (22)", 50}, {"a", 1}, {"b", 9}, {"c", 8}, {"d", 7}, {"e", 6}, {"f", 5}, {"g", 4}, {"h", 3}, {"i", 0.5}, {"j", 2}}
	got := pieSlices(data)
	var names []string
	for _, s := range got {
		names = append(names, s["name"].(string))
	}
	if want := "b c d e f g h j Other"; strings.Join(names, " ") != want {
		t.Errorf("slices = %v, want %s", names, want)
	}
	if v := got[len(got)-1]["value"]; v != 51.5 {
		t.Errorf("Other = %v, want 51.5", v)
	}
	if got := pieSlices(data[:maxSlices]); len(got) != maxSlices || got[0]["name"] != "Other (22)" {
		t.Errorf("a pie with a color for each point must stay as it is, got %v", got)
	}
}
