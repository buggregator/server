package luaplugins

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/event"
)

// A try-out runs a plugin that need not be saved and stores nothing: on the
// request of a stored event, or, when the plugin has a port, on bytes as a
// client would send them.

// maxTried messages of one try-out are run.
const maxTried = 20

type tryInput struct {
	Source string `json:"source,omitempty" jsonschema:"Text of the plugin file to try"`
	Name   string `json:"name,omitempty" jsonschema:"Instead of source: try this saved plugin. With source: the name it runs under"`
	Event  string `json:"event,omitempty" jsonschema:"uuid of a stored event the plugin gets: an http-dump or plugin event (http_list, events_list) for its request; for a plugin with listen a plugin event of a port, a failed one too"`
	Text   string `json:"text,omitempty" jsonschema:"For a plugin with listen, instead of event: what a client sends over one connection, as text"`
	Hex    string `json:"hex,omitempty" jsonschema:"The same for bytes that are no text: hex digits, white space is ignored"`
	Bytes  string `json:"bytes,omitempty" jsonschema:"The same in base64"`
}

type tryResult struct {
	Taken      bool      `json:"taken"`
	Why        string    `json:"why"` // what did not hold
	Card       *Card     `json:"card"`
	Error      string    `json:"error"`
	Warnings   []string  `json:"warnings"`
	Reply      *tryReply `json:"reply,omitempty"`
	DurationMs float64   `json:"duration_ms"`
	// Of a plugin with listen, whose cards are in the messages.
	Messages []tryMessage `json:"messages,omitempty"`
	Rest     []byte       `json:"rest,omitempty"` // bytes after the last message
	RestText string       `json:"rest_text,omitempty"`
}

// tryReply is what the sender of a request would get; Body is shown as text.
type tryReply struct {
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
}

// tryMessage is one message of the stream. The API gives exact bytes, the MCP
// tool readable ones.
type tryMessage struct {
	Bytes      []byte   `json:"bytes,omitempty"`
	BytesText  string   `json:"bytes_text,omitempty"`
	Card       *Card    `json:"card"`
	Reply      []byte   `json:"reply,omitempty"`
	ReplyText  string   `json:"reply_text,omitempty"`
	Error      string   `json:"error"`
	Warnings   []string `json:"warnings"`
	Close      bool     `json:"close"`
	DurationMs float64  `json:"duration_ms"`
}

// readable turns the bytes into text for an agent.
func (out *tryResult) readable() {
	turn := func(b *[]byte, text *string) {
		if len(*b) > 0 {
			*text, *b = readable(*b, maxFailed), nil
		}
	}
	turn(&out.Rest, &out.RestText)
	for i := range out.Messages {
		m := &out.Messages[i]
		turn(&m.Bytes, &m.BytesText)
		turn(&m.Reply, &m.ReplyText)
	}
}

// try runs a plugin on what in names. Its text comes from outside, so it gets
// a process of its own that ends with it.
func (m *Module) try(ctx context.Context, in tryInput) (*tryResult, error) {
	if m.folder == nil {
		return nil, errOff
	}
	switch {
	case in.Source == "" && in.Name == "":
		return nil, refuse(http.StatusUnprocessableEntity, "give source or name")
	case len(in.Source) > maxFile:
		return nil, refuse(http.StatusUnprocessableEntity, "source is over %d KB", maxFile>>10)
	case in.Name != "" && checkName(in.Name) != nil:
		return nil, refuse(http.StatusUnprocessableEntity, "%v", checkName(in.Name))
	case in.Source == "":
		e, err := m.find(in.Name)
		if err != nil {
			return nil, err
		}
		in.Source = e.source
	case in.Name == "":
		in.Name = "plugin"
	}
	given := 0
	for _, s := range []string{in.Event, in.Text, in.Hex, in.Bytes} {
		if s != "" {
			given++
		}
	}
	if given != 1 {
		return nil, refuse(http.StatusUnprocessableEntity, "give one of event, text, hex and bytes")
	}
	var ev *event.Event
	var sent []byte
	var err error
	if in.Event == "" {
		sent, err = in.stream()
	} else if ev, err = m.store.FindByUUID(ctx, in.Event); errors.Is(err, event.ErrNotFound) || err == nil && ev == nil {
		err = refuse(http.StatusNotFound, "no event %q", in.Event)
	}
	if err != nil {
		return nil, err
	}

	out := &tryResult{Warnings: []string{}}
	var refused error
	if err := m.trial(ctx, func(w *process) { refused = out.run(ctx, w, in, ev, sent, m.workers.limit) }); err != nil {
		return nil, err
	}
	if refused != nil {
		return nil, refused
	}
	return out, nil
}

// stream is what the input itself holds for a port.
func (in *tryInput) stream() (b []byte, err error) {
	switch {
	case in.Text != "":
		b = []byte(in.Text)
	case in.Hex != "":
		if b, err = hex.DecodeString(strings.Join(strings.Fields(in.Hex), "")); err != nil {
			return nil, refuse(http.StatusUnprocessableEntity, "hex is not readable: %v", err)
		}
	default:
		if b, err = base64.StdEncoding.DecodeString(in.Bytes); err != nil {
			return nil, refuse(http.StatusUnprocessableEntity, "bytes is not base64: %v", err)
		}
	}
	if len(b) > maxMessage {
		return nil, refuse(http.StatusUnprocessableEntity, "over %d KB to send", maxMessage>>10)
	}
	return b, nil
}

