package phpjson

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestMap(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want Map[any]
		err  bool
	}{
		{in: `[]`, want: Map[any]{}},
		{in: ` [ ] `, want: Map[any]{}},
		{in: `{}`, want: Map[any]{}},
		{in: `{"a":1}`, want: Map[any]{"a": 1.0}},
		{in: `["prod","api"]`, want: Map[any]{"0": "prod", "1": "api"}},
		{in: `null`},
		{in: `"x"`, err: true},
	} {
		var got struct{ M Map[any] }
		err := json.Unmarshal([]byte(`{"M":`+tc.in+`}`), &got)
		if (err != nil) != tc.err || !reflect.DeepEqual(got.M, tc.want) {
			t.Errorf("%s: got %#v, %v; want %#v", tc.in, got.M, err, tc.want)
		}
	}
}

func TestUnmarshal(t *testing.T) {
	for in, ok := range map[string]bool{`[]`: true, ` [ ] `: true, `{}`: true, `null`: true, `{"a":1}`: true, `[1]`: false, `[[]]`: false, `"x"`: false} {
		var v struct{ A int }
		if err := Unmarshal([]byte(in), &v); (err == nil) != ok {
			t.Errorf("%s: %v, want ok=%v", in, err, ok)
		}
	}
}
