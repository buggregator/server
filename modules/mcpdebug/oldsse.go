package mcpdebug

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/buggregator/server/v2/internal/secrets"
)

// The transport HTTP+SSE of 2024-11-05: GET opens a stream whose first event
// names the address for messages, POST there takes one and answers 202, and
// what the server says to it comes on the stream.

// oldSSEPath is where an agent sends its messages, under /mcp/{name}. The
// address of the server itself would lead it past us.
const oldSSEPath = "_sse/"

// maxHeld is how much of a stream is held until its first event is whole. The
// name of an address is short.
const maxHeld = 64 << 10

// oldSessions are the open streams, by the id in the address the agent got.
type oldSessions struct {
	mu   sync.Mutex
	open map[string]*oldSession
}

type oldSession struct {
	srv      *server
	endpoint *url.URL // of the server
	link     *link    // of the stream
}

func (o *oldSessions) add(s *oldSession) (id string) {
	id = newID()
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.open == nil {
		o.open = map[string]*oldSession{}
	}
	o.open[id] = s
	return id
}

func (o *oldSessions) drop(id string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.open, id)
}

// find is the session a message to the server srv is for, nil for none.
func (o *oldSessions) find(srv *server, id string) *oldSession {
	o.mu.Lock()
	defer o.mu.Unlock()
	if s := o.open[id]; s != nil && s.srv == srv {
		return s
	}
	return nil
}

// endpointOf is the address for messages a server named, seen from its stream
// at base. One elsewhere is refused, as agents do: what an agent sends may have
// keys in it.
func endpointOf(base *url.URL, named string) (*url.URL, error) {
	u, err := base.Parse(strings.TrimSpace(named))
	if err != nil {
		return nil, errors.New("the address for messages it names cannot be read")
	}
	if !sameOrigin(base, u) {
		return nil, fmt.Errorf("it wants messages at another origin, %s", secrets.URL(u.String()))
	}
	u.User, u.Fragment = base.User, ""
	return u, nil
}

func sameOrigin(a, b *url.URL) bool {
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		return map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	return a.Scheme == b.Scheme && strings.EqualFold(a.Hostname(), b.Hostname()) && port(a) == port(b)
}

// openOldSession makes the link of a stream that of a session, and returns the
// address for the agent.
func (m *Module) openOldSession(name string, srv *server, l *link, base *url.URL, named string) (id, address string, err error) {
	endpoint, err := endpointOf(base, named)
	if err != nil {
		return "", "", err
	}
	m.rec.mu.Lock()
	l.session, l.shared, l.sse = newID(), true, true
	m.rec.mu.Unlock()
	id = m.oldSSE.add(&oldSession{srv: srv, endpoint: endpoint, link: l})
	address = "/mcp/" + name + "/" + oldSSEPath + id
	if endpoint.RawQuery != "" {
		address += "?" + endpoint.RawQuery // some agents read the session's id there
	}
	return id, address, nil
}

// onSession is the link of one message to a session: what comes of it is on the
// link of the stream.
func (r *recorder) onSession(s *oldSession, h http.Header, keys *secrets.Keys) *link {
	l := r.link(s.srv, h)
	r.mu.Lock()
	defer r.mu.Unlock()
	s.link.know(keys)
	l.keys.Store(s.link.keys.Load())
	l.session, l.sse, l.stream = s.link.session, true, s.link
	return l
}

// endpointGate passes a stream on and puts another address into its first event
// if that is an «endpoint». Everything else goes through as it is.
type endpointGate struct {
	rewrite func(named string) (string, error)
	held    []byte
	open    bool // the first event is through
}

// pass returns what may go on to the agent.
func (g *endpointGate) pass(chunk []byte) ([]byte, error) {
	if g.open {
		return chunk, nil
	}
	g.held = append(g.held, chunk...)
	var out []byte
	for !g.open {
		end := blockEnd(g.held)
		if end == 0 {
			if len(g.held) > maxHeld {
				g.open = true
			}
			break
		}
		block := g.held[:end]
		named, isEvent, isEndpoint := readBlock(block)
		if isEndpoint {
			address, err := g.rewrite(named)
			if err != nil {
				return out, err
			}
			block = withData(block, address)
		}
		out, g.held, g.open = append(out, block...), g.held[end:], isEvent
	}
	if g.open {
		out, g.held = append(out, g.held...), nil
	}
	return out, nil
}

// cutLine takes the first line, with its end, off b. Without an end it is not
// whole.
func cutLine(b []byte) (line, end, rest []byte, whole bool) {
	i := bytes.IndexAny(b, "\r\n")
	if i < 0 {
		return b, nil, nil, false
	}
	n := i + 1
	if b[i] == '\r' && n < len(b) && b[n] == '\n' {
		n++
	}
	return b[:i], b[i:n], b[n:], true
}

// blockEnd is where the first block of a stream ends, after its empty line; 0
// when that has not come.
func blockEnd(b []byte) int {
	for rest := b; ; {
		line, _, after, whole := cutLine(rest)
		if !whole {
			return 0
		}
		rest = after
		if len(line) == 0 {
			return len(b) - len(rest)
		}
	}
}

// field is the name and the value of a line of a stream.
func field(line []byte) (name, value string) {
	name, value, _ = strings.Cut(string(line), ":")
	return strings.TrimPrefix(name, "\uFEFF"), strings.TrimPrefix(value, " ")
}

func readBlock(b []byte) (data string, isEvent, isEndpoint bool) {
	var lines []string
	kind := ""
	for len(b) > 0 {
		line, _, rest, _ := cutLine(b)
		b = rest
		switch name, value := field(line); name {
		case "event":
			kind = value
		case "data":
			lines = append(lines, value)
		}
	}
	return strings.Join(lines, "\n"), len(lines) > 0, len(lines) > 0 && kind == "endpoint"
}

// withData is a block with other data.
func withData(b []byte, data string) []byte {
	var out []byte
	done := false
	for len(b) > 0 {
		line, end, rest, _ := cutLine(b)
		b = rest
		if name, _ := field(line); name == "data" {
			if done {
				continue
			}
			done, line = true, []byte("data: "+data)
		}
		out = append(append(out, line...), end...)
	}
	return out
}
