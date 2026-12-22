package monolog

import (
	"encoding/json"
	"net"
	"testing"
)

// One connection carries many records: each valid line is an event, in order;
// empty and malformed lines are skipped without ending the connection.
func TestTCPHandler_Lines(t *testing.T) {
	rec := &incomingRecorder{}
	server, client := net.Pipe()
	done := make(chan struct{})
	go func() { (&tcpHandler{eventService: rec}).HandleConnection(server); close(done) }()

	for _, line := range []string{
		`{"message":"one","context":{"project":"shop"}}`,
		``,
		`{"message":`,
		`["not","an","object"]`,
		`{"message":"two","context":[]}`, // PHP encodes an empty context as []
		`{"message":"three","context":{"project":5}}`,
	} {
		if _, err := client.Write([]byte(line + "\n")); err != nil {
			t.Fatal(err)
		}
	}
	client.Close()
	<-done

	want := []struct{ message, project string }{{"one", "shop"}, {"two", ""}, {"three", ""}}
	if len(rec.got) != len(want) {
		t.Fatalf("got %d events, want %d", len(rec.got), len(want))
	}
	for i, w := range want {
		inc := rec.got[i]
		var p struct{ Message string }
		if err := json.Unmarshal(inc.Payload, &p); err != nil {
			t.Fatal(err)
		}
		if inc.Type != "monolog" || p.Message != w.message || inc.Project != w.project {
			t.Errorf("event %d = type %q, message %q, project %q; want monolog, %q, %q", i, inc.Type, p.Message, inc.Project, w.message, w.project)
		}
	}
}

func TestModule_TCPServers(t *testing.T) {
	m := New("127.0.0.1:9913")
	if s := m.TCPServers(); s != nil {
		t.Errorf("a module without the event service gave servers: %v", s)
	}
	m.SetEventService(&incomingRecorder{})
	if s := m.TCPServers(); len(s) != 1 || s[0].Address != "127.0.0.1:9913" || s[0].Handler == nil {
		t.Errorf("TCP servers = %+v", s)
	}
}
