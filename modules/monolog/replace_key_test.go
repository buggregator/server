package monolog

import (
	"context"
	"net"
	"sync"
	"testing"

	"github.com/buggregator/server/v2/internal/event"
)

type incomingRecorder struct {
	mu  sync.Mutex
	got []*event.Incoming
}

func (r *incomingRecorder) HandleIncoming(_ context.Context, inc *event.Incoming) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, inc)
	return nil
}

func TestTCPHandler_ReplaceKey(t *testing.T) {
	cases := []struct {
		name, record, want string
	}{
		{"context", `{"message":"m","context":{"replace_key":"health"},"extra":{}}`, "health"},
		{"extra", `{"message":"m","context":{},"extra":{"replace_key":"queue"}}`, "queue"},
		{"context wins", `{"message":"m","context":{"replace_key":"a"},"extra":{"replace_key":"b"}}`, "a"},
		{"none", `{"message":"m","context":{},"extra":{}}`, ""},
		{"not a string", `{"message":"m","context":{"replace_key":5}}`, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := &incomingRecorder{}
			server, client := net.Pipe()
			done := make(chan struct{})
			go func() { (&tcpHandler{eventService: rec}).HandleConnection(server); close(done) }()
			client.Write([]byte(c.record + "\n"))
			client.Close()
			<-done
			if len(rec.got) != 1 {
				t.Fatalf("got %d events", len(rec.got))
			}
			if rec.got[0].ReplaceKey != c.want {
				t.Errorf("ReplaceKey = %q, want %q", rec.got[0].ReplaceKey, c.want)
			}
		})
	}
}
