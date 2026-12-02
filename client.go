package goobs

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/andreykaipov/goobs/api"
	"github.com/andreykaipov/goobs/api/closecodes"
	"github.com/andreykaipov/goobs/api/events"
	"github.com/andreykaipov/goobs/api/events/subscriptions"
	"github.com/andreykaipov/goobs/api/opcodes"
	"github.com/gorilla/websocket"
	"github.com/hashicorp/logutils"
	"github.com/mmcloughlin/profile"
)

// Client represents a client to an OBS websockets server.
type Client struct {
	// See [Client.Listen] for more information.
	IncomingEvents chan any

	client *api.Client
	Categories

	conn               *websocket.Conn
	connWLocker        sync.Mutex
	connRLocker        sync.Mutex
	scheme             string
	host               string
	password           string
	dialer             *websocket.Dialer
	requestHeader      http.Header
	eventSubscriptions int
	profiler           *profile.Profile
	once               sync.Once
	eventsMu           sync.RWMutex // Protects IncomingEvents from being closed while we send
	writeTimeout       time.Duration
}

// Option represents a functional option of a Client.
type Option func(*Client)

// WithPassword sets the password of a client.
func WithPassword(x string) Option {
	return func(o *Client) { o.password = x }
}

// WithEventSubscriptions specifies the events we'd like to subscribe to via
// [Client.Listen]. The value is a bitmask of any of the subscription values
// specified in [subscriptions]. By default, all event categories are
// subscribed, except for events marked as high volume. High volume events must
// be explicitly subscribed to.
func WithEventSubscriptions(x int) Option {
	return func(o *Client) { o.eventSubscriptions = x }
}

// WithLogger sets the logger this library will use. See the logger.Logger
// interface. Should be compatible with most third-party loggers.
func WithLogger(x api.Logger) Option {
	return func(o *Client) { o.client.Log = x }
}

// WithDialer sets the underlying [gorilla/websocket.Dialer] should one want to
// customize things like the handshake timeout or TLS configuration. If this is
// not set, it'll use the provided [gorilla/websocket.DefaultDialer].
func WithDialer(x *websocket.Dialer) Option {
	return func(o *Client) { o.dialer = x }
}

// WithRequestHeader sets custom headers our client can send when trying to
// connect to the WebSockets server, allowing us specify the origin,
// subprotocols, or the user agent.
func WithRequestHeader(x http.Header) Option {
	return func(o *Client) { o.requestHeader = x }
}

// WithResponseTimeout sets the time we're willing to wait to receive a response
// from the server for any request, before responding with an error. It's in
// milliseconds. The default timeout is 10 seconds.
//
// Deprecated: WithResponseTimeout interprets its argument as milliseconds, even
// though it is typed as [time.Duration]. Prefer WithResponseTimeoutDuration,
// which takes a proper [time.Duration] value.
func WithResponseTimeout(x time.Duration) Option {
	return WithResponseTimeoutDuration(x * time.Millisecond)
}

// WithResponseTimeoutDuration sets the time we're willing to wait to receive a
// response from the server for any request, before responding with an error.
func WithResponseTimeoutDuration(x time.Duration) Option {
	if x <= 0 {
		x = 10 * time.Second
	}

	return func(o *Client) {
		o.client.ResponseTimeout = x
	}
}

// WithWriteTimeoutDuration sets the time we're willing to wait for a single
// outgoing websocket write to finish before giving up on it. The default is
// 10 seconds.
func WithWriteTimeoutDuration(x time.Duration) Option {
	if x <= 0 {
		x = 10 * time.Second
	}

	return func(o *Client) { o.writeTimeout = x }
}

// WithScheme sets the protocol scheme to use when connecting to the server,
// e.g. "ws" or "wss". The default is "ws". Please note however that the
// obs-websocket server does not currently support connecting over wss (ref:
// https://github.com/obsproject/obs-websocket/issues/26). To be able to
// connect over wss, you'll need to firest set up a reverse proxy in front of
// the server. The obs-websocket folks have a guide here:
// https://github.com/obsproject/obs-websocket/wiki/SSL-Tunneling.
func WithScheme(x string) Option {
	return func(o *Client) { o.scheme = x }
}

