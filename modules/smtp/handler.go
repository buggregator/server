package smtp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"strings"
	"time"

	"database/sql"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/emersion/go-sasl"
	gosmtp "github.com/emersion/go-smtp"
	"golang.org/x/text/encoding/ianaindex"
)

// smtpServer wraps go-smtp and implements tcp.Starter.
type smtpServer struct {
	server       *gosmtp.Server
	eventService EventStorer
	attachments  *storage.AttachmentStore
	db           *sql.DB
}

func newSMTPServer(addr string, es EventStorer, att *storage.AttachmentStore, db *sql.DB, rules *ruleStore) *smtpServer {
	be := &backend{eventService: es, attachments: att, db: db, rules: rules}
	s := gosmtp.NewServer(be)
	s.Addr = addr
	s.Domain = "localhost"
	s.ReadTimeout = 60 * time.Second
	s.WriteTimeout = 10 * time.Second
	s.MaxMessageBytes = 10 * 1024 * 1024
	s.AllowInsecureAuth = true

	return &smtpServer{server: s, eventService: es, attachments: att, db: db}
}

// Start binds the port before it returns, so a busy or bad address fails
// startup like the other TCP servers; serving runs in the background.
func (s *smtpServer) Start(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.server.Addr)
	if err != nil {
		return fmt.Errorf("smtp: listen on %s: %w", s.server.Addr, err)
	}
	go func() {
		if err := s.server.Serve(ln); err != nil && err != gosmtp.ErrServerClosed {
			slog.Error("SMTP server error", "err", err)
		}
	}()
	go func() {
		<-ctx.Done()
		s.server.Close()
	}()
	return nil
}

func (s *smtpServer) Stop() error {
	return s.server.Close()
}

// backend implements gosmtp.Backend.
type backend struct {
	eventService EventStorer
	attachments  *storage.AttachmentStore
	db           *sql.DB
	rules        *ruleStore // nil: no SMTP mock rules
}

func (b *backend) NewSession(c *gosmtp.Conn) (gosmtp.Session, error) {
	return &session{backend: b, conn: c}, nil
}

// session implements gosmtp.Session.
type session struct {
	backend *backend
	conn    *gosmtp.Conn // nil in tests that drive a session directly
	from    string
	to      []string
	project string // extracted from SMTP AUTH username

	// What SMTP mock rules did to the current message before DATA:
	// recipients a rule refused, and the rule that stopped the transaction
	// (AUTH, MAIL, a dropped connection). Without DATA they are stored as
	// an attempt when the transaction ends.
	rejectedTo []RejectedRecipient
	stopped    *Rejection
}

// AuthMechanisms implements gosmtp.AuthSession. go-smtp v0.24 only offers
// AUTH through this interface; the username selects the project (#343).
func (s *session) AuthMechanisms() []string {
	return []string{sasl.Plain, sasl.Login}
}

// Auth implements gosmtp.AuthSession. Any credentials are accepted.
func (s *session) Auth(mech string) (sasl.Server, error) {
	switch mech {
	case sasl.Plain:
		return sasl.NewPlainServer(func(identity, username, password string) error {
			return s.authenticated(username)
		}), nil
	case sasl.Login:
		return &loginServer{auth: func(username, password string) error {
			return s.authenticated(username)
		}}, nil
	}
	return nil, gosmtp.ErrAuthUnknownMechanism
}

// authenticated sets the project from the username, then lets the auth
// rules answer.
func (s *session) authenticated(username string) error {
	s.setProject(username)
	rej, err := s.applyRule(&sessionView{Stage: StageAuth, Project: s.project})
	if rej != nil {
		s.stopped = rej
	}
	return err
}

// setProject takes the project key from an AUTH username:
// "project@host" or plain "project".
func (s *session) setProject(username string) {
	if idx := strings.Index(username, "@"); idx > 0 {
		username = username[:idx]
	}
	s.project = username
}

// loginServer is a server side of the LOGIN mechanism, which go-sasl only
// implements for clients.
type loginServer struct {
	auth     func(username, password string) error
	username string
	step     int
}

