// Package phpjson reads JSON written by PHP. PHP has one array type for lists
// and maps: json_encode writes an empty map as [], and a map with the keys
// 0, 1, 2… as a list. Decoded into a Go map or struct, either one fails and
// takes the whole document with it.
package phpjson

import (
	"bytes"
	"encoding/json"
	"strconv"
)

// Map is a map[string]V that also takes a JSON list, as PHP means it: the
// keys are the positions "0", "1"…, and [] is an empty map.
type Map[V any] map[string]V

func (m *Map[V]) UnmarshalJSON(data []byte) error {
	if !isList(data) {
		return json.Unmarshal(data, (*map[string]V)(m))
	}
	var list []V
	if err := json.Unmarshal(data, &list); err != nil {
		return err
	}
	out := make(Map[V], len(list))
	for i, v := range list {
		out[strconv.Itoa(i)] = v
	}
	*m = out
	return nil
}

// Unmarshal is json.Unmarshal into a struct that takes [] as {}: v is left as
// it is. A list with values is still an error.
func Unmarshal(data []byte, v any) error {
	if isList(data) {
		var list []json.RawMessage
		if json.Unmarshal(data, &list) == nil && len(list) == 0 {
			return nil
		}
	}
	return json.Unmarshal(data, v)
}

func isList(data []byte) bool {
	data = bytes.TrimSpace(data)
	return len(data) > 0 && data[0] == '['
}
