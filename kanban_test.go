package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/webrtc/v4"
)

func TestBoardOperations(t *testing.T) {
	app := newKanbanBoardApp()
	initial := app.snapshotState().Cards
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
	if !reflect.DeepEqual(app.snapshotState().Cards, initial) {
		t.Fatal("deleting the new ticket did not restore the board")
	}
}

func TestUnchangedBoardCommands(t *testing.T) {
	for _, tc := range []struct {
		name, field, args string
	}{
		{"move_ticket", "moved", `{"card_id":"a","status":" Done "}`},
		{"add_tags", "tags_added", `{"card_id":"a","tags":[" go ","go"]}`},
		{"add_tags", "tags_added", `{"card_id":"a","tags":[" "]}`},
	} {
		app := &kanbanBoardApp{cards: []kanbanCard{
			{ID: "a", Status: kanbanStatusDone, Tags: []string{"go"}},
		}}
		before := app.snapshotState()
		result, changed, err := app.applyToolCall(kanbanRealtimeOutputItem{Name: tc.name, Arguments: tc.args})
		if err != nil || result["ok"] != true || result[tc.field] != false || changed {
			t.Errorf("%s %s: result=%v, changed=%v, err=%v", tc.name, tc.args, result, changed, err)
		}
		if tc.name == "add_tags" && !reflect.DeepEqual(result["tags"], []string{}) {
			t.Errorf("expected an empty list of added tags, got %v", result["tags"])
		}
		if !reflect.DeepEqual(before, app.snapshotState()) {
			t.Errorf("%s %s changed the board or timestamp", tc.name, tc.args)
		}
	}
}

func TestAddTagsReportsOnlyNewTags(t *testing.T) {
	app := &kanbanBoardApp{cards: []kanbanCard{{ID: "a", Tags: []string{"go"}}}}
	call := kanbanRealtimeOutputItem{Name: "add_tags", Arguments: `{"card_id":"a","tags":["go"," api ","api","ui"]}`}
	result, changed, err := app.applyToolCall(call)
	if err != nil || !changed || result["tags_added"] != true || !reflect.DeepEqual(result["tags"], []string{"api", "ui"}) {
		t.Fatalf("unexpected tags result %v, changed=%v, err=%v", result, changed, err)
	}
	got := app.snapshotState()
	if got.UpdatedAt == "" || !slices.Equal(got.Cards[0].Tags, []string{"go", "api", "ui"}) {
		t.Fatalf("unexpected board %+v", got)
	}
}

func TestAddTagsWithCustomInitialCards(t *testing.T) {
	original := initialKanbanBoardCards
	defer func() { initialKanbanBoardCards = original }()
	initialKanbanBoardCards = []kanbanCard{
		{ID: "a", Status: kanbanStatusBacklog, Tags: []string{"go", " go ", " "}},
	}
	app := newKanbanBoardApp()
	if tags := app.snapshotState().Cards[0].Tags; !slices.Equal(tags, []string{"go"}) {
		t.Errorf("unexpected initial tags %q", tags)
	}
	call := kanbanRealtimeOutputItem{Name: "add_tags", Arguments: `{"card_id":"a","tags":["go","api"]}`}
	result, changed, err := app.applyToolCall(call)
	if err != nil || !changed || result["tags_added"] != true || !reflect.DeepEqual(result["tags"], []string{"api"}) {
		t.Fatalf("unexpected result %v, changed=%v, err=%v", result, changed, err)
	}
	if tags := app.snapshotState().Cards[0].Tags; !slices.Equal(tags, []string{"go", "api"}) {
		t.Fatalf("unexpected tags %q", tags)
	}
}

