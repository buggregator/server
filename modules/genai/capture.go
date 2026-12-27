package genai

import (
	"bytes"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/modules/proxy"
	"github.com/buggregator/server/v2/modules/sentry"
)

// maxCapture bounds the copy of a request and of an answer. A chat with
// images is large; one over the limit is recorded without its conversation.
const maxCapture = 16 << 20

// maxDecoded bounds an answer once decompressed.
const maxDecoded = 64 << 20

// api is a provider's wire format: it fills a call from the request and the
// answer, whole or as stream events.
type api interface {
	request(c *Call, body object)
	response(c *Call, body object)
	// event adds one stream event and reports whether it carried output.
	event(c *Call, name string, data object) (output bool)
	// end finishes a streamed answer; complete is false when the stream
	// stopped before the model did.
	end(c *Call) (complete bool)
}

var (
	geminiPath      = regexp.MustCompile(`/([^/:]+):(generateContent|streamGenerateContent)$`)
	azureDeployment = regexp.MustCompile(`/deployments/([^/]+)/`)
)

// detect tells which API a request is for, by its path; nil for any other. The
// body has the last word (see looksLikeCall): an app may have a /v1/messages
// of its own.
func detect(r *http.Request) (string, api) {
	if r.Method != http.MethodPost {
		return "", nil
	}
	path := strings.TrimRight(r.URL.Path, "/")
	host := r.URL.Hostname()
	switch {
	case strings.HasSuffix(path, "/chat/completions"):
		return "chat", &openAIChat{}
	case strings.HasSuffix(path, "/v1/responses"),
		strings.HasSuffix(path, "/responses") && (strings.Contains(path, "/openai/") || strings.HasSuffix(host, "openai.com")):
		return "responses", &openAIResponses{}
	case strings.HasSuffix(path, "/v1/messages"):
		return "messages", &anthropicMessages{}
	case geminiPath.MatchString(path):
		return "generate_content", &gemini{}
	case strings.HasSuffix(path, "/api/chat"), strings.HasSuffix(path, "/api/generate"):
		return "ollama", &ollama{}
	}
	return "", nil
}

// looksLikeCall checks that the request has what the API requires. Azure names
// the model in the path (deployment), not in the body.
func looksLikeCall(name string, body object, deployment bool) bool {
	hasModel := str(body["model"]) != ""
	switch name {
	case "chat":
		return (hasModel || deployment) && body["messages"] != nil
	case "responses":
		return hasModel && (body["input"] != nil || body["prompt"] != nil || body["previous_response_id"] != nil)
	case "messages":
		return hasModel && body["messages"] != nil && body["max_tokens"] != nil
	case "generate_content":
		return body["contents"] != nil
	case "ollama":
		return hasModel
	}
	return false
}

// providerHosts name the provider behind a host; suffixes match subdomains.
var providerHosts = []struct{ suffix, provider string }{
	{"openai.azure.com", "azure"},
	{"cognitiveservices.azure.com", "azure"},
	{"services.ai.azure.com", "azure"},
	{"openai.com", "openai"},
	{"anthropic.com", "anthropic"},
	{"generativelanguage.googleapis.com", "gemini"},
	{"aiplatform.googleapis.com", "vertex"},
	{"openrouter.ai", "openrouter"},
	{"groq.com", "groq"},
	{"mistral.ai", "mistral"},
	{"deepseek.com", "deepseek"},
	{"x.ai", "xai"},
	{"ollama.com", "ollama"},
}

// knownProvider is the provider whose own host u names, "" for any other host.
func knownProvider(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	for _, h := range providerHosts {
		if host == h.suffix || strings.HasSuffix(host, "."+h.suffix) {
			return h.provider
		}
	}
	return ""
}

func providerOf(apiName string, u *url.URL) string {
	if p := knownProvider(u); p != "" {
		return p
	}
	host := strings.ToLower(u.Hostname())
	if u.Port() == "11434" || strings.Contains(host, "ollama") {
		return "ollama"
	}
	// A server of the user's own that speaks a known API: its prices are
	// not the provider's.
	switch apiName {
	case "ollama":
		return "ollama-compatible"
	case "messages":
		return "anthropic-compatible"
	case "generate_content":
		return "gemini-compatible"
	}
	return "openai-compatible"
}

// Observe implements proxy.Observer: it watches the calls to model APIs.
func (m *Module) Observe(r *http.Request) proxy.Exchange {
	name, a := detect(r)
	if a == nil {
		return nil
	}
	ex := &exchange{m: m, name: name, api: a, start: time.Now(), atProvider: knownProvider(r.URL) != ""}
	host := r.URL.Host
	if h, port, err := net.SplitHostPort(host); err == nil && (port == "443" || port == "80") {
		host = h // CONNECT adds the default port
	}
	ex.call = Call{
		Source: SourceProxy, API: name, Host: host, Provider: providerOf(name, r.URL),
		TraceID: event.TraceIDFromHeaders(r.Header.Get), StartedAt: ex.start,
	}
	if g := geminiPath.FindStringSubmatch(r.URL.Path); g != nil {
		ex.call.RequestModel = g[1]
		ex.call.Stream = g[2] == "streamGenerateContent"
	}
	if d := azureDeployment.FindStringSubmatch(r.URL.Path); d != nil {
		ex.call.RequestModel = d[1]
	}
	ex.reqHeaders = http.Header{"Content-Encoding": r.Header.Values("Content-Encoding")}
	return ex
}

