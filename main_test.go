package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestRoomPage(t *testing.T) {
	handler := roomHandler([]byte("room"), nil)
	var requests sync.WaitGroup
	for range 16 {
		requests.Add(1)
		go func() {
			defer requests.Done()
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
			if rec.Code != http.StatusOK || rec.Body.String() != "room" || rec.Header().Get("X-Frame-Options") != "DENY" {
				t.Errorf("unexpected response: %v", rec)
			}
		}()
	}
	requests.Wait()
}

func TestRoomSignaling(t *testing.T) {
	t.Setenv("PION_NAT1TO1_IP", "")
	kanbanApp = newKanbanBoardApp()
	server := httptest.NewServer(roomHandler(nil, nil))
	defer server.Close()
	url := "ws" + strings.TrimPrefix(server.URL, "http") + "/websocket"

	conn, resp, err := websocket.DefaultDialer.Dial(url, http.Header{"Origin": {"https://another.example"}})
	if err == nil {
		_ = conn.Close()
		t.Fatal("cross-origin handshake succeeded")
	}
	if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected HTTP 403, got %v (%v)", resp, err)
	}
	_ = resp.Body.Close()

	for name, payload := range map[string]string{
		"binary":           `{"event":"candidate","data":"{}"}`,
		"null":             "null",
		"invalid":          "{",
		"missing data":     `{"event":"answer"}`,
		"unexpected offer": `{"event":"answer","data":"{\"type\":\"offer\"}"}`,
		"oversized":        strings.Repeat("x", maxSignalBytes+1),
	} {
		t.Run(name, func(t *testing.T) {
			c, _, err := websocket.DefaultDialer.Dial(url, http.Header{"Origin": {server.URL}})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			if err := c.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
				t.Fatal(err)
			}

			for _, want := range []string{"board", "status", "offer"} {
				var msg websocketMessage
				if err := c.ReadJSON(&msg); err != nil {
					t.Fatal(err)
				}
				if msg.Event == "kanban" {
					var event struct {
						Event string `json:"event"`
					}
					if err := json.Unmarshal([]byte(msg.Data), &event); err != nil {
						t.Fatal(err)
					}
					msg.Event = event.Event
				}
				if msg.Event != want {
					t.Fatalf("got %q, want %q", msg.Event, want)
				}
			}
			kind := websocket.TextMessage
			if name == "binary" {
				kind = websocket.BinaryMessage
			}
			if err := c.WriteMessage(kind, []byte(payload)); err != nil && name != "oversized" {
				t.Fatal(err)
			}
			for {
				_, _, err := c.ReadMessage()
				if err == nil {
					continue // trickle candidates may already be in flight
				}
				var closeErr *websocket.CloseError
				if !errors.As(err, &closeErr) {
					t.Fatalf("expected WebSocket close, got %v", err)
				}
				if name == "oversized" && closeErr.Code != websocket.CloseMessageTooBig {
					t.Fatalf("expected message-too-big close, got %v", err)
				}
				break
			}
		})
	}
}