func (l *loginServer) Next(response []byte) (challenge []byte, done bool, err error) {
	switch l.step {
	case 0:
		l.step++
		if len(response) == 0 { // no initial response
			return []byte("Username:"), false, nil
		}
		l.username = string(response)
		l.step++
		return []byte("Password:"), false, nil
	case 1:
		l.username = string(response)
		l.step++
		return []byte("Password:"), false, nil
	case 2:
		l.step++
		return nil, true, l.auth(l.username, string(response))
	}
	return nil, true, sasl.ErrUnexpectedClientResponse
}

func (s *session) Mail(from string, opts *gosmtp.MailOptions) error {
	s.flushAttempt()
	s.from = from
	rej, err := s.applyRule(&sessionView{Stage: StageMail, Project: s.project, From: from})
	if rej != nil {
		s.stopped = rej
	}
	return err
}

func (s *session) Rcpt(to string, opts *gosmtp.RcptOptions) error {
	rej, err := s.applyRule(&sessionView{Stage: StageRcpt, Project: s.project, From: s.from, To: []string{to}})
	switch {
	case rej == nil:
		s.to = append(s.to, to)
	case rej.Action == ActionDisconnect:
		s.stopped = rej
		s.rejectedTo = append(s.rejectedTo, RejectedRecipient{Email: to, Rejection: *rej})
	default:
		s.rejectedTo = append(s.rejectedTo, RejectedRecipient{Email: to, Rejection: *rej})
	}
	return err
}

func (s *session) Data(r io.Reader) error {
	// The recipients refused before DATA belong to this message, even when
	// it is too big or does not parse: never store them as an attempt too.
	rejectedTo := s.rejectedTo
	s.rejectedTo, s.stopped = nil, nil

	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}

	parsed, attachments, err := parseEmail(raw, s.to)
	if err != nil {
		slog.Error("smtp: failed to parse email", "err", err)
		return nil
	}

	// DATA rules see the whole message. A refused or dropped message is
	// still stored, marked with what the rule did.
	view := &sessionView{Stage: StageData, Project: s.project, From: s.from, To: s.to, Subject: &parsed.Subject}
	if msg, err := mail.ReadMessage(bytes.NewReader(raw)); err == nil {
		view.Header = msg.Header
	}
	rej, ruleErr := s.applyRule(view)
	parsed.Rejected = rej
	parsed.RejectedRecipients = rejectedTo

	// Generate event UUID for attachment storage. A message with a replace
	// key that matches a stored one reuses its uuid: the event is updated
	// in place and the old attachments go.
	replaceKey := event.NormalizeReplaceKey(mailHeader(raw, "X-Buggregator-Replace-Key"))
	eventUUID := storage.ReuseReplacedEvent(context.Background(), s.backend.db, s.backend.attachments,
		"smtp_attachments", s.project, "smtp", replaceKey)
	if eventUUID == "" {
		eventUUID = event.GenerateUUID()
	}

	// Store attachments and collect CID→URL mappings for inline images.
	cidMap := make(map[string]string) // cid -> preview URL
	if s.backend.attachments != nil && len(attachments) > 0 {
		for _, att := range attachments {
			// The file is kept under the attachment's own uuid; the
			// sender's name is only metadata.
			attUUID := event.GenerateUUID()
			path := eventUUID + "/" + attUUID
			if err := s.backend.attachments.Store(path, att.content); err != nil {
				slog.Error("smtp: failed to store attachment", "err", err)
				continue
			}
			if s.backend.db != nil {
				if _, err := s.backend.db.Exec(
					`INSERT INTO smtp_attachments (uuid, event_uuid, name, path, size, mime, content_id) VALUES (?, ?, ?, ?, ?, ?, ?)`,
					attUUID, eventUUID, att.Filename, path, len(att.content), att.Type, att.ContentID,
				); err != nil {
					slog.Error("smtp: failed to store attachment row", "err", err)
				}
			}
			if att.ContentID != "" {
				cid := strings.Trim(att.ContentID, "<>")
				cidMap[cid] = "/api/smtp/attachments/" + eventUUID + "/preview/" + attUUID
			}
		}
	}

	// Replace cid: references in HTML with attachment preview URLs.
	if parsed.HTML != "" && len(cidMap) > 0 {
		for cid, url := range cidMap {
			parsed.HTML = strings.ReplaceAll(parsed.HTML, "cid:"+cid, url)
		}
	}

	payload, _ := json.Marshal(parsed)

	inc := &event.Incoming{
		UUID:       eventUUID,
		Type:       "smtp",
		Payload:    json.RawMessage(payload),
		Project:    s.project,
		ReplaceKey: replaceKey,
	}

	if err := s.backend.eventService.HandleIncoming(context.Background(), inc); err != nil {
		slog.Error("smtp: failed to store event", "err", err)
	}
	return ruleErr
}

