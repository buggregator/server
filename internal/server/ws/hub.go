package ws

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/buggregator/server/v2/internal/metrics"
	"nhooyr.io/websocket"
)

// Hub manages WebSocket connections and broadcasts messages
// using the Centrifugo v5 JSON protocol.
type Hub struct {
	mu              sync.RWMutex
	clients         map[*client]struct{}
	rpcHandler      RPCHandler
	projectProvider ProjectProvider
	metrics         *metrics.Collector
	serverChannels  []string // extra channels every client is subscribed to

	// validToken checks connect.token when API auth is on; nil = auth off.
	validToken TokenValidator
	// connectTimeout closes a socket that has not passed connect in time
	// (auth on only).
	connectTimeout time.Duration
	// pingInterval is how often a connected client gets a ping ({}); the
	// connect reply promises it, and centrifuge-js drops a socket that gets
	// none within ping + its maxServerPingDelay (10 s).
	pingInterval time.Duration
	// writeTimeout bounds one write to a socket.
	writeTimeout time.Duration
}

// DefaultPingInterval is the server ping period announced in the connect
// reply (Centrifugo's default).
const DefaultPingInterval = 25 * time.Second

// DefaultConnectTimeout is how long, with auth on, a socket may stay open
// without a connect that passed.
const DefaultConnectTimeout = 10 * time.Second

// DefaultWriteTimeout is how long one write to a socket may take before the
// socket is given up.
const DefaultWriteTimeout = 10 * time.Second

// sendQueueSize is how many messages may wait for one socket. A client that
// falls further behind is closed; centrifuge-js reconnects and the page
// reloads its lists.
const sendQueueSize = 256

// TokenValidator reports whether an API auth token is valid and when it
// expires (zero time: never).
type TokenValidator func(token string) (expires time.Time, ok bool)

// RPCHandler processes Centrifugo RPC calls (e.g., "delete:api/event/{id}").
type RPCHandler interface {
	HandleRPC(method, uri string, data json.RawMessage) (json.RawMessage, error)
}

// remoteRPCHandler is an RPCHandler that also takes the caller's address.
type remoteRPCHandler interface {
	HandleRPCFrom(remoteAddr, method, uri string, data json.RawMessage) (json.RawMessage, error)
}

// ProjectProvider returns the list of project keys for server-side subscriptions.
type ProjectProvider func() []string

type client struct {
	conn *websocket.Conn
	ctx  context.Context
	// remoteAddr is the peer of the socket, passed on to RPC calls.
	remoteAddr string

	// send is written to the socket by writePump alone, so a slow peer holds
	// up nobody else.
	send chan []byte
	// slow is closed (once, under mu) when a push found send full.
	slow chan struct{}

	// mu guards the server-side subscriptions below and orders the connect
	// reply before any push that depends on it.
	mu        sync.Mutex
	connected bool            // the connect reply was sent
	subs      map[string]bool // server-side channels the client knows
	expiry    *time.Timer     // closes the socket when its token expires
	token     string          // the token of the connect (auth on)
}

func NewHub() *Hub {
	return &Hub{
		clients:        make(map[*client]struct{}),
		connectTimeout: DefaultConnectTimeout,
		pingInterval:   DefaultPingInterval,
		writeTimeout:   DefaultWriteTimeout,
	}
}

// SetRPCHandler sets the handler for Centrifugo RPC calls.
func (h *Hub) SetRPCHandler(handler RPCHandler) {
	h.rpcHandler = handler
}

// SetTokenValidator turns on auth for the socket: a connect needs a token v
// accepts, only connected clients get commands answered and pushes, a socket
// without a passed connect is closed after the connect timeout, and a socket
// is closed when its token expires. Call it before serving.
func (h *Hub) SetTokenValidator(v TokenValidator) {
	h.validToken = v
}

// SetProjectProvider sets the function that returns project keys for auto-subscription.
func (h *Hub) SetProjectProvider(p ProjectProvider) {
	h.projectProvider = p
}

// ProjectKeys returns the project keys clients are subscribed to at connect;
// "default" when no provider is set.
func (h *Hub) ProjectKeys() []string {
	if h.projectProvider == nil {
		return []string{"default"}
	}
	return h.projectProvider()
}

// AddServerChannel subscribes every client to channel on connect
// (server-side subscription), like the project channels.
func (h *Hub) AddServerChannel(channel string) {
	h.serverChannels = append(h.serverChannels, channel)
}

// SetMetrics sets the metrics collector for the hub.
func (h *Hub) SetMetrics(m *metrics.Collector) {
	h.metrics = m
}

