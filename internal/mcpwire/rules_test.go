package mcpwire

import (
	"encoding/json"
	"testing"
)

func TestCutInHalf(t *testing.T) {
	for in, want := range map[string]string{
		`{"contents":[{"uri":"a","text":"abcd"},{"uri":"b","blob":"eA=="}]}`:                               `{"contents":[{"text":"ab","uri":"a"},{"uri":"b","blob":"eA=="}]}`,
		`{"messages":[{"role":"user","content":{"type":"text","text":"abcd"}}]}`:                           `{"messages":[{"content":{"text":"ab","type":"text"},"role":"user"}]}`,
		`{"content":[{"type":"resource","resource":{"uri":"a","text":"abcd"}}]}`:                           `{"content":[{"resource":{"text":"ab","uri":"a"},"type":"resource"}]}`,
		`{"content":[],"structuredContent":{"a":1}}`:                                                       `{"content":[]}`,
		`{"content":[{"type":"image","data":"eA=="}]}`:                                                     ``,
		`{"resultType":"input_required","inputRequests":{"a":{"method":"elicitation/create","text":"b"}}}`: ``,
	} {
		var result map[string]json.RawMessage
		if err := json.Unmarshal([]byte(in), &result); err != nil {
			t.Fatal(err)
		}
		if got := cutInHalf(result); got != (want != "") || got && string(Marshal(result)) != want {
			t.Errorf("%s: %v %s, want %s", in, got, Marshal(result), want)
		}
	}
}
