package goobs_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	goobs "github.com/andreykaipov/goobs"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
)

// Test_client_handshake_failure_does_not_leak covers goobs.New returning
// before authentication finishes. The caller gets only an error, so the
// client must close the socket and stop its goroutines itself.
func Test_client_handshake_failure_does_not_leak(t *testing.T) {
	t.Run("timeout waiting for hello", func(t *testing.T) {
		closed := make(chan struct{})
		srv := newHandshakeServer(t, func(conn *websocket.Conn) {
			defer close(closed)
			// Accept the socket and never send Hello.
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		})

		baseline := runtime.NumGoroutine()
		client, err := goobs.New(
			strings.TrimPrefix(srv.URL, "http://"),
			goobs.WithResponseTimeoutDuration(300*time.Millisecond),
		)
		if client != nil {
			t.Cleanup(func() { client.Disconnect() })
		}

		assert.EqualError(t, err, "timeout waiting for authentication: 300ms")
		waitForClose(t, closed)
		waitForBaselineGoroutines(t, baseline)
	})

	// Close code 4009 is returned to the caller. This subtest checks that path
	// still finishes and does not leave goroutines behind.
	t.Run("authentication failed", func(t *testing.T) {
		closed := make(chan struct{})
		srv := newHandshakeServer(t, func(conn *websocket.Conn) {
			defer close(closed)

			hello := []byte(`{"op":0,"d":{"obsWebSocketVersion":"5.0.0","rpcVersion":1,` +
				`"authentication":{"challenge":"challenge","salt":"salt"}}}`)
			if err := conn.WriteMessage(websocket.TextMessage, hello); err != nil {
				return
			}
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			if err := conn.WriteMessage(
				websocket.CloseMessage,
				websocket.FormatCloseMessage(4009, "Authentication failed."),
			); err != nil {
				return
			}
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		})

		baseline := runtime.NumGoroutine()
		client, err := goobs.New(
			strings.TrimPrefix(srv.URL, "http://"),
			goobs.WithResponseTimeoutDuration(2*time.Second),
		)
		if client != nil {
			t.Cleanup(func() { client.Disconnect() })
		}

		assert.Error(t, err)
		var closeErr *websocket.CloseError
		if assert.ErrorAs(t, err, &closeErr) {
			assert.Equal(t, 4009, closeErr.Code)
		}
		waitForClose(t, closed)
		waitForBaselineGoroutines(t, baseline)
	})

	t.Run("messages during authentication timeout", func(t *testing.T) {
		hello := []byte(`{"op":0,"d":{"obsWebSocketVersion":"5.0.0","rpcVersion":1,` +
			`"authentication":{"challenge":"challenge","salt":"salt"}}}`)
		for i := 0; i < 20; i++ {
			closed := make(chan struct{})
			srv := newHandshakeServer(t, func(conn *websocket.Conn) {
				defer close(closed)
				deadline := time.Now().Add(30 * time.Millisecond)
				for time.Now().Before(deadline) {
					if err := conn.WriteMessage(websocket.TextMessage, hello); err != nil {
						return
					}
				}
				for {
					if _, _, err := conn.ReadMessage(); err != nil {
						return
					}
				}
			})

			baseline := runtime.NumGoroutine()
			client, err := goobs.New(
				strings.TrimPrefix(srv.URL, "http://"),
				goobs.WithResponseTimeoutDuration(20*time.Millisecond),
			)
			if client != nil {
				t.Cleanup(func() { client.Disconnect() })
			}
			assert.Error(t, err)
			waitForClose(t, closed)
			waitForBaselineGoroutines(t, baseline)
			srv.Close()
		}
	})
}

// Test_client_request_roundtrip checks that a completed handshake can still
// exchange one request. Opcode sends share a lock with disconnect, and this
// guards that lock against stalling a normal response.
func Test_client_request_roundtrip(t *testing.T) {
	srv := newHandshakeServer(t, func(conn *websocket.Conn) {
		hello := []byte(`{"op":0,"d":{"obsWebSocketVersion":"5.0.0","rpcVersion":1,` +
			`"authentication":{"challenge":"c","salt":"s"}}}`)
		if err := conn.WriteMessage(websocket.TextMessage, hello); err != nil {
			return
		}
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		identified := []byte(`{"op":2,"d":{"negotiatedRpcVersion":1}}`)
		if err := conn.WriteMessage(websocket.TextMessage, identified); err != nil {
			return
		}
		_, raw, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var msg struct {
			D struct {
				RequestID string `json:"requestId"`
			} `json:"d"`
		}
		if err := json.Unmarshal(raw, &msg); err != nil {
			return
		}
		resp := []byte(`{"op":7,"d":{"requestType":"GetVersion","requestId":"` + msg.D.RequestID +
			`","requestStatus":{"result":true,"code":100},"responseData":{"obsVersion":"30.0.0",` +
			`"obsWebSocketVersion":"5.0.0","rpcVersion":1,"platform":"linux","platformDescription":"test"}}}`)
		_ = conn.WriteMessage(websocket.TextMessage, resp)
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})

	client, err := goobs.New(
		strings.TrimPrefix(srv.URL, "http://"),
		goobs.WithResponseTimeoutDuration(2*time.Second),
	)
	if !assert.NoError(t, err) {
		return
	}
	t.Cleanup(func() { client.Disconnect() })

	version, err := client.General.GetVersion()
	assert.NoError(t, err)
	if assert.NotNil(t, version) {
		assert.Equal(t, "30.0.0", version.ObsVersion)
	}
}

