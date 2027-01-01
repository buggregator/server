package mqtt

import (
	"encoding/base64"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/buggregator/server/v2/internal/mqttwire"
)

const maxStart = 500 // characters

var word = regexp.MustCompile(`^\pL[\pL\pN_-]{0,31}$`)

// describe says what a content is and how it begins. body is what is kept of
// size bytes.
func describe(body []byte, size int64) (kind, start string) {
	if size == 0 {
		return "empty", ""
	}
	whole := size == int64(len(body))
	text, ok := asText(body, whole)
	if !ok {
		return "bytes", ""
	}
	start = strings.Clone(firstRunes(text, maxStart)) // not all of the content with it
	trimmed := strings.TrimSpace(text)
	switch {
	case trimmed == "":
		return "text", start
	case strings.ContainsRune(`{["`, rune(trimmed[0])) && (!whole || json.Valid(body)):
		return "json", start
	case len(trimmed) <= 64 && strings.ContainsRune("0123456789+-.", rune(trimmed[0])):
		if _, err := strconv.ParseFloat(trimmed, 64); err == nil && !strings.ContainsAny(trimmed, "xXpP_iI") {
			return "number", start
		}
	case word.MatchString(trimmed):
		return "word", start
	}
	return "text", start
}

// asText returns body as a text, if it is one. Of a cut one the last character
// may be cut too.
func asText(body []byte, whole bool) (string, bool) {
	if !whole {
		for i := 1; i < utf8.UTFMax && i <= len(body); i++ {
			if b := body[len(body)-i]; utf8.RuneStart(b) {
				if !utf8.FullRune(body[len(body)-i:]) {
					body = body[:len(body)-i]
				}
				break
			}
		}
	}
	if !utf8.Valid(body) {
		return "", false
	}
	for _, b := range body {
		if b < ' ' && b != '\n' && b != '\r' && b != '\t' && b != 0x1b {
			return "", false
		}
	}
	return string(body), true
}

func firstRunes(s string, n int) string {
	for i := range s {
		if n--; n < 0 {
			return s[:i]
		}
	}
	return s
}

// propNames are the properties of 5.0 as the API names them.
var propNames = map[mqttwire.PropID]string{
	mqttwire.PayloadFormat: "payload_format", mqttwire.MessageExpiry: "expiry_s", mqttwire.ContentType: "content_type",
	mqttwire.ResponseTopic: "response_topic", mqttwire.CorrelationData: "correlation", mqttwire.SessionExpiry: "session_expiry_s",
	mqttwire.AssignedClientID: "assigned_name", mqttwire.ServerKeepAlive: "server_keep_alive_s", mqttwire.AuthMethod: "auth_method",
	mqttwire.RequestProblemInfo: "request_problem_info", mqttwire.WillDelay: "will_delay_s", mqttwire.RequestResponseInfo: "request_response_info",
	mqttwire.ResponseInfo: "response_info", mqttwire.ServerReference: "server_reference", mqttwire.ReasonString: "reason",
	mqttwire.ReceiveMaximum: "receive_maximum", mqttwire.TopicAliasMaximum: "topic_alias_maximum", mqttwire.TopicAlias: "topic_alias",
	mqttwire.MaximumQoS: "maximum_qos", mqttwire.RetainAvailable: "retain_available", mqttwire.MaximumPacketSize: "maximum_packet_size",
	mqttwire.WildcardAvailable: "wildcard_available", mqttwire.SubscriptionIDsAllowed: "subscription_ids_available", mqttwire.SharedAvailable: "shared_available",
}

const maxProp = 4000 // bytes of a text

// props are the properties for JSON, nil without any.
func props(list mqttwire.Props) map[string]any {
	if len(list) == 0 {
		return nil
	}
	out := map[string]any{}
	short := func(s string) string { return strings.ToValidUTF8(s[:min(len(s), maxProp)], "\uFFFD") }
	var user [][2]string
	var ids []uint32
	for _, p := range list {
		name := propNames[p.ID]
		switch p.ID {
		case mqttwire.UserProperty:
			if len(user) < 100 {
				user = append(user, [2]string{short(p.Name), short(p.Text)})
			}
		case mqttwire.SubscriptionID:
			ids = append(ids, p.Num)
		case mqttwire.AuthData: // hidden
		case mqttwire.CorrelationData:
			if utf8.ValidString(p.Text) {
				out[name] = short(p.Text)
			} else {
				out[name] = "base64:" + base64.StdEncoding.EncodeToString([]byte(p.Text[:min(len(p.Text), maxProp)]))
			}
		case mqttwire.ContentType, mqttwire.ResponseTopic, mqttwire.AssignedClientID, mqttwire.AuthMethod, mqttwire.ResponseInfo,
			mqttwire.ServerReference, mqttwire.ReasonString:
			out[name] = short(p.Text)
		default:
			out[name] = p.Num
		}
	}
	if user != nil {
		out["user"] = user
	}
	if ids != nil {
		out["subscription_ids"] = ids
	}
	return out
}

func connectNote(c *mqttwire.ConnectInfo) map[string]any {
	if c == nil {
		return nil
	}
	note := map[string]any{"version": versions[c.Version], "keep_alive_s": c.KeepAlive, "clean": c.Clean, "login": nil, "password": c.HasPassword}
	if c.HasUsername {
		note["login"] = clean(c.Username)
	}
	if w := c.Will; w != nil {
		_, start := describe(w.Content, int64(len(w.Content)))
		note["will"] = map[string]any{"topic": clean(w.Topic), "text": start, "qos": w.QoS, "retain": w.Retain}
	}
	return note
}

var versions = map[uint8]string{3: "3.1", 4: "3.1.1", 5: "5.0"}

func filtersNote(p *mqttwire.Packet) []map[string]any {
	list := []map[string]any{}
	for _, f := range p.Filters[:min(len(p.Filters), 100)] {
		item := map[string]any{"filter": clean(f.Name)}
		if p.Type == mqttwire.Subscribe {
			item["qos"] = f.QoS
		}
		list = append(list, item)
	}
	return list
}

// toInts keeps codes from becoming base64 in JSON.
func toInts(codes []byte) []int {
	out := make([]int, min(len(codes), 100))
	for i := range out {
		out[i] = int(codes[i])
	}
	return out
}
