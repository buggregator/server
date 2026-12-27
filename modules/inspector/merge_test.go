package inspector

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/buggregator/server/v2/internal/event"
)

func TestRunHash(t *testing.T) {
	for _, tc := range []struct{ name, payload, want string }{
		{"first part", `[{"model":"transaction","hash":"r1"},{"model":"segment","hash":"s1","transaction":{"hash":"r1"}}]`, "r1"},
		{"later part", `[{"model":"segment","hash":"s1","transaction":{"hash":"r1"}},{"model":"error","transaction":{"hash":"r1"}}]`, "r1"},
		{"SDK 2.x names the run by the hash itself", `[{"model":"segment","transaction":"r1"},{"model":"error","transaction":"r1"}]`, "r1"},
		{"two runs", `[{"model":"transaction","hash":"r1"},{"model":"transaction","hash":"r2"}]`, ""},
		{"an item without a run", `[{"model":"transaction","hash":"r1"},{"model":"segment","hash":"s1"}]`, ""},
		{"PHP empty array", `[{"model":"segment","hash":"s1","transaction":[]}]`, ""},
		{"empty", `[]`, ""},
		{"an object", `{"model":"transaction","hash":"r1"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := runHash(json.RawMessage(tc.payload)); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMergePart(t *testing.T) {
	const (
		tx   = `{"model":"transaction","hash":"r","name":"many","timestamp":1.5}`
		s1   = `{"model":"segment","hash":"s1","timestamp":2,"transaction":{"hash":"r"}}`
		s2   = `{"model":"segment","hash":"s2","timestamp":3,"transaction":{"hash":"r"}}`
		s2b  = `{"model":"segment","hash":"s2","timestamp":3,"duration":9,"transaction":{"hash":"r"}}`
		err1 = `{"model":"error","message":"a < b","timestamp":2.5,"transaction":{"hash":"r"}}`
		bare = `{"model":"segment","hash":"s0","transaction":{"hash":"r"}}`
	)
	list := func(items ...string) string { return "[" + strings.Join(items, ",") + "]" }
	for _, tc := range []struct{ name, stored, part, want string }{
		{"in order", list(tx, s1), list(err1, s2), list(tx, s1, err1, s2)},
		{"transaction last", list(s2), list(tx, s1), list(tx, s1, s2)},
		{"the same part twice", list(tx, s1, err1), list(s1, err1), list(tx, s1, err1)},
		{"the later state of an item wins", list(tx, s2), list(s2b), list(tx, s2b)},
		{"without a time: as they came", list(s2, bare), list(tx, s1), list(tx, s2, bare, s1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := mergePart(json.RawMessage(tc.part))(json.RawMessage(tc.stored))
			if err != nil {
				t.Fatal(err)
			}
			want, _ := json.Marshal(json.RawMessage(tc.want))
			if string(got) != string(want) {
				t.Errorf("got  %s\nwant %s", got, want)
			}
		})
	}

	t.Run("limit", func(t *testing.T) {
		big := `{"model":"segment","hash":"big","timestamp":2,"label":"` + strings.Repeat("x", maxMergedBytes) + `"}`
		if _, err := mergePart(json.RawMessage(list(s1)))(json.RawMessage(list(big))); !errors.Is(err, event.ErrMergeLimit) {
			t.Errorf("a segment over the limit: err = %v", err)
		}
		if _, err := mergePart(json.RawMessage(list(tx)))(json.RawMessage(list(big))); err != nil {
			t.Errorf("the transaction is taken always: err = %v", err)
		}
	})
}
