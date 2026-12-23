package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
)

func TestBoardOperations(t *testing.T) {
	app := newKanbanBoardApp()
	apply := func(name, args string) {
		t.Helper()
		result, changed, err := app.applyToolCall(kanbanRealtimeOutputItem{Name: name, Arguments: args})
		if err != nil || result["ok"] != true || !changed {
			t.Fatalf("%s: %v, %v", name, result, err)
		}
	}
	apply("create_ticket", `{"title":" Test ticket ","tags":["go","go"]}`)
	apply("move_ticket", `{"card_id":"kanban-card-001","status":"Blocked"}`)
	apply("add_tags", `{"card_id":"kanban-card-001","tags":["go"," api "]}`)
	apply("update_ticket", `{"card_id":"kanban-card-001","notes":"Waiting on review"}`)
	snapshot := app.snapshotState()
	card := snapshot.Cards[len(snapshot.Cards)-1]
	if card.Title != "Test ticket" || card.Notes != "Waiting on review" || card.Status != kanbanStatusBlocked ||
		!slices.Equal(card.Tags, []string{"go", "api"}) {
		t.Fatalf("unexpected card %+v", card)
	}
	card.Tags[0] = "external change"
	before := app.snapshotState()
	if before.Cards[len(before.Cards)-1].Tags[0] != "go" {
		t.Fatal("mutating a snapshot changed the board")
	}
	for _, call := range []kanbanRealtimeOutputItem{
		{Name: "move_ticket", Arguments: `{"card_id":"kanban-card-001","status":"invalid"}`},
		{Name: "delete_ticket", Arguments: `{"card_id":"absent"}`},
		{Name: "create_ticket", Arguments: `{"title":" "}`},
		{Name: "update_ticket", Arguments: "{"},
	} {
		if _, changed, err := app.applyToolCall(call); err == nil || changed {
			t.Fatalf("accepted invalid call %+v", call)
		}
	}
	if !reflect.DeepEqual(before, app.snapshotState()) {
		t.Fatal("invalid operation mutated the board")
	}
	apply("delete_ticket", `{"card_id":"kanban-card-001"}`)
	if !reflect.DeepEqual(app.snapshotState().Cards, initialKanbanBoardCards) {
		t.Fatal("deleting the new ticket did not restore the board")
	}
}

func TestRealtimeCallRedactsResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "confidential upstream detail", http.StatusUnauthorized)
	}))
	defer server.Close()
	app := newKanbanBoardApp()
	app.callsURL = server.URL
	_, err := app.createRealtimeCall("fake", defaultRealtimeModel, "offer")
	if err == nil || strings.Contains(err.Error(), "confidential") || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected status without response body, got %v", err)
	}
}

// A local Pion peer replaces the external service. Exercise the actual multipart
// call, SDP exchange, data channel, tool result and refreshed session context.
func TestRealtimeSession(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "local-test")
	t.Setenv("OPENAI_REALTIME_MODEL", defaultRealtimeModel)
	t.Setenv("PION_NAT1TO1_IP", "")
	remote, err := newPeerConnection()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = remote.Close() }()
	audio := make(chan bool, 1)
	remote.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		packet, _, err := track.ReadRTP()
		audio <- err == nil && track.Codec().MimeType == webrtc.MimeTypeOpus && len(packet.Payload) > 0
	})
	events := make(chan string, 8)
	channels := make(chan *webrtc.DataChannel, 1)
	remote.OnDataChannel(func(dc *webrtc.DataChannel) {
		dc.OnMessage(func(msg webrtc.DataChannelMessage) { events <- string(msg.Data) })
		channels <- dc
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer local-test" {
			t.Error("unexpected Realtime call")
		}
		var session struct {
			Model string `json:"model"`
		}
		if err := json.Unmarshal([]byte(r.FormValue("session")), &session); err != nil || session.Model != defaultRealtimeModel {
			t.Errorf("invalid session: %v", err)
		}
		answer, err := answerRealtimeOffer(remote, r.FormValue("sdp"))
		if err != nil {
			t.Errorf("answer offer: %v", err)
			http.Error(w, "invalid offer", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(answer))
	}))
	defer server.Close()
	app := newKanbanBoardApp()
	app.callsURL = server.URL
	defer func() { _ = app.Close() }()
	if err := app.JoinConferenceRoom(); err != nil {
		t.Fatal(err)
	}
	read := func(want string) string {
		t.Helper()
		select {
		case raw := <-events:
			var event kanbanRealtimeEvent
			if err := json.Unmarshal([]byte(raw), &event); err != nil || event.Type != want {
				t.Fatalf("expected %s, got %s", want, event.Type)
			}
			return raw
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for %s", want)
			return ""
		}
	}
	read("session.update")
	if err := app.WriteMixedPCM(make([]int16, roomAudioMixFrameSize*3)); err != nil {
		t.Fatal(err)
	}
	select {
	case valid := <-audio:
		if !valid {
			t.Fatal("expected Opus audio")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not receive audio")
	}
	channel := <-channels
	if channel.Label() != realtimeEventChannelLabel {
		t.Fatal("unexpected channel")
	}
	for _, msg := range []string{
		`{"type":"response.function_call_arguments.done","call_id":"call1","arguments":"{}"}`,
		`{"type":"response.output_item.done","item":{"type":"function_call","call_id":"call1","name":"create_ticket","arguments":"{\"title\":\"Deploy staging\"}"}}`,
		`{"type":"response.done","response":{"output":[{"type":"function_call","call_id":"call1","name":"create_ticket","arguments":"{\"title\":\"Deploy staging\"}"}]}}`,
		`{"type":"response.function_call_arguments.done","call_id":"call2","name":"do_nothing","arguments":"{}"}`,
	} {
		if err := channel.SendText(msg); err != nil {
			t.Fatal(err)
		}
	}
	output := read("conversation.item.create")
	if !strings.Contains(output, "Deploy staging") || !strings.Contains(output, "call1") {
		t.Fatal("missing function result")
	}
	if !strings.Contains(read("session.update"), "Deploy staging") {
		t.Fatal("current board missing from refreshed instructions")
	}
	// Wait for the next ordered call so the duplicate had to be processed.
	if !strings.Contains(read("conversation.item.create"), "call2") {
		t.Fatal("duplicate function output")
	}
	if len(app.snapshotState().Cards) != len(initialKanbanBoardCards)+1 {
		t.Fatal("call was not applied exactly once")
	}
}

func answerRealtimeOffer(pc *webrtc.PeerConnection, offer string) (string, error) {
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		return "", err
	}
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		return "", err
	}
	done := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(answer); err != nil {
		return "", err
	}
	select {
	case <-done:
		return pc.LocalDescription().SDP, nil
	case <-time.After(5 * time.Second):
		return "", http.ErrHandlerTimeout
	}
}
