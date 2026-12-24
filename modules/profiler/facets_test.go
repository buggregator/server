package profiler

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/buggregator/server/v2/internal/event"
)

func TestFacets(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload string
		want    map[string][]string
	}{
		{"hostname and tags", `{"profile":{},"app_name":"shop","hostname":"worker-3","date":1711800000,"tags":{"route":"/cart","php":"8.3"}}`,
			map[string][]string{"host": {"worker-3"}, "tag:php": {"8.3"}, "tag:route": {"/cart"}}},
		{"trace of a Sentry profile", `{"trace_id":"0af7651916cd43dd8448eb211c80319c","hostname":""}`,
			map[string][]string{"trace": {"0af7651916cd43dd8448eb211c80319c"}}},
		{"not json", `x`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := event.FacetMap((&previewMapper{}).Facets(json.RawMessage(tc.payload)))
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}