func TestUpdateTicketFields(t *testing.T) {
	for _, tc := range []struct {
		name, args, title, notes string
	}{
		{"clear", `{"card_id":"a","notes":""}`, "Original", ""},
		{"clear and rename", `{"card_id":"a","title":" New ","notes":""}`, "New", ""},
		{"rename only", `{"card_id":"a","title":"New"}`, "New", "Keep"},
		{"replace", `{"card_id":"a","notes":" Plan\nnext steps "}`, "Original", "Plan\nnext steps"},
		{"blank title", `{"card_id":"a","title":"","notes":"New"}`, "Original", "New"},
		{"no fields", `{"card_id":"a"}`, "Original", "Keep"},
		{"whitespace", `{"card_id":"a","notes":" \n\t\u2003"}`, "Original", "Keep"},
		{"null", `{"card_id":"a","notes":null}`, "Original", "Keep"},
		{"number", `{"card_id":"a","notes":0}`, "Original", "Keep"},
		{"array", `{"card_id":"a","notes":[]}`, "Original", "Keep"},
		{"object", `{"card_id":"a","notes":{}}`, "Original", "Keep"},
		{"unchanged", `{"card_id":"a","title":"Original","notes":" Keep "}`, "Original", "Keep"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := &kanbanBoardApp{cards: []kanbanCard{
				{ID: "a", Title: "Original", Notes: "Keep", Status: kanbanStatusBacklog},
				{ID: "b", Title: "Other", Notes: "Unrelated"},
			}}
			want := app.snapshotState()
			want.Cards[0].Title, want.Cards[0].Notes = tc.title, tc.notes
			wantChange := tc.title != "Original" || tc.notes != "Keep"
			call := kanbanRealtimeOutputItem{Name: "update_ticket", Arguments: tc.args}
			result, changed, err := app.applyToolCall(call)
			if err != nil || result["ok"] != true || result["updated"] != wantChange || changed != wantChange {
				t.Fatalf("unexpected update result %v, changed=%v, err=%v", result, changed, err)
			}
			got := app.snapshotState()
			if !reflect.DeepEqual(got.Cards, want.Cards) || (got.UpdatedAt != want.UpdatedAt) != wantChange {
				t.Fatalf("unexpected board %+v", got)
			}
			// Repeating the same edit must not trigger a second board broadcast.
			if _, changed, err := app.applyToolCall(call); err != nil || changed || app.snapshotState().UpdatedAt != got.UpdatedAt {
				t.Fatalf("repeated edit changed the board, err=%v", err)
			}
		})
	}
}

func TestRealtimeModelConfig(t *testing.T) {
	app := newKanbanBoardApp()
	for _, tc := range []struct {
		override, model string
		reasoning       bool
	}{
		{"", "gpt-realtime-2.1", true},
		{"  ", "gpt-realtime-2.1", true},
		{"  gpt-realtime-2  ", "gpt-realtime-2", true},
		{"gpt-realtime-1.5", "gpt-realtime-1.5", false},
	} {
		t.Run("override="+tc.override, func(t *testing.T) {
			t.Setenv("OPENAI_REALTIME_MODEL", tc.override)
			config := app.sessionConfig(realtimeModel())
			if config["model"] != tc.model {
				t.Fatalf("got model %v, want %s", config["model"], tc.model)
			}
			reasoning, ok := config["reasoning"].(map[string]any)
			if ok != tc.reasoning || ok && reasoning["effort"] != "low" {
				t.Fatalf("unexpected reasoning config %v", reasoning)
			}
			input := config["audio"].(map[string]any)["input"].(map[string]any)
			if input["transcription"] != nil || input["turn_detection"].(map[string]any)["type"] != "server_vad" {
				t.Fatalf("unexpected input config %v", input)
			}
		})
	}
}

func TestRealtimeCallRedactsResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "confidential upstream detail", http.StatusUnauthorized)
	}))
	defer server.Close()
	app := newKanbanBoardApp()
	app.callsURL = server.URL
	_, err := app.createRealtimeCall(t.Context(), "fake", defaultRealtimeModel, "offer")
	if err == nil || strings.Contains(err.Error(), "confidential") || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected status without response body, got %v", err)
	}
}

func TestRealtimeCallTruncatedBody(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusTooManyRequests, http.StatusOK} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", "100")
				w.WriteHeader(code)
				_, _ = io.WriteString(w, "partial")
			}))
			defer server.Close()
			app := newKanbanBoardApp()
			app.callsURL = server.URL
			_, err := app.createRealtimeCall(t.Context(), "fake", defaultRealtimeModel, "offer")
			if code == http.StatusOK {
				if !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("expected a truncated SDP error, got %v", err)
				}
				return
			}
			var status realtimeHTTPError
			if !errors.As(err, &status) || int(status) != code || status.permanent() != (code == http.StatusUnauthorized) {
				t.Fatalf("lost retry classification for HTTP %d: %v", code, err)
			}
		})
	}
}

