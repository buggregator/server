package ws

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"nhooyr.io/websocket"
)

// slowClients is how many clients of the hub are marked slow.
func slowClients(h *Hub) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	n := 0
	for c := range h.clients {
		select {
		case <-c.slow:
			n++
		default:
		}
	}
	return n
}

// within fails the test when f takes longer than d.
func within(t *testing.T, d time.Duration, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s blocked for %v", what, d)
	}
}

// A client that stops reading holds up neither Broadcast, nor the other
// clients, nor a new connection; once its queue is full it is closed.
func TestHub_SlowClientHoldsUpNobody(t *testing.T) {
	h := NewHub()
	h.writeTimeout = time.Minute // the full queue must end it, not the timeout
	stuck, fast := dialHub(t, h), dialHub(t, h)
	fast.conn.SetReadLimit(1 << 20)
	stuck.conn.SetReadLimit(1 << 20)
	waitClients(t, h, 2)

	pad := strings.Repeat("x", 128<<10)
	sent := 0
	for ; slowClients(h) == 0; sent++ {
		if sent == 2000 {
			t.Fatal("the stuck client was never marked slow")
		}
		within(t, 5*time.Second, "Broadcast", func() {
			h.Broadcast("events.project.default", "event.received", map[string]any{"n": sent, "pad": pad})
		})
		pub, _ := pushOf(fast.next())["pub"].(map[string]any)
		data, _ := pub["data"].(map[string]any)
		body, _ := data["data"].(map[string]any)
		if body["n"] != float64(sent) {
			t.Fatalf("the fast client got n=%v, want %d", body["n"], sent)
		}
	}
	if sent <= sendQueueSize {
		t.Errorf("marked slow after %d messages, the queue holds %d", sent, sendQueueSize)
	}

	late := dialHub(t, h)
	waitClients(t, h, 3)
	late.send(`{"id":1,"connect":{}}`)
	if m := late.next(); m["connect"] == nil {
		t.Errorf("a new client got %v, want its connect reply", m)
	}

	if code := stuck.closedWith(); code != websocket.StatusPolicyViolation {
		t.Errorf("stuck client closed with %v, want %v", code, websocket.StatusPolicyViolation)
	}
	waitClients(t, h, 2)
}

// A write that does not finish in time ends the socket.
func TestHub_WriteTimeoutDropsClient(t *testing.T) {
	h := NewHub()
	h.writeTimeout = 100 * time.Millisecond
	dialHub(t, h)
	waitClients(t, h, 1)
	// More than the socket buffers of both ends take.
	h.Broadcast("events.project.default", "event.received", strings.Repeat("x", 64<<20))
	waitClients(t, h, 0)
}

// Many commands at once are all answered, in order: the answers wait for
// room in the queue and do not close the client as slow.
func TestHub_ManyCommandsAllAnswered(t *testing.T) {
	const n = sendQueueSize * 4
	h := NewHub()
	c := dialHub(t, h)
	var cmds strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&cmds, "{\"id\":%d}\n", i)
	}
	c.send(cmds.String())
	for i := 1; i <= n; i++ {
		if m := c.next(); m["id"] != float64(i) {
			t.Fatalf("answer %d = %v", i, m)
		}
	}
}
