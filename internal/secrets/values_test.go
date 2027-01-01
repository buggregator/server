package secrets

import "testing"

func TestKeys(t *testing.T) {
	keys := NewKeys([]string{"zebra-4417/quartz", "k7", "password", "4417", `a"b`, ""})
	for in, want := range map[string]string{
		"x zebra-4417/quartzy":          "x ***y",
		"wrong key: k7.":                "wrong key: ***.",
		"k7x, k7_a, a-k7, ключk7":       "k7x, k7_a, a-k7, ключk7",
		"k7k7 k7":                       "k7k7 ***",
		"give the password":             "give the ***",
		"reset_password, passwords":     "reset_password, passwords",
		`{"a":"a\"b","n":4417,"m":441}`: `{"a":"***","n":"***","m":441}`,
		`{"password":"k7", "4417" : 1}`: `{"password":"***", "4417" : 1}`,
		`{"zebra-4417\/quartz":1}`:      `{"***":1}`,
		`{"type":"text","text":"none"}`: `{"type":"text","text":"none"}`,
		`{"a":"broken k7`:               `{"a":"broken ***`,
	} {
		if got := string(keys.JSON([]byte(in))); got != want {
			t.Errorf("JSON(%s) = %s, want %s", in, got, want)
		}
	}
	if got := keys.Text("k7 k7k7 zebra-4417/quartz"); got != "*** k7k7 ***" {
		t.Errorf("Text = %s", got)
	}
	var none *Keys
	if got := none.With(nil).With(keys).With(NewKeys([]string{"more-secret-1"})).Text("more-secret-1 k7"); got != "*** ***" {
		t.Errorf("With = %s", got)
	}
}
