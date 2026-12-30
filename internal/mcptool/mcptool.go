// Package mcptool holds what the MCP tools of several modules share: the
// result format, limits, text cuts and a filtered read of stored events.
package mcptool

import (
	"bytes"
	"context"
	"encoding/json"
	"html"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/buggregator/server/v2/internal/event"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// JSON is a tool result with v as indented JSON; "<", ">" and "&" stay readable.
func JSON(v any) *sdkmcp.CallToolResult {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
	return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: strings.TrimRight(buf.String(), "\n")}}}
}

// Limit is the asked limit n within 1..most, or def when n is not given.
func Limit(n, def, most int) int {
	if n <= 0 {
		return def
	}
	return min(n, most)
}

// Cut shortens s to at most n bytes on a rune border and says whether it did.
func Cut(s string, n int) (string, bool) {
	if len(s) <= n {
		return s, false
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n], true
}

// Line is s on one line, at most n bytes, with "…" when cut.
func Line(s string, n int) string {
	s, cut := Cut(strings.Join(strings.Fields(s), " "), n)
	if cut {
		s += "…"
	}
	return s
}

var (
	reHidden = regexp.MustCompile(`(?is)<style\b.*?</style\s*>|<script\b.*?</script\s*>|<!--.*?-->|<![^>]*>|<\?xml\b[^>]*>`)
	reTag    = regexp.MustCompile(`</?[a-zA-Z][^>]*>`)
)

// PlainText is the text of an HTML fragment: styles, scripts, comments and
// declarations (DOCTYPE, <![if]>, <?xml?>) dropped, each tag replaced by sep, entities decoded.
func PlainText(s, sep string) string {
	return html.UnescapeString(reTag.ReplaceAllString(reHidden.ReplaceAllString(s, ""), sep))
}

// Time formats an event timestamp (unix seconds) for a tool result.
func Time(ts float64) string {
	return time.UnixMicro(int64(ts * 1e6)).UTC().Format("2006-01-02T15:04:05.000Z")
}

// Now is the current time as a cursor for a "since" input.
func Now() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000000Z") }

// ParseTime reads a moment: RFC 3339, or unix seconds or milliseconds.
func ParseTime(s string) (float64, bool) {
	s = event.CursorTime(strings.TrimSpace(s))
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return float64(t.UnixMicro()) / 1e6, true
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || !(f > 0) || f > 1e15 {
		return 0, false
	}
	if f > 1e11 {
		f /= 1000
	}
	return f, true
}

const (
	scanBatch = 50
	scanMax   = 5000
)

// Find returns the newest events of opts that match, at most limit, reading
// in batches: a payload filter has no index. complete is false when it
// stopped after scanMax events with older ones left unread.
func Find(ctx context.Context, store event.Store, opts event.FindOptions, limit int, match func(event.Event) bool) (found []event.Event, complete bool, err error) {
	if opts.To == 0 {
		// Events stored meanwhile must not shift the offsets.
		opts.To = float64(time.Now().UnixMicro()) / 1e6
	}
	opts.Limit = scanBatch
	for opts.Offset = 0; opts.Offset < scanMax; opts.Offset += scanBatch {
		batch, err := store.FindAll(ctx, opts)
		if err != nil {
			return nil, false, err
		}
		for _, ev := range batch {
			if !match(ev) {
				continue
			}
			if found = append(found, ev); len(found) == limit {
				return found, true, nil
			}
		}
		if len(batch) < scanBatch {
			return found, true, nil
		}
	}
	return found, false, nil
}
