package ws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fasthttp/websocket"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fastjson"
)

type wrappingListener struct {
	net.Listener
	wrap func(net.Conn) net.Conn
}

func (l *wrappingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return l.wrap(conn), nil
}

// controlledConn injects a write error or a blocked write after the handshake.
type controlledConn struct {
	net.Conn
	failWrites   atomic.Bool
	blockWrite   bool
	writeStarted chan struct{}
	closed       chan struct{}
	finished     chan struct{}
	writeOnce    sync.Once
	closes       atomic.Int32
}

func (c *controlledConn) Write(p []byte) (int, error) {
	if !c.failWrites.Load() {
		return c.Conn.Write(p)
	}
	c.writeOnce.Do(func() { close(c.writeStarted) })
	if c.blockWrite {
		<-c.closed
	}
	return 0, errors.New("injected write failure")
}

func (c *controlledConn) Close() error {
	switch c.closes.Add(1) {
	case 1:
		close(c.closed)
	case 2:
		// fasthttp closes the connection after the hijack callback returns.
		close(c.finished)
	}
	return c.Conn.Close()
}

func startWebSocketServer(t *testing.T, rpc *JSONRPC2, wrap func(net.Conn) net.Conn) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if wrap != nil {
		listener = &wrappingListener{Listener: listener, wrap: wrap}
	}
	server := &fasthttp.Server{Handler: Handler(rpc, &websocket.FastHTTPUpgrader{})}
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.Serve(listener) }()
	t.Cleanup(func() {
		_ = listener.Close()
		select {
		case <-serveDone:
		case <-time.After(5 * time.Second):
			t.Error("WebSocket server did not stop")
		}
	})
	return "ws://" + listener.Addr().String()
}

func dialWebSocket(t *testing.T, address string) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(address, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func awaitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestWebSocketConcurrentRequestLimit(t *testing.T) {
	const limit = 100
	rpc := NewJSONRPC2()
	started := make(chan struct{}, limit+1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	rpc.RegisterMethodFunc("block", func(params *fastjson.Value) (interface{}, error) {
		started <- struct{}{}
		<-release
		return "ok", nil
	})
	address := startWebSocketServer(t, rpc, nil)
	conn := dialWebSocket(t, address)
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	for i := 0; i <= limit; i++ {
		request := fmt.Sprintf(`{"jsonrpc":"2.0","method":"block","id":%d}`, i)
		if err := conn.WriteMessage(websocket.TextMessage, []byte(request)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < limit; i++ {
		awaitSignal(t, started, "request to start")
	}
	select {
	case <-started:
		t.Fatal("more than 100 requests started concurrently")
	case <-time.After(200 * time.Millisecond):
	}
	// Once a slot is freed, the next request must be allowed to start.
	release <- struct{}{}
	awaitSignal(t, started, "queued request to start")
	releaseOnce.Do(func() { close(release) })

	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	ids := make(map[int]bool, limit+1)
	for i := 0; i <= limit; i++ {
		_, payload, err := conn.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		var response struct {
			ID     int    `json:"id"`
			Result string `json:"result"`
		}
		if err := json.Unmarshal(payload, &response); err != nil {
			t.Fatal(err)
		}
		if response.ID < 0 || response.ID > limit || ids[response.ID] || response.Result != "ok" {
			t.Fatalf("unexpected response: %s", payload)
		}
		ids[response.ID] = true
	}
}

func TestWebSocketWriteFailureClosesConnection(t *testing.T) {
	rpc := NewJSONRPC2()
	started := make(chan struct{})
	canceled := make(chan struct{})
	rpc.RegisterMethodContext("wait", func(ctx context.Context, arena *fastjson.Arena, params *fastjson.Value) (interface{}, error) {
		close(started)
		<-ctx.Done()
		close(canceled)
		return nil, ctx.Err()
	})
	rpc.RegisterMethodFunc("test", func(params *fastjson.Value) (interface{}, error) {
		return "ok", nil
	})
	accepted := make(chan *controlledConn, 1)
	address := startWebSocketServer(t, rpc, func(conn net.Conn) net.Conn {
		wrapped := &controlledConn{
			Conn:         conn,
			writeStarted: make(chan struct{}),
			closed:       make(chan struct{}),
			finished:     make(chan struct{}),
		}
		accepted <- wrapped
		return wrapped
	})
	conn := dialWebSocket(t, address)
	serverConn := <-accepted
	serverConn.failWrites.Store(true)
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"jsonrpc":"2.0","method":"wait","id":2}`)); err != nil {
		t.Fatal(err)
	}
	awaitSignal(t, started, "context-aware method to start")
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"jsonrpc":"2.0","method":"test","id":1}`)); err != nil {
		t.Fatal(err)
	}
	awaitSignal(t, serverConn.writeStarted, "response write")
	awaitSignal(t, serverConn.closed, "underlying connection to close")
	awaitSignal(t, canceled, "active method to be canceled")
	awaitSignal(t, serverConn.finished, "WebSocket handler to finish")
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := conn.ReadMessage(); err == nil {
		t.Fatal("expected the connection to be closed")
	} else if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
		t.Fatalf("connection remained open: %v", err)
	}
}

