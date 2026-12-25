package mcpserver

import (
	"encoding/json"
	"testing"
)

// TestCompleteResultKeepsValuesAsEncoded: the envelope of a current-era
// result is added around the handler's values, which are not decoded and
// encoded once more: on a full inbox page that costs more than the page.
func TestCompleteResultKeepsValuesAsEncoded(t *testing.T) {
	type item struct {
		Type string      `json:"type"`
		Text string      `json:"text"`
		N    json.Number `json:"n"`
	}
	items := []item{{"text", "<b> ", "12345678901234567890.10"}}
	got, err := completeResult(struct {
		Content []item         `json:"content"`
		Meta    map[string]any `json:"_meta"`
	}{items, map[string]any{"kept": 1}})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	content, _ := json.Marshal(items)
	info, _ := json.Marshal(serverInfo())
	want := `{"_meta":{"io.modelcontextprotocol/serverInfo":` + string(info) + `,"kept":1},"content":` + string(content) + `,"resultType":"complete"}`
	if string(raw) != want {
		t.Fatalf("result\n%s\nwant\n%s", raw, want)
	}
}

func TestCompleteResultMeta(t *testing.T) {
	bare, _ := json.Marshal(map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/serverInfo": serverInfo()}, "resultType": "complete"})
	for _, res := range []any{nil, map[string]any{}, map[string]any{"_meta": nil}} {
		got, err := completeResult(res)
		if raw, _ := json.Marshal(got); err != nil || string(raw) != string(bare) {
			t.Errorf("%v: %s, %v; want %s", res, raw, err, bare)
		}
	}
	for _, res := range []any{[]int{1}, "text", map[string]any{"_meta": "text"}, map[string]any{"_meta": []int{1}}} {
		if got, err := completeResult(res); err == nil {
			t.Errorf("%v: accepted as %v", res, got)
		}
	}
}
