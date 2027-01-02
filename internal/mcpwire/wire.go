// Package mcpwire is what «buggregator mcp-tap» and the MCP debugger of the
// server say to each other: frames, one JSON per line, sent to Path.
package mcpwire

import (
	"encoding/json"
	"strings"
	"time"
)

// Version of the frames. The server refuses a newer one.
const Version = 1

// Path takes the frames, by POST.
const Path = "/mcp/_tap"

const (
	// Beat is how often a tap with nothing to say shows that it is there.
	Beat = 15 * time.Second
	// MaxLine is the longest message that is recorded with its contents.
	MaxLine = 32 << 20
	// MaxBatch is the longest body the server reads: hiding a secret can make
	// a message a little longer.
	MaxBatch = MaxLine + 8<<20
)

// Kinds of frames.
const (
	Start   = "start"   // the program: the first line of every batch, so that any batch can be the first the server sees
	Message = "message" // a line of the protocol
	Stray   = "stray"   // a line on stdout that is no message
	Stderr  = "stderr"
	End     = "end"
)

// ByRepeat is the source of a program that «buggregator mcp repeat» started: a
// person calls, not an agent.
const ByRepeat = "repeat"

// Directions of a message.
const (
	In  = "in"  // agent to program
	Out = "out" // program to agent
)

// Frame is one thing that happened. Its secrets are hidden already.
type Frame struct {
	V     int       `json:"v"`
	Start string    `json:"start"` // a UUID of this run of the program
	Seq   int       `json:"seq"`   // grows by one; a frame seen before is ignored
	At    time.Time `json:"at"`
	Kind  string    `json:"kind"`

	// Start.
	Server  string     `json:"server,omitempty"`
	Project string     `json:"project,omitempty"`
	Command []string   `json:"command,omitempty"`
	Content string     `json:"content,omitempty"` // names: contents are left out
	PPID    int        `json:"ppid,omitempty"`
	Tap     string     `json:"tap,omitempty"`     // its version
	Source  string     `json:"source,omitempty"`  // ByRepeat, else an agent calls
	Dropped int        `json:"dropped,omitempty"` // frames lost so far
	Now     *time.Time `json:"now,omitempty"`     // the clock of the tap when it sent the batch

	// Message, stray, stderr.
	Dir    string          `json:"dir,omitempty"`
	Size   int             `json:"size,omitempty"` // as it passed, in bytes
	Msg    json.RawMessage `json:"msg,omitempty"`  // missing: longer than MaxLine
	Traced bool            `json:"traced,omitempty"`
	Text   string          `json:"text,omitempty"`
	Count  int             `json:"count,omitempty"` // stray lines in this frame, 0 is one

	// Message, what a rule did: to the call, or to its answer. Msg and Size are as
	// the agent had it, but the tools in Hidden are still on the list of Msg.
	Did    *Change  `json:"did,omitempty"`
	Hidden []string `json:"hidden,omitempty"`
	Own    bool     `json:"own,omitempty"` // an answer in the place of the program

	// End.
	ExitCode *int   `json:"exit_code,omitempty"`
	Signal   string `json:"signal,omitempty"`
	LivedMs  int64  `json:"lived_ms,omitempty"`
	Error    string `json:"error,omitempty"` // why the program could not be started
}

// Name makes a name of a server out of any text: small letters, digits and -,
// up to 40. "" when nothing is left.
func Name(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
		if b.Len() == 40 {
			break
		}
	}
	return strings.TrimRight(b.String(), "-")
}

// Destructive is what a server says of a tool: true, false, or nil when it says
// nothing, or nothing readable. Nothing is not «safe»: by the protocol such a tool may destroy.
// Destructive false is a word of the server too: the tool only adds. The page and
// «mcp repeat» ask before a call unless this is false.
func Destructive(tool json.RawMessage) any {
	var of struct {
		Annotations struct {
			ReadOnly    json.RawMessage `json:"readOnlyHint"`
			Destructive json.RawMessage `json:"destructiveHint"`
		}
	}
	_ = json.Unmarshal(tool, &of)
	switch {
	case string(of.Annotations.ReadOnly) == "true", string(of.Annotations.Destructive) == "false":
		return false
	case string(of.Annotations.Destructive) == "true":
		return true
	}
	return nil
}
