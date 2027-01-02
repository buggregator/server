package mcpwire

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCutInHalf(t *testing.T) {
	const note = `"Leave the parcel at the desk"`
	for _, tt := range []struct{ in, want, did string }{
		{`{"contents":[{"uri":"a","text":"abcd"},{"uri":"b","blob":"eA=="}]}`, `{"contents":[{"text":"ab","uri":"a"},{"uri":"b","blob":"eA=="}]}`, "text cut in half"},
		{`{"messages":[{"role":"user","content":{"type":"text","text":"abcd"}}]}`, `{"messages":[{"content":{"text":"ab","type":"text"},"role":"user"}]}`, "text cut in half"},
		{`{"content":[{"type":"resource","resource":{"uri":"a","text":"abcd"}}]}`, `{"content":[{"resource":{"text":"ab","uri":"a"},"type":"resource"}]}`, "text cut in half"},
		// A structure keeps the form of its schema: codes, dates, ids and numbers stay.
		{`{"content":[{"type":"text","text":"abcd"}],"structuredContent":{"n":900,"status":"IN PROGRESS","at":"2026-12-30T18:21:11.334Z","note":` + note + `}}`,
			`{"content":[{"text":"ab","type":"text"}],"structuredContent":{"at":"2026-12-30T18:21:11.334Z","n":900,"note":"Leave the parc","status":"IN PROGRESS"}}`, "text and structure cut in half"},
		{`{"content":[],"structuredContent":{"orders":[{"id":1,"note":` + note + `},{"id":2},{"id":3},{"id":12345678901234567890}]}}`,
			`{"content":[],"structuredContent":{"orders":[{"id":1,"note":` + note + `},{"id":2}]}}`, "structure cut in half"},
		{`{"structuredContent":[{"rows":[1,2,3]}]}`, `{"structuredContent":[{"rows":[1]}]}`, "structure cut in half"},
		{`{"structuredContent":"` + strings.Repeat("字", 102) + `"}`, `{"structuredContent":"` + strings.Repeat("字", 51) + `"}`, "structure cut in half"},
		{`{"content":[{"type":"text","text":"abcd"}],"structuredContent":{"a":1,"b":[],"c":["x"]}}`,
			`{"content":[{"text":"ab","type":"text"}],"structuredContent":{"a":1,"b":[],"c":["x"]}}`, "text cut in half, its structure has nothing to cut"},
		{`{"content":[],"structuredContent":{"a":1}}`, ``, ""},
		{`{"structuredContent":` + strings.Repeat(`{"a":`, 31) + `[1,2]` + strings.Repeat(`}`, 31) + `}`, `{"structuredContent":` + strings.Repeat(`{"a":`, 31) + `[1]` + strings.Repeat(`}`, 31) + `}`, "structure cut in half"},
		{`{"structuredContent":` + strings.Repeat(`{"a":`, 32) + `[1,2]` + strings.Repeat(`}`, 32) + `}`, ``, ""}, // too deep
		{`{"content":[{"type":"image","data":"eA=="}],"structuredContent":null}`, ``, ""},
		{`{"resultType":"input_required","inputRequests":{"a":{"method":"elicitation/create","text":"b"}}}`, ``, ""},
	} {
		var result map[string]json.RawMessage
		if err := json.Unmarshal([]byte(tt.in), &result); err != nil {
			t.Fatal(err)
		}
		if did := cutInHalf(result); did != tt.did || did != "" && string(Marshal(result)) != tt.want {
			t.Errorf("%s: %q %s, want %q %s", tt.in, did, Marshal(result), tt.did, tt.want)
		}
	}
}
