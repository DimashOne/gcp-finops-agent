package artifacts

import (
	"bytes"
	"encoding/csv"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
	"uuid"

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
		last = s.put(&Artifact{ID: uuid.NewV4().String(), SessionID: "s", CreatedAt: time.Now()})
	}
	if len(s.items) != maxArtifacts {
		t.Errorf("%d reports are kept", len(s.items))
	}
	if _, ok := s.Get("s", last.ID); !ok {
		t.Error("the newest report must stay")
	}
}

func TestValueAxis(t *testing.T) {
	for chartType, axis := range map[string]string{"bar": "yAxis", "line": "yAxis", "horizontal_bar": "xAxis"} {
		art, err := NewStore().CreateChart("session", ChartInput{Type: chartType, CategoryAxis: "Product", ValueAxis: "USD", Data: []ChartPoint{{Name: "a", Value: 1}}})
		if err != nil {
			t.Fatal(err)
		}
		if name := art.ChartOption[axis].(map[string]any)["name"]; name != "USD" {
			t.Errorf("%s: %s is named %v", chartType, axis, name)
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

func TestReportsKeepEverySheet(t *testing.T) {
	names := []string{"Notes", "notes", "SQL / JOBS [prod]", strings.Repeat("ж", 40), strings.Repeat("ж", 41), "''", ""}
	in := ReportInput{Format: "xlsx", Title: "t"}
	for i, name := range names {
		in.Sheets = append(in.Sheets, ReportSheet{Name: name, Columns: []string{"n"}, Rows: [][]any{{i}}})
	}
	art, err := NewStore().CreateDataReport("s", in)
	if err != nil {
		t.Fatal(err)
	}
	xl, err := excelize.OpenReader(bytes.NewReader(art.Data))
	if err != nil {
		t.Fatal(err)
	}
	defer xl.Close()
	sheets := xl.GetSheetList()
	if len(sheets) != len(names)+1 {
		t.Fatalf("sheets = %q", sheets)
	}
	for i, name := range sheets[:len(names)] {
		if v, err := xl.GetCellValue(name, "A2"); err != nil || v != strconv.Itoa(i) {
			t.Errorf("sheet %q: %q, %v, want %d", name, v, err, i)
		}
	}
}

func TestCSVReportsAreSafeAndExact(t *testing.T) {
	art, err := NewStore().CreateDataReport("s", ReportInput{Format: "csv", Title: "t", Sheets: []ReportSheet{{
		Columns: []string{"a", "=b"},
		Rows:    [][]any{{nil, 1234567.0}, {123456789012.0, -1.5}, {"=1+1", " =1+1"}, {"\n=1+1", "x;=1+1"}, {"-5", "a-b; c"}, {true, "x\t@y"}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := csv.NewReader(bytes.NewReader(art.Data)).ReadAll()
	want := [][]string{{"a", "'=b"}, {"", "1234567"}, {"123456789012", "-1.5"}, {"'=1+1", " '=1+1"}, {"\n'=1+1", "x;'=1+1"}, {"-5", "a-b; c"}, {"true", "x\t'@y"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, %v; want %q", got, err, want)
	}
}

func TestHeavyUserLosesOwnReportsFirst(t *testing.T) {
	s := NewStore()
	first, err := s.CreateScript("alice", ScriptInput{Content: "x"})
	if err != nil {
		t.Fatal(err)
	}
	for range maxArtifacts + 50 {
		if _, err := s.CreateScript("bob", ScriptInput{Content: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := s.Get("alice", first.ID); !ok || len(s.items) != maxArtifacts {
		t.Errorf("another user's file must stay; %d files", len(s.items))
	}
}
