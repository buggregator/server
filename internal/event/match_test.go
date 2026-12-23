package event

import "testing"

func TestMatchFacets(t *testing.T) {
	facets := []Facet{{"level", "error"}, {"env", "ci"}}
	for _, tt := range []struct {
		name    string
		filters []FacetFilter
		want    bool
	}{
		{"none", nil, true},
		{"or within a key, level in any case", []FacetFilter{{Key: "level", Values: []string{"info", "ERROR"}}}, true},
		{"and across keys", []FacetFilter{{Key: "level", Values: []string{"error"}}, {Key: "env", Values: []string{"prod"}}}, false},
		{"not", []FacetFilter{{Key: "env", Values: []string{"ci"}, Not: true}}, false},
		{"not, absent key", []FacetFilter{{Key: "host", Values: []string{"a"}, Not: true}}, true},
	} {
		if got := MatchFacets(tt.filters, facets); got != tt.want {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestPayloadContains(t *testing.T) {
	payload := []byte(`{"request":{"body":"{\"event\":\"order.paid\"}","uri":"hooks\/pay"},"n":42}`)
	for search, want := range map[string]bool{
		"ORDER.paid": true, "hooks/pay 42": true, "uri": true, "order.paid nope": false, "": true,
	} {
		if got := PayloadContains(payload, search); got != want {
			t.Errorf("%q: %v, want %v", search, got, want)
		}
	}
}
