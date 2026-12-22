package monolog

import (
	"encoding/json"
	"strings"
)

// Failure: a record of level ERROR or above.
func (p *previewMapper) Failure(payload json.RawMessage) (string, bool) {
	var data struct {
		Message   string `json:"message"`
		Channel   string `json:"channel"`
		LevelName string `json:"level_name"`
	}
	if json.Unmarshal(payload, &data) != nil {
		return "", false
	}
	switch strings.ToUpper(data.LevelName) {
	case "ERROR", "CRITICAL", "ALERT", "EMERGENCY":
		return data.Channel + "." + strings.ToUpper(data.LevelName) + ": " + data.Message, true
	}
	return "", false
}