// trial runs f with a process of its own, a few at a time.
func (m *Module) trial(ctx context.Context, f func(w *process)) error {
	select {
	case m.trying <- struct{}{}:
		defer func() { <-m.trying }()
	case <-ctx.Done():
		return ctx.Err()
	}
	return m.workers.once(f)
}

// run gives an error when the plugin cannot be tried on what was given.
func (out *tryResult) run(ctx context.Context, w *process, in tryInput, ev *event.Event, sent []byte, limit time.Duration) error {
	res := w.do(job{Name: in.Name, Source: in.Source}, limit)
	if out.Error = res.Error; res.Info == nil {
		return nil
	}
	out.Warnings = append(out.Warnings, res.Info.Warnings...)
	l := res.Info.Listen
	if l != nil && (ev == nil || res.Info.Takes == nil || isMessage(ev)) {
		at := message{Port: l.Port, Remote: "127.0.0.1:50000", Project: defaultProject}
		if ev != nil {
			var err error
			if sent, at.Remote, err = storedMessage(ev); err != nil {
				return err
			}
		}
		out.runPort(ctx, w, in, l, at, sent, limit)
		return nil
	}
	if ev == nil {
		return refuse(http.StatusUnprocessableEntity, "text, hex and bytes are for a plugin with listen; this one reads HTTP requests, give event")
	}
	req, err := storedRequest(ev)
	if err != nil {
		return err
	}
	if !res.Info.reads(req.format(), len(req.Body)) {
		if len(req.Body) > maxBody {
			return refuse(http.StatusUnprocessableEntity, "the event's JSON is over %d MB: only a plugin with takes.format = \"any\" gets it", maxBody>>20)
		}
		out.Why = "format"
		return nil
	}
	if out.Why = res.Info.Takes.miss(req.Method, req.Path, req.Headers, req.decoded); out.Why != "" {
		return nil
	}
	start := time.Now()
	res = w.do(job{Name: in.Name, Source: in.Source, Request: req}, limit)
	out.DurationMs = millis(time.Since(start))
	out.Taken, out.Card, out.Error = res.parsing, res.Card, res.Error
	out.Warnings = append(out.Warnings, res.Warnings...)
	if !out.Taken && out.Error == "" {
		out.Why = "match"
	}
	if r := res.HTTPReply; r != nil {
		out.Reply = &tryReply{r.Status, r.Headers, strings.ToValidUTF8(string(r.Body), "\uFFFD")}
	}
	return nil
}

func millis(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// runPort does what the port would with a client that sends the bytes and
// closes its sending side.
func (out *tryResult) runPort(ctx context.Context, w *process, in tryInput, l *listen, at message, sent []byte, limit time.Duration) {
	var last result
	do := func(j job) result {
		j.Name, j.Source = in.Name, in.Source
		last = w.do(j, limit)
		return last
	}
	c := cutter{listen: l, ask: do, buf: sent, eof: true}
	var ran time.Duration
	defer func() {
		out.Taken, out.Rest, out.DurationMs = len(out.Messages) > 0, c.buf, millis(ran)
	}()
	for len(c.buf) > 0 && ctx.Err() == nil {
		if len(out.Messages) == maxTried {
			out.Warnings = append(out.Warnings, fmt.Sprintf("only the first %d messages were run", maxTried))
			return
		}
		whole, msg, err := c.next()
		if err != nil {
			out.Error = err.Error()
			return
		}
		if whole == 0 {
			out.Error = errCutOff
			return
		}
		c.drop(whole)
		at.Bytes = msg
		at.Number++
		start := time.Now()
		res := do(job{Message: &at})
		took := time.Since(start)
		ran += took
		one := tryMessage{Bytes: msg, Card: res.Card, Reply: res.Reply, Error: res.Error,
			Warnings: append([]string{}, res.Warnings...), Close: res.Close, DurationMs: millis(took)}
		out.Messages = append(out.Messages, one)
		if res.State != nil {
			at.State = *res.State
		}
		if last.capped { // its process is gone, a real plugin would be paused
			if len(c.buf) > 0 {
				out.Warnings = append(out.Warnings, "the messages after the one that ended the plugin's process were not run")
			}
			return
		}
		if res.Close {
			if len(c.buf) > 0 {
				out.Warnings = append(out.Warnings, "the plugin closed the connection before the last bytes")
			}
			return
		}
	}
}

// isMessage reports whether the event came over a port.
func isMessage(ev *event.Event) bool {
	_, _, err := storedMessage(ev)
	return err == nil
}

// storedMessage is what a stored event of a port holds.
func storedMessage(ev *event.Event) (sent []byte, remote string, err error) {
	var p struct {
		Request requestInfo `json:"request"`
	}
	if ev.Type != Type || json.Unmarshal(ev.Payload, &p) != nil || p.Request.Method != methodTCP || len(p.Request.Bytes) == 0 {
		return nil, "", refuse(http.StatusUnprocessableEntity, "the event holds no message of a port: give text, hex or bytes, or a plugin event of a port")
	}
	return p.Request.Bytes, p.Request.Host, nil
}
