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
