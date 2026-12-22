package vardumper

import (
	"context"
	"encoding/json"
	"net"
	"testing"

	"github.com/buggregator/server/v2/internal/event"
)

type incomingRecorder struct{ got []*event.Incoming }

func (r *incomingRecorder) HandleIncoming(_ context.Context, inc *event.Incoming) error {
	r.got = append(r.got, inc)
	return nil
}

// Each line of a connection is a dump; one the parser cannot read is skipped
// and the next ones still arrive.
func TestTCPHandler_Dumps(t *testing.T) {
	p, _ := startFakeParser(t)
	rec := &incomingRecorder{}
	m := New("127.0.0.1:9912")
	m.SetEventService(rec)
	if s := m.TCPServers(); s != nil {
		t.Fatalf("a module without the parser gave servers: %v", s)
	}
	m.php = p
	servers := m.TCPServers()
	if len(servers) != 1 {
		t.Fatalf("TCP servers = %+v", servers)
	}

	server, client := net.Pipe()
	done := make(chan struct{})
	go func() { servers[0].Handler.HandleConnection(server); close(done) }()
	for _, line := range []string{"one", "", "fatal", "two"} {
		if _, err := client.Write([]byte(line + "\n")); err != nil {
			t.Fatal(err)
		}
	}
	client.Close()
	<-done

	if len(rec.got) != 2 {
		t.Fatalf("got %d events, want 2", len(rec.got))
	}
	for i, want := range []string{"one", "two"} {
		var p struct {
			Payload struct{ Type, Value string }
		}
		if err := json.Unmarshal(rec.got[i].Payload, &p); err != nil {
			t.Fatal(err)
		}
		if rec.got[i].Type != "var-dump" || p.Payload.Type != "string" || p.Payload.Value != want {
			t.Errorf("event %d = %s %s, want the dump %q", i, rec.got[i].Type, rec.got[i].Payload, want)
		}
	}
}