// Join as a room participant and check each board broadcast in order.
func watchBoard(t *testing.T, app *kanbanBoardApp) func() {
	t.Helper()
	previous := kanbanApp
	kanbanApp = app
	t.Cleanup(func() { kanbanApp = previous })
	done := make(chan struct{})
	room := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		websocketHandler(w, r)
	}))
	t.Cleanup(room.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(room.URL, "http")+"/websocket", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
		<-done
	})

	return func() {
		t.Helper()
		if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
			t.Fatal(err)
		}
		for {
			var msg websocketMessage
			if err := conn.ReadJSON(&msg); err != nil {
				t.Fatal(err)
			}
			if msg.Event != "kanban" {
				continue
			}
			var event struct {
				Event string          `json:"event"`
				Data  json.RawMessage `json:"data"`
			}
			if err := json.Unmarshal([]byte(msg.Data), &event); err != nil {
				t.Fatal(err)
			}
			if event.Event != "board" {
				continue
			}
			var got kanbanBoardState
			if err := json.Unmarshal(event.Data, &got); err != nil {
				t.Fatal(err)
			}
			if want := app.snapshotState(); !reflect.DeepEqual(got, want) {
				t.Fatalf("unexpected board broadcast %+v, want %+v", got, want)
			}
			return
		}
	}
}

