package sentry

import "testing"

func TestReplaceKeyTag(t *testing.T) {
	cases := []struct {
		name, payload, want string
	}{
		{"object", `{"event_id":"e","tags":{"replace_key":"health","env":"dev"}}`, "health"},
		{"pairs", `{"event_id":"e","tags":[["env","dev"],["replace_key","queue"]]}`, "queue"},
		{"no tag", `{"event_id":"e","tags":{"env":"dev"}}`, ""},
		{"no tags", `{"event_id":"e","replace_key":"x"}`, ""},
		{"not a string", `{"tags":{"replace_key":1}}`, ""},
		{"bad json", `{"tags":`, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := replaceKeyTag([]byte(c.payload)); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}
