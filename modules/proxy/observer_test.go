package proxy

import (
	"net/http"
	"testing"
)

type panicking struct{ Exchange }

func (panicking) Done(string, string) bool { panic("boom") }

// An observer that fails must not leave the provider's key in the dump.
func TestFinish_MasksKeyWhenObserverPanics(t *testing.T) {
	req := &capturedRequest{Headers: http.Header{"Authorization": {"Bearer sk-abcdefghijklmnopqrstuvwxyz"}}}
	finish(panicking{}, req, "id", "")
	if got := http.Header(req.Headers).Get("Authorization"); got != "Bearer ***wxyz" {
		t.Errorf("Authorization = %q", got)
	}
}

func TestMaskURLKey(t *testing.T) {
	for in, want := range map[string]string{
		"https://h/p?key=AIzaabcdefghijklmnopqrstuvwxyz&alt=sse": "https://h/p?key=***wxyz&alt=sse",
		"https://h/p?b=%2F&k%65y=short":                          "https://h/p?b=%2F&k%65y=***",
		"https://h/p?monkey=1":                                   "https://h/p?monkey=1",
		"https://h/p":                                            "https://h/p",
	} {
		if got := maskURLKey(in); got != want {
			t.Errorf("maskURLKey(%q) = %q, want %q", in, got, want)
		}
	}
}
