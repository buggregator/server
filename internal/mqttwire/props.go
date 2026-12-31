package mqttwire

// PropID is a property of 5.0, with the number of the protocol.
type PropID uint8

const (
	PayloadFormat          PropID = 0x01
	MessageExpiry          PropID = 0x02
	ContentType            PropID = 0x03
	ResponseTopic          PropID = 0x08
	CorrelationData        PropID = 0x09
	SubscriptionID         PropID = 0x0b
	SessionExpiry          PropID = 0x11
	AssignedClientID       PropID = 0x12
	ServerKeepAlive        PropID = 0x13
	AuthMethod             PropID = 0x15
	AuthData               PropID = 0x16
	RequestProblemInfo     PropID = 0x17
	WillDelay              PropID = 0x18
	RequestResponseInfo    PropID = 0x19
	ResponseInfo           PropID = 0x1a
	ServerReference        PropID = 0x1c
	ReasonString           PropID = 0x1f
	ReceiveMaximum         PropID = 0x21
	TopicAliasMaximum      PropID = 0x22
	TopicAlias             PropID = 0x23
	MaximumQoS             PropID = 0x24
	RetainAvailable        PropID = 0x25
	UserProperty           PropID = 0x26
	MaximumPacketSize      PropID = 0x27
	WildcardAvailable      PropID = 0x28
	SubscriptionIDsAllowed PropID = 0x29
	SharedAvailable        PropID = 0x2a
)

type propKind uint8

const (
	_ propKind = iota
	inByte
	inTwo
	inFour
	inVar
	inText
	inPair
	inSecret
)

var propKinds = [256]propKind{
	PayloadFormat: inByte, MessageExpiry: inFour, ContentType: inText, ResponseTopic: inText, CorrelationData: inText,
	SubscriptionID: inVar, SessionExpiry: inFour, AssignedClientID: inText, ServerKeepAlive: inTwo, AuthMethod: inText,
	AuthData: inSecret, RequestProblemInfo: inByte, WillDelay: inFour, RequestResponseInfo: inByte, ResponseInfo: inText,
	ServerReference: inText, ReasonString: inText, ReceiveMaximum: inTwo, TopicAliasMaximum: inTwo, TopicAlias: inTwo,
	MaximumQoS: inByte, RetainAvailable: inByte, UserProperty: inPair, MaximumPacketSize: inFour, WildcardAvailable: inByte,
	SubscriptionIDsAllowed: inByte, SharedAvailable: inByte,
}

// Prop is one property: a number, a text (or bytes), or a pair of texts.
// Authentication data is there without its text, a user property with the name
// of a secret with secrets.Mark.
type Prop struct {
	ID   PropID
	Num  uint32
	Name string // of a user property
	Text string
}

// Props are the properties of a packet in their order. User properties and
// subscription ids may repeat.
type Props []Prop

// Num returns the first number under id.
func (ps Props) Num(id PropID) (uint32, bool) {
	for _, p := range ps {
		if p.ID == id {
			return p.Num, true
		}
	}
	return 0, false
}

// Text returns the first text under id, "" without one.
func (ps Props) Text(id PropID) string {
	for _, p := range ps {
		if p.ID == id {
			return p.Text
		}
	}
	return ""
}
