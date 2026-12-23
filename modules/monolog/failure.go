package monolog

import (
	"encoding/json"
	"strings"

	"github.com/buggregator/server/v2/internal/event"
)

// levelError is Monolog's number for ERROR; the levels above are higher.
const levelError = 400

// Failure: a record of level ERROR or above, by level_name or by the number
// in level. Fields are read one by one, so an odd one hides no error.
func (p *previewMapper) Failure(payload json.RawMessage) (string, bool) {
	var data map[string]any
	if json.Unmarshal(payload, &data) != nil {
		return "", false
	}
	name, _ := data["level_name"].(string)
	name = strings.ToUpper(name)
	switch name {
	case "ERROR", "CRITICAL", "ALERT", "EMERGENCY":
	default:
		if level, _ := data["level"].(float64); level < levelError {
			return "", false
		}
		if name == "" {
			name = "ERROR"
		}
	}
	message := event.ScalarString(data["message"])
	if message == "" && data["message"] != nil {
		b, _ := json.Marshal(data["message"])
		message = string(b)
	}
	return event.ScalarString(data["channel"]) + "." + name + ": " + message, true
}
