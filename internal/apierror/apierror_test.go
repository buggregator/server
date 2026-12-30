package apierror_test

import (
	"encoding/json"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/buggregator/server/v2/internal/apierror"
)

func TestKinds(t *testing.T) {
	for code, want := range map[int]string{400: "invalid_argument", 422: "invalid_argument", 404: "not_found", 408: "timeout", 401: "internal", 409: "internal", 500: "internal"} {
		w := httptest.NewRecorder()
		apierror.Write(w, "m", code)
		var body map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		if w.Code != code || body["kind"] != want || body["message"] != "m" || body["code"] != float64(code) || len(body) != 3 {
			t.Errorf("%d: %d %v", code, w.Code, body)
		}
	}
	w := httptest.NewRecorder()
	apierror.WriteKind(w, "m", 400, apierror.LimitExceeded)
	if !strings.Contains(w.Body.String(), `"kind":"limit_exceeded"`) {
		t.Error(w.Body)
	}
}

// An error written by hand has no kind.
func TestEveryErrorHasAKind(t *testing.T) {
	byHand := regexp.MustCompile(`"message":[^\n]*"code":`)
	for _, dir := range []string{"../../internal", "../../modules"} {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || filepath.Base(path) == "apierror.go" {
				return err
			}
			source, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if at := byHand.Find(source); at != nil {
				t.Errorf("%s: write it with apierror: %s", path, at)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
