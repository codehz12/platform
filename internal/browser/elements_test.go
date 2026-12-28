package browser

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestParseSnapshotMeta(t *testing.T) {
	raw := `{
		"url":"https://example.com/login",
		"title":"Sign in",
		"width":412,
		"height":732,
		"elements":[
			{"id":9,"tag":"BUTTON","role":"button","name":"  Sign   in  ","x":10,"y":20,"width":80,"height":30},
			{"id":4,"tag":"input","role":"textbox","name":"Email","x":-5,"y":700,"width":200,"height":100}
		],
		"elementsTruncated":false
	}`
	meta, err := parseSnapshotMeta(raw)
	if err != nil {
		t.Fatalf("parseSnapshotMeta: %v", err)
	}
	if meta.URL != "https://example.com/login" || meta.Title != "Sign in" {
		t.Errorf("meta url/title = %q/%q", meta.URL, meta.Title)
	}
	if meta.Width != 412 || meta.Height != 732 {
		t.Errorf("meta size = %dx%d", meta.Width, meta.Height)
	}
	if len(meta.Elements) != 2 {
		t.Fatalf("elements = %d, want 2", len(meta.Elements))
	}
	first := meta.Elements[0]
	if first.ID != 1 || first.Tag != "button" || first.Role != "button" || first.Name != "Sign   in" {
		t.Errorf("first element = %+v", first)
	}
	if first.X != 10 || first.Y != 20 || first.Width != 80 || first.Height != 30 {
		t.Errorf("first geometry = %+v", first)
	}
	second := meta.Elements[1]
	if second.ID != 2 {
		t.Errorf("second id = %d, want renumbered 2", second.ID)
	}
	if second.X != 0 || second.Y != 700 || second.Width != 200 || second.Height != 32 {
		t.Errorf("second geometry not clamped to viewport: %+v", second)
	}
	if meta.ElementsTruncated {
		t.Error("elementsTruncated = true, want false")
	}
}

func TestParseSnapshotMetaCapsElements(t *testing.T) {
	elements := make([]Element, 0, MaxElements+5)
	for i := 0; i < MaxElements+5; i++ {
		elements = append(elements, Element{Tag: "button", Role: "button", Name: fmt.Sprintf("button-%d", i), X: 1, Y: 1, Width: 10, Height: 10})
	}
	raw, err := json.Marshal(SnapshotMeta{
		URL: "https://example.com", Title: "many", Width: 412, Height: 732, Elements: elements,
	})
	if err != nil {
		t.Fatal(err)
	}
	meta, err := parseSnapshotMeta(string(raw))
	if err != nil {
		t.Fatalf("parseSnapshotMeta: %v", err)
	}
	if len(meta.Elements) != MaxElements {
		t.Fatalf("elements = %d, want %d", len(meta.Elements), MaxElements)
	}
	if !meta.ElementsTruncated {
		t.Error("elementsTruncated = false, want true")
	}
	if meta.Elements[0].ID != 1 || meta.Elements[MaxElements-1].ID != MaxElements {
		t.Errorf("ids = %d..%d", meta.Elements[0].ID, meta.Elements[MaxElements-1].ID)
	}
}

func TestParseSnapshotMetaTruncatesLongNames(t *testing.T) {
	long := strings.Repeat("x", 500)
	raw := fmt.Sprintf(`{"url":"https://example.com","title":"t","width":412,"height":732,"elements":[{"id":1,"tag":"button","role":"button","name":%q,"x":0,"y":0,"width":10,"height":10}]}`, long)
	meta, err := parseSnapshotMeta(raw)
	if err != nil {
		t.Fatalf("parseSnapshotMeta: %v", err)
	}
	if got := len([]rune(meta.Elements[0].Name)); got != maxElementNameRunes {
		t.Errorf("name runes = %d, want %d", got, maxElementNameRunes)
	}
}

func TestParseSnapshotMetaCapsURLTitleAndRole(t *testing.T) {
	longURL := "https://example.com/" + strings.Repeat("u", 5000)
	longTitle := strings.Repeat("t", 5000)
	longRole := strings.Repeat("r", 5000)
	raw, err := json.Marshal(SnapshotMeta{
		URL: longURL, Title: longTitle, Width: 412, Height: 732,
		Elements: []Element{{Tag: strings.Repeat("g", 100), Role: longRole, Name: "ok", X: 1, Y: 1, Width: 1, Height: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	meta, err := parseSnapshotMeta(string(raw))
	if err != nil {
		t.Fatalf("parseSnapshotMeta: %v", err)
	}
	if len(meta.URL) > 2048 || len(meta.Title) > 1024 {
		t.Errorf("url/title not capped: %d/%d", len(meta.URL), len(meta.Title))
	}
	if got := len([]rune(meta.Elements[0].Tag)); got > 32 {
		t.Errorf("tag runes = %d, want <= 32", got)
	}
	if got := len([]rune(meta.Elements[0].Role)); got > 32 {
		t.Errorf("role runes = %d, want <= 32", got)
	}
}

func TestParseSnapshotMetaRejectsMalformedJSON(t *testing.T) {
	if _, err := parseSnapshotMeta("{not-json"); err == nil {
		t.Fatal("parseSnapshotMeta accepted malformed JSON")
	}
}

func TestExtractionScriptNeverReadsFormValues(t *testing.T) {
	for _, forbidden := range []string{".value", "['value']", `["value"]`} {
		if strings.Contains(elementExtractionScript, forbidden) {
			t.Errorf("extraction script contains %q and could read user input", forbidden)
		}
	}
	for _, want := range []string{"aria-label", "placeholder", "contenteditable", "[role=\"button\"]", "[role=\"link\"]"} {
		if !strings.Contains(elementExtractionScript, want) {
			t.Errorf("extraction script missing %q", want)
		}
	}
}

func TestParseSnapshotMetaForViewportClampsToCurrentViewport(t *testing.T) {
	raw := `{"url":"https://example.com","title":"t","width":412,"height":732,"elements":[
		{"id":1,"tag":"button","role":"button","name":"edge","x":300,"y":450,"width":200,"height":200},
		{"id":2,"tag":"button","role":"button","name":"far","x":500,"y":10,"width":50,"height":20}
	]}`
	meta, err := parseSnapshotMetaForViewport(raw, 390, 500)
	if err != nil {
		t.Fatalf("parseSnapshotMetaForViewport: %v", err)
	}
	edge := meta.Elements[0]
	if edge.X != 300 || edge.Y != 450 || edge.Width != 90 || edge.Height != 50 {
		t.Errorf("edge geometry = %+v, want x=300 y=450 width=90 height=50", edge)
	}
	far := meta.Elements[1]
	if far.X != 390 || far.Y != 10 || far.Width != 0 || far.Height != 20 {
		t.Errorf("far geometry = %+v, want x=390 y=10 width=0 height=20", far)
	}
}