/*
Disconnect sends a message to the OBS websocket server to close the client's
open connection. You should defer a disconnection after creating your client to
ensure the program doesn't leave any lingering connections open and potentially
leak memory, e.g.:

	client, err := goobs.New("localhost:4455", goobs.WithPassword("secret"))
	if err != nil {
		panic(err)
	}
	defer client.Disconnect()
*/
func (c *Client) Disconnect() error {
	defer func() {
		if c.profiler != nil {
			c.client.Log.Printf("[DEBUG] Ending profiling")
			c.profiler.Stop()
		}
	}()

	c.client.Log.Printf("[DEBUG] Sending disconnect message")
	c.markDisconnected()

	// CRITICAL: Close connection IMMEDIATELY (not in defer) to force goroutines to exit
	// This forces readJSON() in handleRawServerMessages to return an error immediately
	// Closing before writeMessage ensures goroutines see the closed connection right away
	if c.conn != nil {
		c.conn.Close()
	}

	// Try to send close message, but don't worry if it fails (connection is already closed)
	if err := c.writeMessage(
		websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, "Bye"),
	); err != nil {
		c.client.Log.Printf("[DEBUG] Error sending close message (connection already closed): %s", err)
	}

	return nil
}

func (c *Client) writeMessage(messageType int, data []byte) error {
	c.connWLocker.Lock()
	defer c.connWLocker.Unlock()
	if err := c.conn.SetWriteDeadline(time.Now().Add(c.writeTimeout)); err != nil {
		return err
	}
	return c.conn.WriteMessage(
		messageType,
		data,
	)
}

func (c *Client) markDisconnected() {
	c.once.Do(func() {
		c.client.Log.Printf("[TRACE] Closing internal channels")
		// Close Disconnected and Opcodes first - this will cause handleOpcodes
		// to exit its loop, preventing further calls to writeEvent
		c.client.Close()
		// Acquire write lock to ensure no writeEvent is currently sending
		c.eventsMu.Lock()
		defer c.eventsMu.Unlock()
		// Now safe to close IncomingEvents
		close(c.IncomingEvents)
	})
}

/*
New creates and configures a client to interact with the OBS websockets server.
It also opens up a connection, so be sure to check the error.
*/
func New(host string, opts ...Option) (*Client, error) {
	c := &Client{
		scheme:             "ws",
		host:               host,
		dialer:             websocket.DefaultDialer,
		requestHeader:      http.Header{"User-Agent": []string{"goobs/" + LibraryVersion}},
		eventSubscriptions: subscriptions.All,
		writeTimeout:       10 * time.Second,
		client: &api.Client{
			Disconnected:      make(chan struct{}),
			IncomingResponses: make(chan *opcodes.RequestResponse),
			Opcodes:           make(chan opcodes.Opcode),
			ResponseTimeout:   10 * time.Second,
			Log: log.New(
				&logutils.LevelFilter{
					Levels:   []logutils.LogLevel{"TRACE", "DEBUG", "INFO", "ERROR", ""},
					MinLevel: logutils.LogLevel(strings.ToUpper(os.Getenv("GOOBS_LOG"))),
					Writer: api.LoggerWithWrite(func(p []byte) (int, error) {
						return os.Stderr.WriteString(fmt.Sprintf("\033[36m%s\033[0m", p))
					}),
				},
				"",
				log.Ltime|log.Lshortfile,
			),
		},
		IncomingEvents: make(chan any, 100),
	}

	if os.Getenv("GOOBS_PROFILE") != "" {
		c.profiler = profile.Start(
			profile.AllProfiles,
			profile.ConfigEnvVar("GOOBS_PROFILE"),
			profile.WithLogger(c.client.Log.(*log.Logger)),
		)
	}

	for _, opt := range opts {
		opt(c)
	}

	if err := c.connect(); err != nil {
		return nil, err
	}

	setClients(c)

	return c, nil
}