// Reset runs after every message; AUTH is per connection, so the project stays.
func (s *session) Reset() {
	s.flushAttempt()
	s.from = ""
	s.to = nil
}

func (s *session) Logout() error {
	s.flushAttempt()
	return nil
}

// defaultRuleProject is the project of a session without AUTH, as the event
// service stores its mail.
const defaultRuleProject = "default"

// errDisconnected is returned by a step whose rule dropped the connection;
// the client never reads it.
var errDisconnected = errors.New("connection dropped by an SMTP rule")

// applyRule runs the first rule matching v: it pauses, then refuses the
// step, drops the connection or (accept) lets it go on. It returns what the
// rule did to the message (nil: nothing) and the step's error.
func (s *session) applyRule(v *sessionView) (*Rejection, error) {
	// Mail without AUTH is stored under the default project, so a rule for
	// "default" must answer it too (#9101).
	if v.Project == "" {
		v.Project = defaultRuleProject
	}
	r := s.backend.rules.match(v)
	if r == nil {
		return nil, nil
	}
	if r.DelayMs > 0 {
		time.Sleep(time.Duration(r.DelayMs) * time.Millisecond)
	}
	rej := &Rejection{Stage: v.Stage, Action: r.Action, RuleID: r.ID, RuleName: r.Name}
	switch r.Action {
	case ActionAccept:
		return nil, nil
	case ActionDisconnect:
		if s.conn != nil {
			s.conn.Conn().Close()
		}
		return rej, errDisconnected
	}
	rej.Code, rej.Enhanced, rej.Message = r.Reply.Code, r.Reply.Enhanced, r.Reply.Message
	return rej, &gosmtp.SMTPError{Code: r.Reply.Code, EnhancedCode: enhancedCode(r.Reply.Enhanced), Message: r.Reply.Message}
}

func enhancedCode(s string) gosmtp.EnhancedCode {
	var c gosmtp.EnhancedCode
	if _, err := fmt.Sscanf(s, "%d.%d.%d", &c[0], &c[1], &c[2]); err != nil {
		return gosmtp.EnhancedCodeNotSet
	}
	return c
}

// flushAttempt stores a message that rules stopped before DATA (AUTH or
// MAIL refused, every recipient refused, a dropped connection) as an
// attempt: the envelope and what the rules answered, no body.
func (s *session) flushAttempt() {
	if s.stopped == nil && len(s.rejectedTo) == 0 {
		return
	}
	attempt := &ParsedEmail{
		From: []EmailAddress{}, To: []EmailAddress{}, Cc: []EmailAddress{}, Bcc: []string{}, ReplyTo: []EmailAddress{},
		Attempt: true, Rejected: s.stopped, RejectedRecipients: s.rejectedTo,
	}
	if s.from != "" {
		attempt.From = []EmailAddress{{Email: s.from}}
	}
	for _, to := range s.to {
		attempt.To = append(attempt.To, EmailAddress{Email: to})
	}
	for _, r := range s.rejectedTo {
		attempt.To = append(attempt.To, EmailAddress{Email: r.Email})
	}
	if attempt.Rejected == nil {
		attempt.Rejected = &s.rejectedTo[0].Rejection
	}
	s.stopped, s.rejectedTo = nil, nil

	if s.backend.eventService == nil {
		return
	}
	payload, _ := json.Marshal(attempt)
	inc := &event.Incoming{UUID: event.GenerateUUID(), Type: "smtp", Payload: payload, Project: s.project}
	if err := s.backend.eventService.HandleIncoming(context.Background(), inc); err != nil {
		slog.Error("smtp: failed to store a refused attempt", "err", err)
	}
}

// Rejection is what an SMTP mock rule did to a message: refused a step
// with a code, or dropped the connection.
type Rejection struct {
	Stage    string `json:"stage"`
	Action   string `json:"action"` // reply or disconnect
	Code     int    `json:"code,omitempty"`
	Enhanced string `json:"enhanced,omitempty"`
	Message  string `json:"message,omitempty"`
	RuleID   string `json:"rule_id"`
	RuleName string `json:"rule_name"`
}

