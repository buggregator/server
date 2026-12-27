package sentry

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// The frames a feed card gets, oldest call first. A frame is written as
// name:flags, with a = in_app true, l = in_app false, c = has source code.
func TestPreview_ExceptionFrames(t *testing.T) {
	stack := func(spec string) string {
		var frames []string
		for _, s := range strings.Fields(spec) {
			name, flags, _ := strings.Cut(s, ":")
			f := fmt.Sprintf(`{"filename":%q`, name)
			if strings.Contains(flags, "a") {
				f += `,"in_app":true`
			}
			if strings.Contains(flags, "l") {
				f += `,"in_app":false`
			}
			if strings.Contains(flags, "c") {
				f += `,"context_line":"code"`
			}
			frames = append(frames, f+"}")
		}
		return `{"stacktrace":{"frames":[` + strings.Join(frames, ",") + `]}}`
	}

	for _, tc := range []struct{ name, frames, want string }{
		{"app frame under four library frames", "index:ac Kernel:lc Repo:ac L1:lc L2:lc L3:lc L4:lc", "index Repo L4"},
		{"at most two older app frames, the nearest", "a:ac b:ac c:ac Lib:lc d:ac L1:lc L2:lc L3:lc L4:lc", "b c d L4"},
		{"older app frames need no code", "a:a Lib:lc b:ac L1:lc L2:lc", "a b L2"},
		{"the newest app frame has no code", "a:ac b:ac c:a L1:lc L2:lc", "a b L2"},
		{"thrown in the app", "a:ac b:ac c:ac Lib:lc d:ac", "b c d"},
		{"no app frame", "a:lc b:lc c:lc d:lc", "b c d"},
		{"no app frame with code", "a:a L1:lc L2:lc L3:lc", "L1 L2 L3"},
		{"no code in the stack, app frame under four library frames", "main:a handler:a L1:l L2:l L3:l L4:l", "main handler L4"},
		{"no code in the stack, no app frame", "a:l b:l c:l d:l", "b c d"},
		{"no flags", "a:c b:c c:c d:c", "b c d"},
		{"three frames stay", "a:ac L1:lc L2:lc", "a L1 L2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Twice: every exception of a chain is cut the same way.
			payload := `{"exception":{"values":[` + stack(tc.frames) + `,` + stack(tc.frames) + `]}}`
			b, err := (&previewMapper{}).ToPreview(json.RawMessage(payload))
			if err != nil {
				t.Fatal(err)
			}
			var p struct {
				Exception struct {
					Values []struct {
						Stacktrace struct {
							Frames []struct{ Filename string }
						}
					}
				}
			}
			if err := json.Unmarshal(b, &p); err != nil {
				t.Fatal(err)
			}
			if len(p.Exception.Values) != 2 {
				t.Fatalf("exceptions = %d, want 2", len(p.Exception.Values))
			}
			for i, v := range p.Exception.Values {
				var got []string
				for _, f := range v.Stacktrace.Frames {
					got = append(got, f.Filename)
				}
				if s := strings.Join(got, " "); s != tc.want {
					t.Errorf("exception %d: frames = %q, want %q", i, s, tc.want)
				}
			}
		})
	}
}