func (c *Client) connect() (err error) {
	endpoint := strings.TrimSpace(c.host)
	if endpoint == "" {
		return fmt.Errorf("empty host")
	}
	if !strings.Contains(endpoint, "://") {
		endpoint = c.scheme + "://" + endpoint
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return err
	}
	if u.Host == "" {
		return fmt.Errorf("invalid endpoint %q (missing host)", c.host)
	}
	c.client.Log.Printf("[INFO] Connecting to %s", u.String())

	if c.conn, _, err = c.dialer.Dial(u.String(), c.requestHeader); err != nil {
		return err
	}

	// New returns only the error when authentication does not finish, so the
	// caller has no client to Disconnect. Tear the socket and the handler
	// goroutines down on every post-dial failure, including the timeout path.
	defer func() {
		if err != nil {
			c.markDisconnected()
			c.conn.Close()
		}
	}()

	// Buffered so a late Identified, failed Identify write, or 4009 close
	// cannot block its sender after connect has already returned.
	authComplete := make(chan error, 1)

	go c.handleRawServerMessages(authComplete)
	go func() {
		c.handleOpcodes(authComplete)

		// we write to IncomingResponses only from one place:
		// * c.handleOpcodes
		// and we also read from it in:
		// * c.client.SendRequest
		// thus the `close` must happen only after c.handleOpcodes finished,
		// and is desired to happen after c.client.SendRequest will stop
		// using the channel as well (to avoid handling nil Responses).
		//
		// This line right here:
		// * it is after c.handleOpcodes.
		// * this place is reachable only after c.client.Opcodes is closed,
		//   which is possible only when c.client.Disconnected is closed,
		//   which means c.client.SendRequest would not write into c.client.IncomingResponses.
		close(c.client.IncomingResponses)
	}()

	timer := time.NewTimer(c.client.ResponseTimeout)
	defer timer.Stop()
	select {
	case a := <-authComplete:
		return a
	case <-timer.C:
		return fmt.Errorf("timeout waiting for authentication: %dms", c.client.ResponseTimeout.Milliseconds())
	}
}

// trySendAuth delivers a handshake result without blocking. connect waits
// for at most one result; anything later must not pin a goroutine.
func trySendAuth(auth chan<- error, err error) {
	select {
	case auth <- err:
	default:
	}
}

func (c *Client) readJSON(v any) error {
	c.connRLocker.Lock()
	defer c.connRLocker.Unlock()
	return c.conn.ReadJSON(v)
}

// translates raw server messages into opcodes
func (c *Client) handleRawServerMessages(auth chan<- error) {
	defer c.client.Log.Printf("[TRACE] Finished handling raw server messages")

	for {
		// Check if disconnected before blocking on readJSON
		select {
		case <-c.client.Disconnected:
			c.client.Log.Printf("[DEBUG] Disconnected, exiting handleRawServerMessages")
			return
		default:
		}

		raw := json.RawMessage{}
		if err := c.readJSON(&raw); err != nil {
			switch t := err.(type) {
			case *json.UnmarshalTypeError:
				c.client.Log.Printf("[ERROR] Reading from connection: %s: %s", t, raw)
				continue
			case *websocket.CloseError:
				switch t.Code {
				case closecodes.MessageDecodeError:
					continue
				case closecodes.MissingDataField:
					continue
				case closecodes.InvalidDataFieldType:
					continue
				case closecodes.InvalidDataFieldValue:
					continue
				case closecodes.UnknownOpCode:
					continue
				case closecodes.AuthenticationFailed:
					trySendAuth(auth, err)
				}
				// this is like an "abrupt" disconnect
				c.client.Log.Printf("[DEBUG] Connection terminated: %s", t)
				c.markDisconnected()
				return
			default:
				switch t {
				case websocket.ErrCloseSent:
					// this is like a "graceful" disconnect (i think)
					c.client.Log.Printf("[DEBUG] Connection was closed: %s", t)
				default:
					select {
					case <-c.client.Disconnected:
					default:
						c.client.Log.Printf("[ERROR] Unhandled error: %s", t)
					}
				}
				// Every read error must stop the opcode loop, or handleOpcodes
				// blocks on Opcodes forever.
				c.markDisconnected()
				return
			}
		}

		c.client.Log.Printf("[TRACE] Raw server message: %s", raw)

		select {
		case <-c.client.Disconnected:
			// This might happen if the server sends messages to us
			// after we've already disconnected, e.g.:
			//
			// 1. client sends ToggleRecordPause request
			// 2. client gets the appropriate response for it
			// 3. client sends disconnect message immediately after
			// 4. client gets RecordStateChanged event
			c.client.Log.Printf("[DEBUG] Got %s from the server, but we've already disconnected!", raw)
			return
		default:
			opcode, err := opcodes.ParseRawMessage(raw)
			if err != nil {
				c.client.Log.Printf("[ERROR] Parse raw message: %s: %s", err, raw)
			}

			c.client.SendOpcode(opcode)
		}
	}
}

