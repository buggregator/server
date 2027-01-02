package genai

import (
	"crypto/sha256"
	"encoding/binary"
	"strings"
	"unicode"
)

// Providers keep no chat: an app sends the whole history with every call. So a
// call continues the one whose messages and answer are the beginning of its own.
// history holds what that comparison needs, as hashes; 0 is not known.
//
// Left out of the hashes: the system prompt, which an app may change inside a
// chat, the reasoning, which most apps do not send back, and white space, which
// they trim or lose when they parse a JSON answer.
type history struct {
	request int64 // everything sent
	chain   int64 // everything sent and the answer: the beginning of the next call
	tail    int64 // the last message and the answer, when no other chat has the same
	system  int64
	before  int64 // chain of the call before this one: the history up to its last answer
	// beforeAt is how many messages that is.
	beforeAt int

	// points are the ends of every message group, oldest first. They are not
	// stored: a call read from the database has only before and request.
	points []point
	// partial: the provider keeps the history, the call sent only what is new.
	partial bool
	// added are the messages and the answer of a call that names the answer before
	// it. Not stored either. See linker.goOn.
	added []group
}

// point is a place in the messages of a call where an earlier one may have ended.
type point struct {
	hash   int64 // of everything up to here
	tail   int64 // of the last two groups, 0 when they are too common
	at     int   // messages up to here
	answer bool  // the group is the model's
}

// group is what counts as one message: APIs differ in how they cut an answer
// into messages and whether tool results come in one.
type group struct {
	hash   int64
	size   int
	callID bool // has the id of a tool call, which no other chat has
	at     int
	answer bool
}

// commonText is the length under which a message and its answer may well be in
// two chats: "hi" and "Hello! How can I help you?".
const commonText = 200

func hashOf(prev int64, texts ...string) int64 {
	h := sha256.New()
	var n [8]byte
	binary.LittleEndian.PutUint64(n[:], uint64(prev))
	h.Write(n[:])
	for _, t := range texts {
		binary.LittleEndian.PutUint64(n[:], uint64(len(t)))
		h.Write(n[:])
		h.Write([]byte(t))
	}
	return max(int64(binary.LittleEndian.Uint64(h.Sum(nil))>>1), 1)
}

func withoutSpace(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
}

func groupsOf(msgs []Message) []group {
	var out []group
	var text strings.Builder
	var rest []string
	callID := false
	flush := func(role string, at int) {
		if text.Len() == 0 && len(rest) == 0 {
			return
		}
		g := group{at: at, answer: role == "assistant", size: text.Len(), callID: callID}
		for _, r := range rest {
			g.size += len(r)
		}
		g.hash = hashOf(0, append([]string{role, text.String()}, rest...)...)
		out = append(out, g)
		text.Reset()
		rest, callID = nil, false
	}
	open := 0 // messages up to the end of an answer not flushed yet
	for i, m := range msgs {
		if m.Role == "system" {
			continue
		}
		if m.Role != "assistant" && open > 0 {
			flush("assistant", open)
			open = 0
		}
		for _, p := range m.Parts {
			switch p.Type {
			case PartReasoning:
			case PartText:
				text.WriteString(withoutSpace(p.Content))
			case PartToolCall:
				args := ""
				if o, empty := p.Arguments.(object); p.Arguments != nil && (!empty || len(o) > 0) {
					args = withoutSpace(jsonText(p.Arguments))
				}
				rest = append(rest, p.Type+"\x00"+p.ID+"\x00"+p.Name+"\x00"+args)
				callID = callID || len(p.ID) >= 8
			case PartToolResponse:
				res, ok := p.Response.(string)
				if !ok {
					res = jsonText(p.Response)
				}
				if m.Role != "assistant" { // else a tool the provider ran inside the answer
					flush(m.Role, i+1)
				}
				rest = append(rest, p.Type+"\x00"+p.ID+"\x00"+withoutSpace(res))
				callID = callID || len(p.ID) >= 8
				if m.Role != "assistant" {
					flush("tool", i+1)
				}
			default:
				p.Truncated = false
				rest = append(rest, jsonText(p))
			}
		}
		if m.Role == "assistant" {
			open = i + 1
		} else {
			flush(m.Role, i+1)
		}
	}
	flush("assistant", open)
	return out
}

// tailHash names a message with its answer, 0 when another chat may have both.
func tailHash(message, answer group) int64 {
	if !answer.callID && !message.callID && message.size+answer.size < commonText {
		return 0
	}
	return hashOf(message.hash, "answer", string(binary.LittleEndian.AppendUint64(nil, uint64(answer.hash))))
}

// responseHash stands for the history when a call names the answer before it
// instead of sending the history.
func responseHash(id string) int64 {
	if id == "" {
		return 0
	}
	return hashOf(0, "response", id)
}

// readHistory computes the hashes of a call. The messages must be whole, so it
// goes before Detail.bound.
func (c *Call) readHistory() {
	h := &c.history
	*h = history{partial: c.serverHistory}
	msgs := c.Detail.Messages
	if n := leadingSystem(msgs); n > 0 {
		h.system = hashOf(0, jsonText(msgs[:n]))
	}
	groups := groupsOf(msgs)
	if previous := c.previousResponse(); previous != "" {
		h.partial, h.before = true, responseHash(previous)
		if len(groups) > 0 {
			h.request = h.before
			for _, g := range groups {
				h.request = next(h.request, g)
			}
		}
		if answer := answerOf(c.Detail.Output); answer != nil {
			h.added = append(groups, *answer)
		}
		return
	}
	if h.partial || len(groups) == 0 {
		return
	}
	for i, g := range groups {
		h.request = next(h.request, g)
		p := point{hash: h.request, at: g.at, answer: g.answer}
		if g.answer {
			h.before, h.beforeAt = p.hash, p.at
			if i > 0 {
				p.tail = tailHash(groups[i-1], g)
			}
		}
		h.points = append(h.points, p)
	}
	h.answered(c.Detail.Output)
	if answer := answerOf(c.Detail.Output); answer != nil {
		h.tail = tailHash(groups[len(groups)-1], *answer)
	}
}

// answered adds the answer to the hash of what was sent.
func (h *history) answered(output []Message) {
	h.chain = 0
	if answer := answerOf(output); answer != nil && h.request != 0 && !h.partial {
		h.chain = next(h.request, *answer)
	}
}

func next(prev int64, g group) int64 {
	return hashOf(prev, string(binary.LittleEndian.AppendUint64(nil, uint64(g.hash))))
}

// answerOf is the answer a chat goes on with: the first when several were asked
// for.
func answerOf(output []Message) *group {
	if len(output) == 0 {
		return nil
	}
	if g := groupsOf([]Message{{Role: "assistant", Parts: output[0].Parts}}); len(g) > 0 {
		return &g[0]
	}
	return nil
}

// previousResponse is the answer this call names as the one before it (OpenAI
// Responses, threads of Anthropic).
func (c *Call) previousResponse() string {
	return first(str(c.Detail.Params["previous_response_id"]), str(c.Detail.Params["previous_message_id"]))
}

func leadingSystem(msgs []Message) int {
	n := 0
	for n < len(msgs) && msgs[n].Role == "system" {
		n++
	}
	return n
}