func TestWebSocketDisconnectCancelsRequestsWithFullConcurrency(t *testing.T) {
	rpc := NewJSONRPC2()
	started := make(chan struct{}, maxConcurrentMessages+1)
	canceled := make(chan struct{}, maxConcurrentMessages+1)
	rpc.RegisterMethodContext("wait", func(ctx context.Context, arena *fastjson.Arena, params *fastjson.Value) (interface{}, error) {
		started <- struct{}{}
		<-ctx.Done()
		canceled <- struct{}{}
		return nil, ctx.Err()
	})
	accepted := make(chan *controlledConn, 1)
	address := startWebSocketServer(t, rpc, func(conn net.Conn) net.Conn {
		wrapped := &controlledConn{
			Conn:         conn,
			writeStarted: make(chan struct{}),
			closed:       make(chan struct{}),
			finished:     make(chan struct{}),
		}
		accepted <- wrapped
		return wrapped
	})
	conn := dialWebSocket(t, address)
	serverConn := <-accepted
	for i := 0; i < maxConcurrentMessages; i++ {
		request := fmt.Sprintf(`{"jsonrpc":"2.0","method":"wait","id":%d}`, i)
		if err := conn.WriteMessage(websocket.TextMessage, []byte(request)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < maxConcurrentMessages; i++ {
		awaitSignal(t, started, "active request")
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"jsonrpc":"2.0","method":"wait","id":100}`)); err != nil {
		t.Fatal(err)
	}

	// A pong proves that the server read the queued request and continued
	// processing control frames while all execution slots were occupied.
	pong := make(chan struct{}, 1)
	conn.SetPongHandler(func(string) error {
		pong <- struct{}{}
		return nil
	})
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		_, _, _ = conn.ReadMessage()
	}()
	if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	awaitSignal(t, pong, "pong after queued request")
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	awaitSignal(t, readerDone, "client reader to finish")
	for i := 0; i < maxConcurrentMessages; i++ {
		awaitSignal(t, canceled, "active request cancellation")
	}
	awaitSignal(t, serverConn.finished, "WebSocket handler to finish")
	select {
	case <-started:
		t.Fatal("queued request started after disconnect")
	default:
	}
}

func TestWebSocketDisconnectDoesNotWaitForLegacyMethod(t *testing.T) {
	rpc := NewJSONRPC2()
	started := make(chan struct{})
	release := make(chan struct{})
	returned := make(chan struct{})
	var releaseOnce sync.Once
	rpc.RegisterMethodFunc("wait", func(params *fastjson.Value) (interface{}, error) {
		close(started)
		<-release
		close(returned)
		return "ok", nil
	})
	accepted := make(chan *controlledConn, 1)
	address := startWebSocketServer(t, rpc, func(conn net.Conn) net.Conn {
		wrapped := &controlledConn{
			Conn:         conn,
			writeStarted: make(chan struct{}),
			closed:       make(chan struct{}),
			finished:     make(chan struct{}),
		}
		accepted <- wrapped
		return wrapped
	})
	conn := dialWebSocket(t, address)
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	serverConn := <-accepted
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"jsonrpc":"2.0","method":"wait","id":1}`)); err != nil {
		t.Fatal(err)
	}
	awaitSignal(t, started, "legacy method to start")
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	awaitSignal(t, serverConn.finished, "WebSocket handler to finish while method is blocked")
	releaseOnce.Do(func() { close(release) })
	awaitSignal(t, returned, "legacy method to return")
}

