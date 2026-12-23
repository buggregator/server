package sms

import (
	"encoding/json"
	"fmt"
)

type previewMapper struct{}

// ToPreview returns full payload (same as PHP — preview includes all fields).
func (p *previewMapper) ToPreview(payload json.RawMessage) (json.RawMessage, error) {
	return payload, nil
}

func (p *previewMapper) ToSearchableText(payload json.RawMessage) string {
	var msg SmsMessage
	if json.Unmarshal(payload, &msg) != nil {
		return ""
	}
	return fmt.Sprintf("%s %s %s", msg.From, msg.To, msg.Message)
}

// SearchText is what full-text search (GET /api/events?q=) finds the event
// by: sender, recipients and text.
func (p *previewMapper) SearchText(payload json.RawMessage) string {
	return p.ToSearchableText(payload)
}
