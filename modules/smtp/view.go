package smtp

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/htmltext"
)

func (p *previewMapper) FieldNames() []string {
	return []string{"subject", "from", "to", "cc", "bcc", event.FieldTrace}
}

// viewed is a mail with all of its addresses, as View and Text show it.
type viewed struct {
	*ParsedEmail
	fields map[string]json.RawMessage
}

func readViewed(payload json.RawMessage) (viewed, bool) {
	data, f, err := readMail(payload)
	if err != nil {
		return viewed{}, false
	}
	// A mail stored by an older version may have none, or another shape.
	_ = json.Unmarshal(f["cc"], &data.Cc)
	_ = json.Unmarshal(f["bcc"], &data.Bcc)
	_ = json.Unmarshal(f["reply_to"], &data.ReplyTo)
	return viewed{data, f}, true
}

// contacts are the addresses, or the names of those without one.
func contacts(list []EmailAddress) []string {
	var out []string
	for _, a := range list {
		if v := event.Plain(a.Email); v != "" {
			out = append(out, v)
		} else if v := event.Plain(a.Name); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// View implements event.Viewer.
func (p *previewMapper) View(payload json.RawMessage) (string, map[string]any) {
	m, ok := readViewed(payload)
	if !ok {
		return "", nil
	}
	from, to := contacts(m.From), contacts(m.To)
	subject := event.Plain(m.Subject)
	summary := subject
	if subject == "" {
		summary = "(no subject)"
	}
	if len(from) > 0 {
		summary += " from " + strings.Join(from, ", ")
	}
	if len(to) > 0 {
		summary += " to " + strings.Join(to, ", ")
	}
	var versions []string
	for _, part := range m.Parts {
		if label := event.Plain(part.Label); label != "" && !slices.Contains(versions, label) {
			versions = append(versions, label)
		}
	}
	if len(versions) > 0 {
		summary += "; versions: " + strings.Join(versions, ", ")
	}
	if c := m.Calendar; c != nil {
		switch {
		case strings.EqualFold(c.Method, "CANCEL"), strings.EqualFold(c.Status, "CANCELLED"):
			summary += "; cancelled invite"
		case strings.EqualFold(c.Method, "REPLY"):
			summary += "; invite reply"
		default:
			summary += "; invite"
		}
	}
	return summary, map[string]any{"subject": subject, "from": from, "to": to, "cc": contacts(m.Cc), "bcc": slices.Clone(m.Bcc)}
}

// Text implements event.Viewer: the headers a reader sees, the text and what
// the HTML says beside it.
func (p *previewMapper) Text(payload json.RawMessage) string {
	m, ok := readViewed(payload)
	if !ok {
		return ""
	}
	people := func(list []EmailAddress) string {
		var out []string
		for _, a := range list {
			if a.Name != "" && a.Email != "" {
				out = append(out, a.Name+" <"+a.Email+">")
			} else {
				out = append(out, a.Name+a.Email)
			}
		}
		return strings.Join(out, ", ")
	}
	var t event.TextLines
	t.Line("Subject", m.Subject)
	t.Line("From", people(m.From))
	t.Line("To", people(m.To))
	t.Line("Cc", people(m.Cc))
	t.Line("Bcc", strings.Join(m.Bcc, ", "))
	t.Line("Reply-To", people(m.ReplyTo))
	if r := m.Rejected; r != nil {
		t.Line("Rejected", event.JSONText(r))
	}
	if c := m.Calendar; c != nil {
		t.Section("Invite", c)
	}
	var text, html string
	_ = json.Unmarshal(m.fields["text"], &text)
	_ = json.Unmarshal(m.fields["html"], &html)
	t.Section("Text", strings.ReplaceAll(text, "\r\n", "\n"))
	if html = htmltext.FromHTML(html, 2*len(html)+1); strings.Join(strings.Fields(html), " ") != strings.Join(strings.Fields(text), " ") {
		t.Section("HTML as text", html)
	}
	return t.String()
}