// Test_client_late_response_disconnect is a request that times out, then a
// late response and events, then Disconnect. Disconnect must return.
func Test_client_late_response_disconnect(t *testing.T) {
	late := make(chan struct{})
	srv := newHandshakeServer(t, func(conn *websocket.Conn) {
		if !writeHello(conn) {
			return
		}
		if _, _, err := conn.ReadMessage(); err != nil { // Identify
			return
		}
		if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"op":2,"d":{"negotiatedRpcVersion":1}}`)); err != nil {
			return
		}
		if _, _, err := conn.ReadMessage(); err != nil { // request
			return
		}
		time.Sleep(400 * time.Millisecond)
		resp := []byte(`{"op":7,"d":{"requestType":"GetVersion","requestId":"late",` +
			`"requestStatus":{"result":true,"code":100},"responseData":{}}}`)
		if err := conn.WriteMessage(websocket.TextMessage, resp); err != nil {
			return
		}
		event := []byte(`{"op":5,"d":{"eventType":"ExitStarted","eventIntent":1}}`)
		for i := 0; i < 3; i++ {
			if err := conn.WriteMessage(websocket.TextMessage, event); err != nil {
				return
			}
		}
		close(late)
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})

	baseline := runtime.NumGoroutine()
	client, err := newWithin(t, strings.TrimPrefix(srv.URL, "http://"), 2*time.Second,
		goobs.WithResponseTimeoutDuration(200*time.Millisecond))
	if !assert.NoError(t, err) {
		return
	}

	reqErr := make(chan error, 1)
	go func() {
		_, err := client.General.GetVersion()
		reqErr <- err
	}()

	select {
	case <-late:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not send the late response")
	}
	select {
	case err := <-reqErr:
		assert.Error(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("request did not return")
	}
	// The late response has to reach the opcode handler and block it before
	// Disconnect. Otherwise Disconnect runs first and the hang is not exercised.
	time.Sleep(200 * time.Millisecond)

	disconnectWithin(t, client, 2*time.Second)
	waitForBaselineGoroutines(t, baseline)
}

// Test_client_messages_before_hello sends a response and an event before
// Hello. New must return instead of blocking in the opcode handler.
func Test_client_messages_before_hello(t *testing.T) {
	closed := make(chan struct{})
	srv := newHandshakeServer(t, func(conn *websocket.Conn) {
		defer close(closed)
		resp := []byte(`{"op":7,"d":{"requestType":"GetVersion","requestId":"early",` +
			`"requestStatus":{"result":true,"code":100},"responseData":{}}}`)
		if err := conn.WriteMessage(websocket.TextMessage, resp); err != nil {
			return
		}
		event := []byte(`{"op":5,"d":{"eventType":"ExitStarted","eventIntent":1}}`)
		if err := conn.WriteMessage(websocket.TextMessage, event); err != nil {
			return
		}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})

	baseline := runtime.NumGoroutine()
	client, err := newWithin(t, strings.TrimPrefix(srv.URL, "http://"), 2*time.Second,
		goobs.WithResponseTimeoutDuration(300*time.Millisecond))
	if client != nil {
		t.Cleanup(func() { client.Disconnect() })
	}
	assert.Error(t, err)
	waitForClose(t, closed)
	waitForBaselineGoroutines(t, baseline)
}

func newHandshakeServer(t *testing.T, handle func(*websocket.Conn)) *httptest.Server {
	t.Helper()

	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		handle(conn)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func waitForClose(t *testing.T, closed <-chan struct{}) {
	t.Helper()

	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Error("expected server to observe the closed connection")
	}
}

func writeHello(conn *websocket.Conn) bool {
	hello := []byte(`{"op":0,"d":{"obsWebSocketVersion":"5.0.0","rpcVersion":1,` +
		`"authentication":{"challenge":"c","salt":"s"}}}`)
	return conn.WriteMessage(websocket.TextMessage, hello) == nil
}

func newWithin(t *testing.T, host string, d time.Duration, opts ...goobs.Option) (*goobs.Client, error) {
	t.Helper()

	type result struct {
		client *goobs.Client
		err    error
	}
	ch := make(chan result, 1)
	go func() {
		client, err := goobs.New(host, opts...)
		ch <- result{client, err}
	}()
	select {
	case r := <-ch:
		return r.client, r.err
	case <-time.After(d):
		t.Fatal("goobs.New hung")
		return nil, nil
	}
}

func disconnectWithin(t *testing.T, client *goobs.Client, d time.Duration) {
	t.Helper()

	done := make(chan error, 1)
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				done <- fmt.Errorf("panic: %v", rec)
			}
		}()
		done <- client.Disconnect()
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(d):
		t.Fatal("Disconnect hung")
	}
}

func waitForBaselineGoroutines(t *testing.T, baseline int) {
	t.Helper()

	deadline := time.Now().Add(2 * time.Second)
	for {
		if runtime.NumGoroutine() <= baseline {
			return
		}
		if time.Now().After(deadline) {
			buf := make([]byte, 64*1024)
			n := runtime.Stack(buf, true)
			t.Fatalf("goroutine leak: baseline %d, now %d\n%s", baseline, runtime.NumGoroutine(), buf[:n])
		}
		time.Sleep(10 * time.Millisecond)
	}
}
