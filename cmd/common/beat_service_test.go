package common

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func dialTestWs(t *testing.T, handler func(conn *websocket.Conn)) *websocket.Conn {
	t.Helper()
	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool { return true },
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		handler(conn)
	}))
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ws, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial test ws: %v", err)
	}
	t.Cleanup(func() { _ = ws.Close() })
	return ws
}

func TestServeWsClosesConnectionOnServerDisconnect(t *testing.T) {
	receivedStatus := make(chan struct{}, 1)
	ws := dialTestWs(t, func(conn *websocket.Conn) {
		if _, _, err := conn.ReadMessage(); err == nil {
			receivedStatus <- struct{}{}
		}
	})

	beat := NewBeatService(nil, t.TempDir())
	done := make(chan struct{})
	go func() {
		defer close(done)
		beat.serveWs(ws, 20*time.Millisecond)
	}()

	select {
	case <-receivedStatus:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial heartbeat status")
	}

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("serveWs did not return after server closed connection")
	}

	if err := ws.WriteMessage(websocket.TextMessage, []byte("ping")); err == nil {
		t.Fatal("expected client websocket to be closed after serveWs returned")
	}
}

func TestServeWsClosesAndExitsOnInitialHeartbeatWriteFailure(t *testing.T) {
	serverDone := make(chan struct{})
	ws := dialTestWs(t, func(conn *websocket.Conn) {
		defer close(serverDone)
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})

	if err := ws.SetWriteDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatalf("SetWriteDeadline: %v", err)
	}

	beat := NewBeatService(nil, t.TempDir())
	done := make(chan struct{})
	go func() {
		defer close(done)
		beat.serveWs(ws, 20*time.Millisecond)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("serveWs did not exit after initial heartbeat write failure")
	}

	select {
	case <-serverDone:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not observe websocket close after initial heartbeat write failure")
	}
}

func TestServeWsClosesAndExitsOnPeriodicHeartbeatWriteFailure(t *testing.T) {
	firstHeartbeat := make(chan struct{}, 1)
	serverDone := make(chan struct{})
	ws := dialTestWs(t, func(conn *websocket.Conn) {
		defer close(serverDone)
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			select {
			case firstHeartbeat <- struct{}{}:
			default:
			}
		}
	})

	beat := NewBeatService(nil, t.TempDir())
	var attempts atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		beat.serveWsWith(ws, 10*time.Millisecond, func(conn *websocket.Conn) error {
			if attempts.Add(1) == 1 {
				return beat.sendStatus(conn)
			}
			return errors.New("simulated periodic heartbeat write failure")
		})
	}()

	select {
	case <-firstHeartbeat:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first heartbeat")
	}

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("serveWs did not exit after periodic heartbeat write failure")
	}

	select {
	case <-serverDone:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not observe websocket close after periodic heartbeat write failure")
	}
}