// Run keeps the hub alive until context is cancelled.
func (h *Hub) Run(ctx context.Context) {
	<-ctx.Done()
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.clients {
		c.conn.Close(websocket.StatusGoingAway, "server shutting down")
	}
}

// HandleUpgrade is the HTTP handler for /connection/websocket.
func (h *Hub) HandleUpgrade(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		slog.Error("websocket accept error", "err", err)
		return
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	c := &client{
		conn:       conn,
		ctx:        ctx,
		remoteAddr: r.RemoteAddr,
		send:       make(chan []byte, sendQueueSize),
		slow:       make(chan struct{}),
	}
	if h.validToken != nil {
		deadline := time.AfterFunc(h.connectTimeout, func() {
			if !c.isConnected() {
				c.conn.Close(websocket.StatusPolicyViolation, "connect timeout")
			}
		})
		defer deadline.Stop()
		defer func() {
			c.mu.Lock()
			if c.expiry != nil {
				c.expiry.Stop()
			}
			c.mu.Unlock()
		}()
	}
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
	if h.metrics != nil {
		h.metrics.WSConnectionsActive.Inc()
	}

	defer func() {
		h.mu.Lock()
		delete(h.clients, c)
		h.mu.Unlock()
		if h.metrics != nil {
			h.metrics.WSConnectionsActive.Dec()
		}
	}()

	go func() {
		// A socket that cannot be written to is over: end its read loop too.
		defer cancel()
		h.writePump(c)
	}()
	go h.pingLoop(c)

	// Read loop — handle Centrifugo protocol commands.
	for {
		_, data, err := conn.Read(c.ctx)
		if err != nil {
			break
		}
		h.handleClientMessage(c, data)
	}
}

// writePump writes the queued messages to the socket until the socket ends, a
// write fails or times out, or the client fell too far behind.
func (h *Hub) writePump(c *client) {
	for {
		select {
		case <-c.slow:
			c.conn.Close(websocket.StatusPolicyViolation, "client too slow")
			return
		default:
		}
		select {
		case <-c.ctx.Done():
			return
		case <-c.slow:
			// Closed at the top of the loop.
		case msg := <-c.send:
			ctx, cancel := context.WithTimeout(c.ctx, h.writeTimeout)
			err := c.conn.Write(ctx, websocket.MessageText, msg)
			cancel()
			if err != nil {
				slog.Debug("websocket write error", "err", err)
				return
			}
		}
	}
}

// push queues a message without waiting; a full queue marks the client slow
// and writePump closes it. The caller holds c.mu.
func (c *client) push(msg []byte) {
	select {
	case <-c.slow:
		return
	default:
	}
	select {
	case c.send <- msg:
	default:
		slog.Debug("websocket client too slow, closing", "remote", c.remoteAddr)
		close(c.slow)
	}
}

// reply queues the answer to a command. It waits for room: only the client's
// own read loop calls it, so a client that sends many commands at once waits
// for its own answers and is not closed as slow. Never call it with c.mu held.
func (c *client) reply(msg []byte) {
	select {
	case c.send <- msg:
	case <-c.slow:
	case <-c.ctx.Done():
	}
}

// pingLoop sends a connected client a ping ({} in the Centrifugo JSON
// protocol) every pingInterval until its socket ends. Without it
// centrifuge-js, told to expect pings in the connect reply, closes and
// reopens the socket every ~35 s and reloads the event list each time.
func (h *Hub) pingLoop(c *client) {
	t := time.NewTicker(h.pingInterval)
	defer t.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-t.C:
			c.mu.Lock()
			if c.connected {
				c.push([]byte("{}"))
			}
			c.mu.Unlock()
		}
	}
}

// handleClientMessage processes incoming Centrifugo JSON protocol messages.
// Format: newline-delimited JSON commands.
func (h *Hub) handleClientMessage(c *client, data []byte) {
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		var cmd centrifugoCommand
		if err := json.Unmarshal([]byte(line), &cmd); err != nil {
			slog.Debug("ws: invalid command", "err", err)
			continue
		}

		if cmd.Connect != nil {
			if !h.connectClient(c, cmd.ID, cmd.Connect.Token) {
				return
			}
			continue
		}
		if cmd.ID == 0 && cmd.Subscribe == nil && cmd.RPC == nil {
			// The client's pong ({}) to a server ping: no reply, or the
			// client would take the reply for a ping and pong again.
			continue
		}
		if h.validToken != nil && !c.isConnected() {
			// Auth on: nothing is answered before a connect with a valid token.
			continue
		}
		reply := h.processCommand(c, cmd)
		replyBytes, _ := json.Marshal(reply)
		c.reply(replyBytes)
	}
}