// RejectedRecipient is a recipient a rule refused at RCPT TO.
type RejectedRecipient struct {
	Email string `json:"email"`
	Rejection
}

// EmailAddress represents an email address.
type EmailAddress struct {
	Email string `json:"email"`
	Name  string `json:"name"`
}

// parsedAttachment holds raw attachment data during parsing.
type parsedAttachment struct {
	Filename  string
	Type      string
	ContentID string
	content   []byte // raw binary content
}

// ParsedEmail is the structure stored as event payload.
// Field names match the original PHP Buggregator Message::jsonSerialize().
type ParsedEmail struct {
	ID      *string        `json:"id"`
	Subject string         `json:"subject"`
	From    []EmailAddress `json:"from"`
	To      []EmailAddress `json:"to"`
	Cc      []EmailAddress `json:"cc"`
	Bcc     []string       `json:"bcc"`
	ReplyTo []EmailAddress `json:"reply_to"`
	Text    string         `json:"text"`
	HTML    string         `json:"html"`
	Raw     string         `json:"raw"`
	// Parts are the other body parts (Apple Watch, AMP, calendar, delivery
	// reports…), in message order; omitted when there are none.
	Parts []EmailPart `json:"parts,omitempty"`
	// Calendar is the invite from a text/calendar part or an .ics
	// attachment; omitted when there is none.
	Calendar *CalendarInvite `json:"calendar,omitempty"`
	// SMTP mock rules (#531). Rejected: what a rule answered at DATA (the
	// message was received and is shown), or, for an attempt, the step that
	// stopped it. Attempt: a rule stopped the message before DATA, so there
	// is no body. RejectedRecipients: recipients refused at RCPT TO.
	Rejected           *Rejection          `json:"rejected,omitempty"`
	Attempt            bool                `json:"attempt,omitempty"`
	RejectedRecipients []RejectedRecipient `json:"rejected_recipients,omitempty"`
}

func parseEmail(raw []byte, recipients []string) (*ParsedEmail, []parsedAttachment, error) {
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return nil, nil, err
	}

	// Parse Message-ID.
	var msgID *string
	if id := msg.Header.Get("Message-ID"); id != "" {
		msgID = &id
	}

	to := parseAddresses(msg.Header, "To")
	cc := parseAddresses(msg.Header, "Cc")

	// Calculate BCC: recipients not in To or CC.
	visibleEmails := make(map[string]bool)
	for _, addr := range to {
		visibleEmails[addr.Email] = true
	}
	for _, addr := range cc {
		visibleEmails[addr.Email] = true
	}
	var bcc []string
	for _, r := range recipients {
		if !visibleEmails[r] {
			bcc = append(bcc, r)
		}
	}
	if bcc == nil {
		bcc = []string{}
	}

	// Decode RFC 2047 encoded-word in Subject header (e.g. =?utf-8?Q?...?=).
	subject := msg.Header.Get("Subject")
	dec := new(mime.WordDecoder)
	if decoded, err := dec.DecodeHeader(subject); err == nil {
		subject = decoded
	}

	parsed := &ParsedEmail{
		ID:      msgID,
		Subject: subject,
		Raw:     string(raw),
		From:    parseAddresses(msg.Header, "From"),
		To:      to,
		Cc:      cc,
		Bcc:     bcc,
		ReplyTo: parseAddresses(msg.Header, "Reply-To"),
	}

	contentType := msg.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "text/plain"
	}

	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || !strings.HasPrefix(mediaType, "multipart/") {
		body, _ := io.ReadAll(msg.Body)
		decoded := decodeContent(body, msg.Header.Get("Content-Transfer-Encoding"))
		decoded = convertToUTF8(decoded, params["charset"])
		if strings.HasPrefix(mediaType, "text/html") {
			parsed.HTML = string(decoded)
		} else {
			// The body stays in text as before (codes, links, the older UI
			// read it); another type is also a part.
			parsed.Text = string(decoded)
			if mediaType != "text/plain" && keepAsPart(mediaType) {
				addPart(parsed, mediaType, "", decoded)
			}
		}
		return parsed, nil, nil
	}

	var atts []parsedAttachment
	mr := multipart.NewReader(msg.Body, params["boundary"])
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			break
		}
		processPart(part, parsed, &atts)
	}

	// No calendar part: an .ics attachment is the invite.
	for _, a := range atts {
		if parsed.Calendar != nil {
			break
		}
		if isCalendar(a.Type, a.Filename) {
			parsed.Calendar = parseCalendar(string(a.content))
		}
	}

	return parsed, atts, nil
}

