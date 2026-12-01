package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/librescoot/uplink-server/internal/auth"
	"github.com/librescoot/uplink-server/internal/models"
	"github.com/librescoot/uplink-server/internal/storage"
)

const testAPIKey = "test-api-key"

func newWebTestServer(t *testing.T) string {
	t.Helper()
	h := NewWebUIHandler(storage.NewStateStore(""), storage.NewEventStore(10, ""),
		storage.NewConnectionManager(0), auth.NewAuthenticator(&models.Config{}), nil, testAPIKey)
	srv := httptest.NewServer(http.HandlerFunc(h.HandleWebConnection))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

func dialWS(t *testing.T, url string, header http.Header) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	conn, resp, err := websocket.DefaultDialer.Dial(url, header)
	if conn != nil {
		t.Cleanup(func() { conn.Close() })
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	}
	return conn, resp, err
}

func readType(t *testing.T, conn *websocket.Conn) (string, error) {
	t.Helper()
	var msg WebMessage
	err := conn.ReadJSON(&msg)
	return msg.Type, err
}

func TestWebSocketWebAuth(t *testing.T) {
	url := newWebTestServer(t)

	t.Run("first message", func(t *testing.T) {
		conn, _, err := dialWS(t, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.WriteJSON(webAuthMessage{Type: "auth", Token: testAPIKey}); err != nil {
			t.Fatal(err)
		}
		if typ, err := readType(t, conn); err != nil || typ != "scooter_list" {
			t.Fatalf("got %q, %v; want scooter_list", typ, err)
		}
	})

	t.Run("header", func(t *testing.T) {
		conn, _, err := dialWS(t, url, http.Header{"X-API-Key": {testAPIKey}})
		if err != nil {
			t.Fatal(err)
		}
		if typ, err := readType(t, conn); err != nil || typ != "scooter_list" {
			t.Fatalf("got %q, %v; want scooter_list", typ, err)
		}
	})

	t.Run("bad header rejected before upgrade", func(t *testing.T) {
		_, resp, err := dialWS(t, url, http.Header{"X-API-Key": {"wrong"}})
		if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("want 401, got resp=%v err=%v", resp, err)
		}
	})

	t.Run("bad token closes", func(t *testing.T) {
		conn, _, err := dialWS(t, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		conn.WriteJSON(webAuthMessage{Type: "auth", Token: "wrong"})
		_, err = readType(t, conn)
		if !websocket.IsCloseError(err, websocket.ClosePolicyViolation) {
			t.Fatalf("want policy violation close, got %v", err)
		}
	})

	t.Run("query string key ignored", func(t *testing.T) {
		conn, _, err := dialWS(t, url+"?api_key="+testAPIKey, nil)
		if err != nil {
			t.Fatal(err)
		}
		conn.WriteJSON(map[string]string{"type": "hello"})
		_, err = readType(t, conn)
		if !websocket.IsCloseError(err, websocket.ClosePolicyViolation) {
			t.Fatalf("want policy violation close, got %v", err)
		}
	})

	t.Run("oversized auth frame", func(t *testing.T) {
		conn, _, err := dialWS(t, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		conn.WriteMessage(websocket.TextMessage, make([]byte, preAuthReadLimit+1))
		_, err = readType(t, conn)
		if err == nil {
			t.Fatal("want connection closed")
		}
	})
}

func TestScooterWebSocketOversizedAuthFrame(t *testing.T) {
	h := NewWebSocketHandler(auth.NewAuthenticator(&models.Config{}), storage.NewConnectionManager(0),
		storage.NewResponseStore(time.Minute), storage.NewStateStore(""), storage.NewEventStore(10, ""),
		nil, time.Minute, 0, 0)
	srv := httptest.NewServer(http.HandlerFunc(h.HandleConnection))
	t.Cleanup(srv.Close)

	conn, _, err := dialWS(t, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	conn.WriteMessage(websocket.TextMessage, make([]byte, preAuthReadLimit+1))
	_, _, err = conn.ReadMessage()
	if !websocket.IsCloseError(err, websocket.CloseMessageTooBig) {
		t.Fatalf("want message-too-big close, got %v", err)
	}
}