// connectClient answers a connect command and remembers the server-side
// channels it gave, so Broadcast can subscribe the client to channels that
// appear later (a project created after the page opened). With auth on, a
// connect without a valid token gets error 109 and the socket is closed with
// 1008; it returns false then. centrifuge-js reconnects on that close code
// and, on 109, asks its getToken for a fresh token first. A token that
// expires later closes the socket then with 3500, on which centrifuge-js does
// not reconnect: the page connects again after a new login.
func (h *Hub) connectClient(c *client, id uint32, token string) bool {
	var expires time.Time
	if h.validToken != nil {
		var ok bool
		if token != "" {
			expires, ok = h.validToken(token)
		}
		if !ok {
			return h.refuseConnect(c, id)
		}
	}

	reply := h.handleConnect(id)
	replyBytes, _ := json.Marshal(reply)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.subs = make(map[string]bool, len(reply.Connect.Subs))
	for ch := range reply.Connect.Subs {
		c.subs[ch] = true
	}
	c.push(replyBytes)
	c.connected = true
	c.token = token
	if !expires.IsZero() {
		if c.expiry != nil {
			c.expiry.Stop()
		}
		c.expiry = time.AfterFunc(time.Until(expires), func() {
			c.conn.Close(websocket.StatusCode(3500), "token expired")
		})
	}
	return true
}

// RecheckTokens closes, with 3500, every connected socket whose token no
// longer passes the validator (its session was revoked by a logout, or the
// allow-list dropped its user). centrifuge-js does not reconnect on 3500.
func (h *Hub) RecheckTokens() {
	if h.validToken == nil {
		return
	}
	h.mu.RLock()
	clients := make([]*client, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.RUnlock()
	for _, c := range clients {
		c.mu.Lock()
		token, connected := c.token, c.connected
		c.mu.Unlock()
		if !connected {
			continue
		}
		if _, ok := h.validToken(token); !ok {
			c.conn.Close(websocket.StatusCode(3500), "token revoked")
		}
	}
}

// refuseConnect answers a connect with error 109 and closes the socket. It
// writes past the queue: the answer must be out before the close.
func (h *Hub) refuseConnect(c *client, id uint32) bool {
	reply, _ := json.Marshal(centrifugoReply{
		ID:    id,
		Error: &centrifugoError{Code: 109, Message: "unauthorized"},
	})
	ctx, cancel := context.WithTimeout(c.ctx, h.writeTimeout)
	_ = c.conn.Write(ctx, websocket.MessageText, reply)
	cancel()
	c.conn.Close(websocket.StatusPolicyViolation, "unauthorized")
	return false
}

func (c *client) isConnected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connected
}

// processCommand handles a single Centrifugo protocol command.
func (h *Hub) processCommand(c *client, cmd centrifugoCommand) centrifugoReply {
	if cmd.Connect != nil {
		return h.handleConnect(cmd.ID)
	}
	if cmd.Subscribe != nil {
		return h.handleSubscribe(cmd.ID, cmd.Subscribe)
	}
	if cmd.RPC != nil {
		return h.handleRPC(c, cmd.ID, cmd.RPC)
	}
	// Ping (empty command with just id) — respond with empty reply.
	return centrifugoReply{ID: cmd.ID}
}

func (h *Hub) handleConnect(id uint32) centrifugoReply {
	// Build server-side subscriptions for all project channels.
	subs := make(map[string]serverSideSubV)
	if h.projectProvider != nil {
		for _, key := range h.projectProvider() {
			subs["events.project."+key] = serverSideSubV{}
		}
	}
	for _, ch := range h.serverChannels {
		subs[ch] = serverSideSubV{}
	}

	return centrifugoReply{
		ID: id,
		Connect: &connectResult{
			Client:  "go-buggregator",
			Version: "0.0.1",
			Ping:    max(1, int(h.pingInterval/time.Second)),
			Pong:    true,
			Subs:    subs,
		},
	}
}

func (h *Hub) handleSubscribe(id uint32, sub *subscribeRequest) centrifugoReply {
	return centrifugoReply{
		ID:        id,
		Subscribe: &subscribeResult{},
	}
}

