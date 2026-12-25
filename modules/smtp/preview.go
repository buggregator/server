package smtp

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"mime"
	"strings"

	"github.com/buggregator/server/v2/internal/event"
)

const (
	excerptLen         = 600 // characters of the text on a card
	previewAttachments = 5   // names of attachments on a card
	// The search text: this much of who wrote what to whom, and the
	// beginning of the mail's text in the rest of what the index takes.
	searchHeadLen = event.MaxSearchTextLen / 2
)

type previewMapper struct {
	db *sql.DB // attachment names; nil: none
}

var _ event.EventPreviewMapper = (*previewMapper)(nil)

// readMail decodes a stored mail without its bodies, raw source and the
// contents of its parts; the bodies stay undecoded in the fields.
func readMail(payload json.RawMessage) (*ParsedEmail, map[string]json.RawMessage, error) {
	f, err := payloadFields(payload)
	if err != nil {
		return nil, nil, err
	}
	var data ParsedEmail
	for key, to := range map[string]any{
		"subject": &data.Subject, "from": &data.From, "to": &data.To,
		"parts": &data.Parts, "calendar": &data.Calendar,
		"rejected": &data.Rejected, "attempt": &data.Attempt, "rejected_recipients": &data.RejectedRecipients,
	} {
		if v, ok := f[key]; ok {
			if err := json.Unmarshal(v, to); err != nil {
				return nil, nil, err
			}
		}
	}
	return &data, f, nil
}

func (p *previewMapper) ToPreview(payload json.RawMessage) (json.RawMessage, error) {
	return p.ToEventPreview(event.Event{Payload: payload})
}

// ToEventPreview is what a card shows of a mail. Built on read, so mails
// stored by older versions have it too.
func (p *previewMapper) ToEventPreview(ev event.Event) (json.RawMessage, error) {
	data, f, err := readMail(ev.Payload)
	if err != nil {
		return ev.Payload, nil
	}

	hasHTML := bodyStart(f["html"], 1, func(s string, _ int) string { return strings.TrimSpace(s) }) != ""
	preview := map[string]any{
		"subject":  data.Subject,
		"from":     data.From,
		"to":       data.To,
		"has_html": hasHTML,
	}
	// One more character than the excerpt takes, each up to 4 bytes.
	if text := excerpt(mailText(f, data.Calendar, 4*(excerptLen+1)), excerptLen); text != "" {
		preview["excerpt"] = text
	}
	if n, names := p.attachments(ev.UUID, f["html"]); n > 0 {
		preview["attachments"] = map[string]any{"count": n, "names": names}
	}
	// Badges for the list: which other versions the message has, and its
	// invite. Omitted for an ordinary message.
	if len(data.Parts) > 0 {
		parts := make([]map[string]string, 0, len(data.Parts))
		for _, p := range data.Parts {
			parts = append(parts, map[string]string{"type": p.Type, "label": p.Label})
		}
		preview["parts"] = parts
	}
	// SMTP mock rules (#531): the feed card marks a refused message.
	if data.Rejected != nil {
		preview["rejected"] = data.Rejected
	}
	if data.Attempt {
		preview["attempt"] = true
	}
	if len(data.RejectedRecipients) > 0 {
		preview["rejected_recipients"] = data.RejectedRecipients
	}
	if c := data.Calendar; c != nil {
		preview["calendar"] = map[string]any{"summary": c.Summary, "method": c.Method, "start": c.Start, "end": c.End, "tz": c.TZ, "all_day": c.AllDay}
	}
	b, _ := json.Marshal(preview)
	return b, nil
}

// attachments counts the files of a mail and names the first of them. A
// picture the HTML shows is part of the text, not a file to a reader.
func (p *previewMapper) attachments(uuid string, html json.RawMessage) (count int, names []string) {
	if p.db == nil || uuid == "" {
		return 0, nil
	}
	rows, err := p.db.QueryContext(context.Background(),
		`SELECT uuid, name, content_id FROM smtp_attachments WHERE event_uuid = ? ORDER BY rowid`, uuid)
	if err != nil {
		slog.Warn("smtp: failed to list attachments for a preview", "uuid", uuid, "err", err)
		return 0, nil
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		var cid sql.NullString
		if err := rows.Scan(&id, &name, &cid); err != nil {
			slog.Warn("smtp: failed to read an attachment for a preview", "uuid", uuid, "err", err)
			return 0, nil
		}
		if cid.String != "" && bytes.Contains(html, []byte("/preview/"+id)) {
			continue
		}
		if count++; count <= previewAttachments {
			if d, err := new(mime.WordDecoder).DecodeHeader(name); err == nil {
				name = d
			}
			names = append(names, name)
		}
	}
	if err := rows.Err(); err != nil {
		slog.Warn("smtp: failed to list attachments for a preview", "uuid", uuid, "err", err)
		return 0, nil
	}
	return count, names
}

// searchTexts returns what a mail is found by: its head (subject, addresses,
// invite) and the beginning of its text on one line, so that words around a
// line break are found as a phrase.
func searchTexts(payload json.RawMessage) (head, text string) {
	data, f, err := readMail(payload)
	if err != nil {
		return "", ""
	}
	head = data.Subject
	for _, addr := range data.From {
		head += fmt.Sprintf(" %s %s", addr.Name, addr.Email)
	}
	for _, addr := range data.To {
		head += fmt.Sprintf(" %s %s", addr.Name, addr.Email)
	}
	if data.Calendar != nil {
		head += " " + data.Calendar.Summary
	}
	n := event.MaxSearchTextLen - 1 - min(len(head), searchHeadLen)
	text = strings.Join(strings.Fields(mailText(f, data.Calendar, n)), " ")
	return head, event.TruncateText(text, n)
}

// ToSearchableText is what the search field of the feed looks in.
func (p *previewMapper) ToSearchableText(payload json.RawMessage) string {
	head, text := searchTexts(payload)
	return strings.TrimSpace(head + " " + text)
}

// SearchText is what full-text search (GET /api/events?q=) finds the mail by:
// the same, but a long list of recipients is cut and leaves room for the text.
func (p *previewMapper) SearchText(payload json.RawMessage) string {
	head, text := searchTexts(payload)
	return strings.TrimSpace(event.TruncateText(head, searchHeadLen) + " " + text)
}