func TestWebSocketClosesOverloadedConnection(t *testing.T) {
	rpc := NewJSONRPC2()
	started := make(chan struct{}, maxConcurrentMessages)
	canceled := make(chan struct{}, maxConcurrentMessages)
	rpc.RegisterMethodContext("wait", func(ctx context.Context, arena *fastjson.Arena, params *fastjson.Value) (interface{}, error) {
		started <- struct{}{}
		<-ctx.Done()
		canceled <- struct{}{}
		return nil, ctx.Err()
	})
	address := startWebSocketServer(t, rpc, nil)
	conn := dialWebSocket(t, address)
	for i := 0; i < maxConcurrentMessages; i++ {
		request := fmt.Sprintf(`{"jsonrpc":"2.0","method":"wait","id":%d}`, i)
		if err := conn.WriteMessage(websocket.TextMessage, []byte(request)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < maxConcurrentMessages; i++ {
		awaitSignal(t, started, "active request")
	}
	for i := 0; i <= maxPendingMessages; i++ {
		request := fmt.Sprintf(`{"jsonrpc":"2.0","method":"wait","id":%d}`, maxConcurrentMessages+i)
		if err := conn.WriteMessage(websocket.TextMessage, []byte(request)); err != nil {
			t.Fatal(err)
		}
	}
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	_, _, err := conn.ReadMessage()
	if !websocket.IsCloseError(err, websocket.CloseTryAgainLater) {
		t.Fatalf("expected overload close code %d, got %v", websocket.CloseTryAgainLater, err)
	}
	for i := 0; i < maxConcurrentMessages; i++ {
		awaitSignal(t, canceled, "overloaded request cancellation")
	}
}

func TestWebSocketDisconnectInterruptsBlockedWrite(t *testing.T) {
	rpc := NewJSONRPC2()
	rpc.RegisterMethodFunc("test", func(params *fastjson.Value) (interface{}, error) {
		return "ok", nil
	})
	accepted := make(chan *controlledConn, 1)
	address := startWebSocketServer(t, rpc, func(conn net.Conn) net.Conn {
		wrapped := &controlledConn{
			Conn:         conn,
			blockWrite:   true,
			writeStarted: make(chan struct{}),
			closed:       make(chan struct{}),
			finished:     make(chan struct{}),
		}
		accepted <- wrapped
		return wrapped
	})
	conn := dialWebSocket(t, address)
	serverConn := <-accepted
	serverConn.failWrites.Store(true)
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"jsonrpc":"2.0","method":"test","id":1}`)); err != nil {
		t.Fatal(err)
	}
	awaitSignal(t, serverConn.writeStarted, "blocked response write")
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	awaitSignal(t, serverConn.closed, "underlying connection to close")
	awaitSignal(t, serverConn.finished, "WebSocket handler to finish")
}

func TestWebSocketHandshakePreservesErrorStatus(t *testing.T) {
	address := startWebSocketServer(t, NewJSONRPC2(), nil)
	header := http.Header{"Origin": []string{"https://other.example"}}
	conn, response, err := websocket.DefaultDialer.Dial(address, header)
	if conn != nil {
		_ = conn.Close()
	}
	if err == nil || response == nil {
		t.Fatalf("expected rejected handshake, got response=%v err=%v", response, err)
	}
	if response.Body != nil {
		defer response.Body.Close()
	}
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("handshake status=%d, want %d", response.StatusCode, http.StatusForbidden)
	}
}