// here's the meat of the operation
// handles both server and client opcodes
func (c *Client) handleOpcodes(auth chan<- error) {
	defer c.client.Log.Printf("[TRACE] Finished handling opcodes")

	for op := range c.client.Opcodes {
		switch val := op.(type) {

		case *opcodes.Hello:
			c.client.Log.Printf("[INFO] Hello; authenticating...")

			// we always try to auth; servers with auth
			// disabled will just ignore it if anything
			hash := sha256.Sum256([]byte(c.password + val.Authentication.Salt))
			secret := base64.StdEncoding.EncodeToString(hash[:])
			authHash := sha256.Sum256([]byte(secret + val.Authentication.Challenge))
			authSecret := base64.StdEncoding.EncodeToString(authHash[:])

			go func() {
				c.client.SendOpcode(&opcodes.Identify{
					RPCVersion:         val.RPCVersion,
					Authentication:     authSecret,
					EventSubscriptions: c.eventSubscriptions,
				})
			}()

		case *opcodes.Identify:
			c.client.Log.Printf("[INFO] Identify;")

			msg := opcodes.Wrap(val).Bytes()
			if err := c.writeMessage(websocket.TextMessage, msg); err != nil {
				trySendAuth(auth, fmt.Errorf("sending Identify to server `%s`: %w", msg, err))
			}

		case *opcodes.Identified:
			c.client.Log.Printf("[INFO] Identified; negotiated RPC version: %d", val.NegotiatedRPCVersion)
			trySendAuth(auth, nil)

		case *opcodes.Reidentify:
			// can't imagine we need this

		case *opcodes.Event:
			c.client.Log.Printf("[TRACE] Got %s event: %s", val.Type, val.Data)

			event := events.GetType(val.Type)

			var data json.RawMessage
			if data = val.Data; data == nil {
				data = []byte("{}")
			}

			if err := json.Unmarshal(data, event); err != nil {
				c.client.Log.Printf("[ERROR] Unmarshalling `%s` into type %T: %s", val.Data, event, err)
			}

			c.writeEvent(event)

		case *opcodes.Request:
			c.client.Log.Printf("[TRACE] Got %s Request with ID %s", val.Type, val.ID)

			msg := opcodes.Wrap(val).Bytes()
			if err := c.writeMessage(websocket.TextMessage, msg); err != nil {
				c.client.Log.Printf("[ERROR] Sending Request to server `%s`: %s", msg, err)
			}

		case *opcodes.RequestResponse:
			c.client.Log.Printf("[TRACE] Got %s Response for ID %s (%d)", val.Type, val.ID, val.Status.Code)

			// Select on Disconnected. A bare send sticks this loop when the
			// caller has already stopped reading, and then shutdown cannot finish.
			select {
			case <-c.client.Disconnected:
				return
			case c.client.IncomingResponses <- val:
			}

		default:
			c.client.Log.Printf("[ERROR] Unhandled opcode %T", op)
		}
	}
}

// Since our events channel is buffered and might not necessarily be used, we
// purge old events and write latest ones so that whenever somebody might want
// to use it, they'll have the latest events available to them.
func (c *Client) writeEvent(event any) {
	// Quick check if disconnected - avoid unnecessary lock acquisition
	select {
	case <-c.client.Disconnected:
		return
	default:
	}

	// Acquire read lock to prevent markDisconnected() from closing the channel
	// while we're sending. This ensures we never send to a closed channel.
	c.eventsMu.RLock()
	defer c.eventsMu.RUnlock()

	// Try to send - use select to handle full channel. Every blocking
	// send also watches Disconnected: markDisconnected closes that
	// channel before it takes eventsMu, so this lock cannot pin Close.
	select {
	case <-c.client.Disconnected:
		return
	case c.IncomingEvents <- event:
		return
	default:
		// Channel is full, try to make room
		if len(c.IncomingEvents) == cap(c.IncomingEvents) {
			// incoming events was full (but might not be by now),
			// so safely read off the oldest, and write the latest
			select {
			case <-c.client.Disconnected:
				return
			case <-c.IncomingEvents:
			default:
			}

			// Channel is guaranteed to be open while we hold the lock.
			select {
			case <-c.client.Disconnected:
			case c.IncomingEvents <- event:
			}
		}
	}
}

// Listen hooks into the incoming events from the server. You'll have to make
// type assertions to ensure you're getting the right events, e.g.:
//
//	client.Listen(func(event any) {
//		switch val := event.(type) {
//		case *events.InputVolumeChanged:
//			// event i was looking for
//		default:
//			// other events
//		}
//	})
//
// If looking for high volume events, make sure you've initialized the client
// with the appropriate subscriptions with [WithEventSubscriptions].
func (c *Client) Listen(f func(any)) {
	defer c.client.Log.Printf("[TRACE] Finished handling incoming events")

	for event := range c.IncomingEvents {
		f(event)
	}
}