// exchange collects one proxied call. The request may still be written by the
// transport while the answer comes in, hence the locks in captured.
type exchange struct {
	m          *Module
	name       string
	api        api
	start      time.Time
	call       Call
	reqHeaders http.Header
	resHeaders http.Header
	req, res   captured
	hasAnswer  bool
	atProvider bool // sent to a provider's own host
}

var _ proxy.Exchange = (*exchange)(nil)

func (e *exchange) RequestBody() io.Writer { return &e.req }

func (e *exchange) ResponseBody(status int, h http.Header) io.Writer {
	e.hasAnswer = true
	e.call.StatusCode = status
	e.resHeaders = h.Clone()
	return &e.res
}

func (e *exchange) Done(eventUUID, proxyErr string) (maskKeys bool) {
	end := time.Now()
	reqBody, reqCut := e.req.close()
	c := &e.call
	c.EventUUID = eventUUID
	c.DurationMs = sentry.RoundMS(end.Sub(e.start))

	raw, _ := io.ReadAll(io.LimitReader(decoded(&chunkReader{chunks: reqBody}, e.reqHeaders), maxCapture+1))
	body := decodeObject(raw)
	switch {
	case body == nil:
		// Too large to read, or cut off: the server answered, or the client
		// left, before all of it was sent. The path matched: mask the key.
		if !reqCut && !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
			return true
		}
		c.Detail.Truncated = true
	case !e.atProvider && !looksLikeCall(e.name, body, c.RequestModel != ""):
		// At a provider's own host it is a call, if a wrong one: the provider
		// refuses it, and its key must not stay in the dump.
		return false
	default:
		c.RequestModel = first(str(body["model"]), c.RequestModel)
		stream := c.Stream
		e.api.request(c, body)
		c.Stream = c.Stream || stream
	}

	if e.hasAnswer {
		chunks, cut := e.res.close()
		c.Detail.Truncated = c.Detail.Truncated || cut
		if !e.readAnswer(chunks, cut) {
			return false
		}
	} else {
		c.Error = first(proxyErr, "no answer")
	}
	if err := e.m.record(c); err != nil {
		slog.Error("genai: failed to store a call", "err", err)
	}
	return true
}

// readAnswer reads the answer into the call. It is false when the answer shows
// that this was not a model call after all.
func (e *exchange) readAnswer(chunks []chunk, cut bool) bool {
	c := &e.call
	src := &chunkReader{chunks: chunks}
	body := &io.LimitedReader{R: decoded(src, e.resHeaders), N: maxDecoded}

	if c.StatusCode >= 400 {
		if e.name == "ollama" && c.Provider != "ollama" {
			return false
		}
		raw, _ := io.ReadAll(io.LimitReader(body, 1<<20))
		v, ok := decodeJSON(raw)
		c.Error = errorText(v)
		if !ok {
			c.Error = preview(string(raw))
		}
		if c.Error == "" {
			// 529 has no text in Go; an empty error would pass for success.
			c.Error = first(http.StatusText(c.StatusCode), "HTTP "+strconv.Itoa(c.StatusCode))
		}
		return true
	}

	var firstOutput time.Time
	events, output := 0, false
	complete := false
	single := readEvents(body, e.resHeaders.Get("Content-Type"), func(name string, data object, more bool) {
		events++
		if events == 1 && !more {
			e.api.response(c, data)
			complete = true
			return
		}
		if e.api.event(c, name, data) && !output {
			output, firstOutput = true, src.at
		}
	})
	if e.name == "ollama" && events > 0 && c.Model == "" && c.Error == "" {
		return false // some app's own /api/chat
	}
	c.Stream = !single // what came, whatever was asked: Ollama streams by default
	if !single {
		complete = e.api.end(c)
		if output {
			ms := sentry.RoundMS(firstOutput.Sub(e.start))
			c.TTFTMs = &ms
		}
	}
	if body.N <= 0 {
		cut, c.Detail.Truncated = true, true
	}
	c.partial = !complete || cut
	if !complete && !cut && c.Error == "" {
		if events == 0 {
			c.Error = "the answer could not be read"
		} else {
			c.Error = "the stream ended before the model finished"
		}
	}
	return true
}

// decoded undoes the body's Content-Encoding; an unknown one is read as it is.
func decoded(r io.Reader, h http.Header) io.Reader {
	d, err := proxy.NewDecoder(r, h)
	if err != nil {
		return bytes.NewReader(nil)
	}
	return d
}

// chunk is a piece of a body and when it passed.
type chunk struct {
	data []byte
	at   time.Time
}

// captured keeps the chunks written to it, up to maxCapture bytes.
type captured struct {
	mu     sync.Mutex
	chunks []chunk
	size   int
	cut    bool
	closed bool
}

func (b *captured) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return len(p), nil
	}
	keep := p
	if room := maxCapture - b.size; len(keep) > room {
		keep, b.cut = keep[:room], true
	}
	if len(keep) > 0 {
		b.chunks = append(b.chunks, chunk{bytes.Clone(keep), time.Now()})
		b.size += len(keep)
	}
	return len(p), nil
}

func (b *captured) close() ([]chunk, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	return b.chunks, b.cut
}

// chunkReader reads chunks back, one at a time, so that at is when the bytes
// just read arrived, also through a decompressor on top.
type chunkReader struct {
	chunks []chunk
	at     time.Time
}

func (r *chunkReader) Read(p []byte) (int, error) {
	if len(r.chunks) == 0 {
		return 0, io.EOF
	}
	c := &r.chunks[0]
	r.at = c.at
	n := copy(p, c.data)
	if c.data = c.data[n:]; len(c.data) == 0 {
		r.chunks = r.chunks[1:]
	}
	return n, nil
}