// addPart keeps an alternative body part and reads its invite.
func addPart(parsed *ParsedEmail, mediaType, filename string, content []byte) {
	parsed.Parts = append(parsed.Parts, newPart(mediaType, content))
	if parsed.Calendar == nil && isCalendar(mediaType, filename) {
		parsed.Calendar = parseCalendar(string(content))
	}
}

func processPart(part *multipart.Part, parsed *ParsedEmail, atts *[]parsedAttachment) {
	ct := part.Header.Get("Content-Type")
	disposition := part.Header.Get("Content-Disposition")

	mediaType, params, _ := mime.ParseMediaType(ct)

	// Recurse into nested multipart.
	if strings.HasPrefix(mediaType, "multipart/") {
		if boundary := params["boundary"]; boundary != "" {
			mr := multipart.NewReader(part, boundary)
			for {
				subpart, err := mr.NextPart()
				if err != nil {
					break
				}
				processPart(subpart, parsed, atts)
			}
		}
		return
	}

	// Attachment.
	if strings.HasPrefix(disposition, "attachment") || strings.HasPrefix(disposition, "inline") {
		content, _ := io.ReadAll(part)
		encoding := part.Header.Get("Content-Transfer-Encoding")
		if strings.EqualFold(encoding, "base64") {
			if decoded, err := base64.StdEncoding.DecodeString(string(content)); err == nil {
				content = decoded
			}
		}

		filename := part.FileName()
		if filename == "" {
			filename = "unnamed"
		}
		mimeType := ct
		if idx := strings.Index(mimeType, ";"); idx > 0 {
			mimeType = strings.TrimSpace(mimeType[:idx])
		}
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}

		contentID := strings.Trim(part.Header.Get("Content-ID"), "<>")

		*atts = append(*atts, parsedAttachment{
			Filename:  filename,
			Type:      mimeType,
			ContentID: contentID,
			content:   content,
		})
		return
	}

	// Body content.
	body, _ := io.ReadAll(part)
	decoded := decodeContent(body, part.Header.Get("Content-Transfer-Encoding"))
	decoded = convertToUTF8(decoded, params["charset"])

	switch {
	case strings.HasPrefix(mediaType, "text/html"):
		parsed.HTML += string(decoded)
	case strings.HasPrefix(mediaType, "text/plain") || ct == "":
		parsed.Text += string(decoded)
	case keepAsPart(mediaType):
		addPart(parsed, mediaType, part.FileName(), decoded)
	}
}

func parseAddresses(header mail.Header, key string) []EmailAddress {
	addrs, err := header.AddressList(key)
	if err != nil {
		return []EmailAddress{}
	}
	result := make([]EmailAddress, len(addrs))
	for i, a := range addrs {
		result[i] = EmailAddress{Email: a.Address, Name: a.Name}
	}
	return result
}

func decodeContent(data []byte, encoding string) []byte {
	switch strings.ToLower(encoding) {
	case "base64":
		decoded, err := base64.StdEncoding.DecodeString(string(data))
		if err != nil {
			return data
		}
		return decoded
	case "quoted-printable":
		decoded, err := io.ReadAll(quotedprintable.NewReader(bytes.NewReader(data)))
		if err != nil {
			return data
		}
		return decoded
	default:
		return data
	}
}

// convertToUTF8 converts data from the given charset to UTF-8.
// If charset is empty, "utf-8", or "us-ascii", the data is returned as-is.
func convertToUTF8(data []byte, charset string) []byte {
	charset = strings.ToLower(strings.TrimSpace(charset))
	if charset == "" || charset == "utf-8" || charset == "us-ascii" {
		return data
	}
	enc, err := ianaindex.MIME.Encoding(charset)
	if err != nil || enc == nil {
		return data
	}
	decoded, err := enc.NewDecoder().Bytes(data)
	if err != nil {
		return data
	}
	return decoded
}

// mailHeader reads one header of a raw message; "" when it has none or the
// header block does not parse.
func mailHeader(raw []byte, name string) string {
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return ""
	}
	return msg.Header.Get(name)
}