func (h *Hub) handleRPC(c *client, id uint32, rpc *rpcRequest) centrifugoReply {
	if h.rpcHandler == nil {
		return centrifugoReply{
			ID:    id,
			Error: &centrifugoError{Code: 100, Message: "RPC not supported"},
		}
	}

	// Parse method format: "delete:api/event/{id}"
	parts := strings.SplitN(rpc.Method, ":", 2)
	if len(parts) != 2 {
		return centrifugoReply{
			ID:    id,
			Error: &centrifugoError{Code: 102, Message: "invalid RPC method format"},
		}
	}

	httpMethod := strings.ToUpper(parts[0])
	uri := parts[1]

	var result json.RawMessage
	var err error
	if rh, ok := h.rpcHandler.(remoteRPCHandler); ok && c != nil {
		result, err = rh.HandleRPCFrom(c.remoteAddr, httpMethod, uri, rpc.Data)
	} else {
		result, err = h.rpcHandler.HandleRPC(httpMethod, uri, rpc.Data)
	}
	if err != nil {
		return centrifugoReply{
			ID:    id,
			Error: &centrifugoError{Code: 100, Message: err.Error()},
		}
	}

	return centrifugoReply{
		ID:  id,
		RPC: &rpcResult{Data: result},
	}
}

// Broadcast queues a publication push for all connected clients. It never
// waits for a socket.
func (h *Hub) Broadcast(channel, eventName string, payload any) {
	pubData := map[string]any{
		"event": eventName,
		"data":  payload,
	}
	pubDataBytes, err := json.Marshal(pubData)
	if err != nil {
		slog.Error("broadcast marshal error", "err", err)
		return
	}

	push := centrifugoPush{
		Push: &pushData{
			Channel: channel,
			Pub: &publication{
				Data: json.RawMessage(pubDataBytes),
			},
		},
	}

	msg, _ := json.Marshal(push)
	// Server-side subscribe push: centrifuge-js drops publications of a
	// channel it was never subscribed to, and server-side channels are given
	// only at connect.
	subMsg, _ := json.Marshal(centrifugoPush{Push: &pushData{Channel: channel, Subscribe: &subscribePush{}}})

	h.mu.RLock()
	defer h.mu.RUnlock()

	for c := range h.clients {
		c.mu.Lock()
		if h.validToken != nil && !c.connected {
			// Auth on: no data for a socket that has not passed connect.
			c.mu.Unlock()
			continue
		}
		if c.connected && !c.subs[channel] {
			c.subs[channel] = true
			c.push(subMsg)
		}
		c.push(msg)
		c.mu.Unlock()
	}

	if h.metrics != nil {
		h.metrics.WSMessagesSentTotal.WithLabelValues(channel).Inc()
	}
}

// --- Centrifugo v5 JSON protocol types ---

// Client → Server command.
type centrifugoCommand struct {
	ID        uint32            `json:"id"`
	Connect   *connectRequest   `json:"connect,omitempty"`
	Subscribe *subscribeRequest `json:"subscribe,omitempty"`
	RPC       *rpcRequest       `json:"rpc,omitempty"`
}

type connectRequest struct {
	Token   string         `json:"token,omitempty"`
	Data    map[string]any `json:"data,omitempty"`
	Name    string         `json:"name,omitempty"`
	Version string         `json:"version,omitempty"`
}

type subscribeRequest struct {
	Channel string `json:"channel"`
}

type rpcRequest struct {
	Method string          `json:"method"`
	Data   json.RawMessage `json:"data,omitempty"`
}

// Server → Client reply (response to a command with id).
type centrifugoReply struct {
	ID        uint32           `json:"id,omitempty"`
	Connect   *connectResult   `json:"connect,omitempty"`
	Subscribe *subscribeResult `json:"subscribe,omitempty"`
	RPC       *rpcResult       `json:"rpc,omitempty"`
	Error     *centrifugoError `json:"error,omitempty"`
}

type connectResult struct {
	Client  string                    `json:"client"`
	Version string                    `json:"version"`
	Ping    int                       `json:"ping,omitempty"`
	Pong    bool                      `json:"pong,omitempty"`
	Subs    map[string]serverSideSubV `json:"subs,omitempty"`
}

type serverSideSubV struct {
	Recoverable bool `json:"recoverable,omitempty"`
}

type subscribeResult struct{}

type rpcResult struct {
	Data json.RawMessage `json:"data"`
}

type centrifugoError struct {
	Code    uint32 `json:"code"`
	Message string `json:"message"`
}

// Server → Client push (no id, unsolicited).
type centrifugoPush struct {
	Push *pushData `json:"push"`
}

type pushData struct {
	Channel   string         `json:"channel"`
	Pub       *publication   `json:"pub,omitempty"`
	Subscribe *subscribePush `json:"subscribe,omitempty"`
}

// subscribePush tells the client it is now subscribed to the push's channel
// (a server-side subscription made after connect).
type subscribePush struct {
	Recoverable bool `json:"recoverable,omitempty"`
}

type publication struct {
	Data json.RawMessage `json:"data"`
}
