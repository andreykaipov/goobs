package goobs

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
)

// Test_client_read_error_after_connect drops the TCP connection without a
// websocket close frame after a successful handshake. The read error must
// close Disconnected and IncomingEvents and stop the handler goroutines.
// Disconnect is not called first.
func Test_client_read_error_after_connect(t *testing.T) {
	var rawConn net.Conn
	dialer := *websocket.DefaultDialer
	dialer.NetDialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err == nil {
			rawConn = c
		}
		return c, err
	}

	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		hello := []byte(`{"op":0,"d":{"obsWebSocketVersion":"5.0.0","rpcVersion":1,` +
			`"authentication":{"challenge":"c","salt":"s"}}}`)
		if err := conn.WriteMessage(websocket.TextMessage, hello); err != nil {
			return
		}
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"op":2,"d":{"negotiatedRpcVersion":1}}`)); err != nil {
			return
		}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)

	baseline := runtime.NumGoroutine()
	client, err := New(
		strings.TrimPrefix(srv.URL, "http://"),
		WithDialer(&dialer),
		WithResponseTimeoutDuration(time.Second),
	)
	if !assert.NoError(t, err) {
		return
	}
	if rawConn == nil {
		t.Fatal("dial did not record a connection")
	}
	assert.NoError(t, rawConn.Close())

	select {
	case <-client.client.Disconnected:
	case <-time.After(2 * time.Second):
		t.Fatal("Disconnected was not closed")
	}

	deadline := time.After(time.Second)
	for {
		select {
		case _, ok := <-client.IncomingEvents:
			if !ok {
				goto closed
			}
		case <-deadline:
			t.Fatal("IncomingEvents was not closed")
		}
	}
closed:

	reqDone := make(chan error, 1)
	go func() {
		_, err := client.General.GetVersion()
		reqDone <- err
	}()
	select {
	case err := <-reqDone:
		assert.EqualError(t, err, "request GetVersion: client already disconnected")
	case <-time.After(2 * time.Second):
		t.Fatal("request after dropped connection hung")
	}

	limit := time.Now().Add(2 * time.Second)
	for {
		if runtime.NumGoroutine() <= baseline {
			return
		}
		if time.Now().After(limit) {
			buf := make([]byte, 64*1024)
			n := runtime.Stack(buf, true)
			t.Fatalf("goroutine leak: baseline %d, now %d\n%s", baseline, runtime.NumGoroutine(), buf[:n])
		}
		time.Sleep(10 * time.Millisecond)
	}
}