// A local Pion peer replaces the external service. Exercise the actual multipart
// call, SDP exchange, data channel, tool result and refreshed session context.
func TestRealtimeSession(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "local-test")
	t.Setenv("OPENAI_REALTIME_MODEL", "")
	t.Setenv("PION_NAT1TO1_IP", "")
	audio := make(chan bool, 1)
	events := make(chan string, 8)
	channels := make(chan *webrtc.DataChannel, 1)
	var attempts atomic.Int32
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
		attempt := attempts.Add(1)
		switch {
		case attempt == 2:
			// Simulate a temporary upstream failure during renewal.
			http.Error(w, "try later", http.StatusServiceUnavailable)
			return
		case attempt == 3:
			if !strings.Contains(r.FormValue("session"), "Deploy staging") {
				t.Error("replacement offer lost the board")
			}
		case attempt > 3:
			t.Error("unexpected extra peer")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		remote, err := newPeerConnection()
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		t.Cleanup(func() { _ = remote.Close() })
		remote.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
			packet, _, err := track.ReadRTP()
			audio <- err == nil && track.Codec().MimeType == webrtc.MimeTypeOpus && len(packet.Payload) > 0
		})
		remote.OnDataChannel(func(dc *webrtc.DataChannel) {
			dc.OnMessage(func(msg webrtc.DataChannelMessage) { events <- string(msg.Data) })
			dc.OnOpen(func() { channels <- dc })
		})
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
	mixer := newAudioMixer()
	defer mixer.close()
	defer app.Close()
	if err := app.JoinConferenceRoom(mixer); err != nil {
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
	nextChannel := func() *webrtc.DataChannel {
		t.Helper()
		select {
		case channel := <-channels:
			return channel
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for the Realtime channel")
			return nil
		}
	}
	checkAudio := func() {
		t.Helper()
		mixer.submit("test", make([]int16, roomAudioMixFrameSize*3))
		select {
		case valid := <-audio:
			if !valid {
				t.Fatal("expected Opus audio")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("did not receive audio")
		}
	}
	channel := nextChannel()
	checkAudio()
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
	update := read("session.update")
	if !strings.Contains(update, "Deploy staging") || strings.Contains(update, `"model"`) || strings.Contains(update, `"tools"`) {
		t.Fatal("expected only updated instructions with the current board")
	}
	// Wait for the next ordered call so the duplicate had to be processed.
	if !strings.Contains(read("conversation.item.create"), "call2") {
		t.Fatal("duplicate function output")
	}
	if len(app.snapshotState().Cards) != len(initialKanbanBoardCards)+1 {
		t.Fatal("call was not applied exactly once")
	}

	// Clearing a seeded ticket must remove the old notes from the next model context.
	card := initialKanbanBoardCards[0]
	clearNotes := mustMarshalJSON(kanbanRealtimeEvent{
		Type: "response.output_item.done",
		Item: &kanbanRealtimeOutputItem{
			Type: "function_call", CallID: "clear", Name: "update_ticket",
			Arguments: mustMarshalJSON(map[string]string{"card_id": card.ID, "notes": ""}),
		},
	})
	if err := channel.SendText(clearNotes); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(read("conversation.item.create"), "clear") {
		t.Fatal("missing result for the clear request")
	}
	instructions := read("session.update")
	if strings.Contains(instructions, card.Notes) || !strings.Contains(instructions, card.Title) {
		t.Fatal("expected refreshed instructions to retain the card without its old notes")
	}

	// Keep one participant connected across expiry. The expired peer must
	// not process queued calls or receive the replacement's audio.
	checkBoard := watchBoard(t, app)
	checkBoard()
	before := app.snapshotState()
	if err := channel.SendText(`{"type":"error","error":{"code":"session_expired"}}`); err != nil {
		t.Fatal(err)
	}
	_ = channel.SendText(`{"type":"response.function_call_arguments.done","call_id":"late","name":"delete_ticket","arguments":"{\"card_id\":\"card-001\"}"}`)
	replacement := nextChannel()
	if !reflect.DeepEqual(before, app.snapshotState()) {
		t.Fatal("renewal lost or changed the board")
	}
	if replacement == channel || attempts.Load() != 3 {
		t.Fatal("expected a single successful replacement after one retry")
	}
	checkAudio()
	// Tool IDs are scoped to the session. A new peer can reuse call1.
	move := `{"type":"response.function_call_arguments.done","call_id":"call1","name":"move_ticket","arguments":"{\"card_id\":\"kanban-card-001\",\"status\":\"Done\"}"}`
	if err := replacement.SendText(move); err != nil {
		t.Fatal(err)
	}
	read("conversation.item.create")
	read("session.update")
	got := app.snapshotState().Cards
	if len(got) != len(before.Cards) || got[len(got)-1].Status != kanbanStatusDone {
		t.Fatal("new session could not move the existing card")
	}
	checkBoard()
	// Both repeats need replies. The next real change must be the first
	// update on both the Realtime channel and the participant's WebSocket.
	for _, msg := range []string{
		strings.Replace(move, "call1", "repeat", 1),
		mustMarshalJSON(kanbanRealtimeEvent{
			Type: "response.function_call_arguments.done", CallID: "repeat-tags", Name: "add_tags",
			Arguments: mustMarshalJSON(map[string]any{"card_id": card.ID, "tags": card.Tags}),
		}),
		`{"type":"response.function_call_arguments.done","call_id":"next","name":"add_tags","arguments":"{\"card_id\":\"kanban-card-001\",\"tags\":[\"api\"]}"}`,
	} {
		if err := replacement.SendText(msg); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"repeat", "repeat-tags", "next"} {
		raw := read("conversation.item.create")
		var reply kanbanRealtimeEvent
		if json.Unmarshal([]byte(raw), &reply) != nil || reply.Item == nil || reply.Item.CallID != id {
			t.Fatalf("expected reply for %s, got %s", id, raw)
		}
	}
	read("session.update")
	if tags := app.snapshotState().Cards[len(got)-1].Tags; !slices.Equal(tags, []string{"api"}) {
		t.Fatalf("unexpected tags after the real change %q", tags)
	}
	checkBoard()
	app.Close()
	if len(mixer.snapshotSinks()) != 0 {
		t.Fatal("closed peer is still receiving audio")
	}
}

func TestRealtimeShutdownCancelsSetup(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "local-test")
	t.Setenv("PION_NAT1TO1_IP", "")
	requests := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		requests <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
			t.Error("request was not canceled at shutdown")
		}
	}))
	defer server.Close()
	mixer := newAudioMixer()
	defer mixer.close()
	app := newKanbanBoardApp()
	defer app.Close()
	app.callsURL = server.URL
	if err := app.JoinConferenceRoom(mixer); err != nil {
		t.Fatal(err)
	}
	select {
	case <-requests:
	case <-time.After(5 * time.Second):
		t.Fatal("missing initial request")
	}
	app.Close()
	if len(requests) != 0 || len(mixer.snapshotSinks()) != 0 {
		t.Fatal("shutdown restarted the peer or left audio attached")
	}
}

func TestRealtimeRetriesOnlyInOccupiedRoom(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "local-test")
	t.Setenv("PION_NAT1TO1_IP", "")
	first := make(chan struct{})
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			close(first)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	mixer := newAudioMixer()
	defer mixer.close()
	app := newKanbanBoardApp()
	defer app.Close()
	app.callsURL = server.URL
	if err := app.JoinConferenceRoom(mixer); err != nil {
		t.Fatal(err)
	}
	select {
	case <-first:
	case <-time.After(5 * time.Second):
		t.Fatal("missing initial request")
	}
	select {
	case <-app.done:
		t.Fatal("unexpected retry or permanent failure in empty room")
	case <-time.After(1500 * time.Millisecond):
	}
	if requests.Load() != 1 || app.assistantStatus() != "Reconnecting Kanban assistant…" {
		t.Fatal("expected to wait for a participant after the first failure")
	}
	leave := app.participantJoined()
	defer leave()
	select {
	case <-app.done:
	case <-time.After(5 * time.Second):
		t.Fatal("expected the next join to retry, then stop on unauthorized")
	}
	if requests.Load() != 2 || app.assistantStatus() != "OpenAI Realtime unavailable" {
		t.Fatal("expected exactly one retry and a permanent failure")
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
