package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
)

const (
	realtimeCallsURL          = "https://api.openai.com/v1/realtime/calls"
	defaultRealtimeModel      = "gpt-realtime-2.1"
	defaultReasoningEffort    = "low"
	realtimeEventChannelLabel = "oai-events"
	realtimeInputTrackID      = "kanban-realtime:mixed-audio"
	realtimeInputStreamID     = "kanban-realtime-input"
	realtimeMixedAudioSinkKey = "kanban-realtime"
)

type kanbanStatus string

const (
	kanbanStatusBacklog    kanbanStatus = "Backlog"
	kanbanStatusInProgress kanbanStatus = "In Progress"
	kanbanStatusBlocked    kanbanStatus = "Blocked"
	kanbanStatusDone       kanbanStatus = "Done"
)

var kanbanStatuses = []kanbanStatus{
	kanbanStatusBacklog,
	kanbanStatusInProgress,
	kanbanStatusBlocked,
	kanbanStatusDone,
}

type kanbanCard struct {
	ID     string       `json:"id"`
	Status kanbanStatus `json:"status"`
	Title  string       `json:"title"`
	Notes  string       `json:"notes"`
	Tags   []string     `json:"tags"`
}

type kanbanBoardState struct {
	Cards     []kanbanCard `json:"cards"`
	UpdatedAt string       `json:"updatedAt,omitempty"`
}

type kanbanRealtimeEvent struct {
	Type      string `json:"type,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	CallID    string `json:"call_id,omitempty"`
	Error     *struct {
		Code    string `json:"code,omitempty"`
		Message string `json:"message,omitempty"`
	} `json:"error,omitempty"`
	Item     *kanbanRealtimeOutputItem `json:"item,omitempty"`
	Response *struct {
		Output []kanbanRealtimeOutputItem `json:"output,omitempty"`
	} `json:"response,omitempty"`
}

type kanbanRealtimeOutputItem struct {
	Type      string `json:"type,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	CallID    string `json:"call_id,omitempty"`
}

type kanbanBoardApp struct {
	mu               sync.Mutex
	cards            []kanbanCard
	nextCreatedIndex int
	updatedAt        time.Time

	callsURL     string
	cancel       context.CancelFunc
	done         chan struct{}
	voiceStatus  string
	participants int
	occupied     chan struct{}
}

// Media, tool call IDs and callbacks belong to one session. The board outlives it.
type realtimeSession struct {
	*kanbanBoardApp
	handledCalls map[string]struct{}
	events       *webrtc.DataChannel
	inputTrack   *webrtc.TrackLocalStaticSample
	inputEnc     *opusEncoder
}

var initialKanbanBoardCards = []kanbanCard{
	{
		ID:     "card-002",
		Status: kanbanStatusBacklog,
		Title:  "Add RTP Retransmission Buffer",
		Notes:  "Keep recent RTP packets available for NACK-driven retransmission without unbounded memory growth.",
		Tags:   []string{"webrtc", "rtp", "nack"},
	},
	{
		ID:     "card-003",
		Status: kanbanStatusBacklog,
		Title:  "Implement ICE Restart Handling",
		Notes:  "Support renegotiation paths that refresh ICE credentials and reconnect peers after network changes.",
		Tags:   []string{"webrtc", "ice", "signaling"},
	},
	{
		ID:     "card-004",
		Status: kanbanStatusBacklog,
		Title:  "Harden DTLS/SRTP Cleanup",
		Notes:  "Ensure failed and closed peer connections release transports, tracks, and SRTP state promptly.",
		Tags:   []string{"webrtc", "dtls", "srtp"},
	},
	{
		ID:     "card-005",
		Status: kanbanStatusBacklog,
		Title:  "Add Simulcast Forwarding Controls",
		Notes:  "Choose forwarded RTP layers per subscriber so the server can adapt streams to bandwidth and viewport size.",
		Tags:   []string{"webrtc", "simulcast", "bandwidth"},
	},
	{
		ID:     "card-001",
		Status: kanbanStatusBacklog,
		Title:  "Finish RTP HEVC Packetizer",
		Notes:  "Complete HEVC payload fragmentation, aggregation, and marker-bit handling for outbound RTP streams.",
		Tags:   []string{"webrtc", "rtp", "hevc"},
	},
}

func newKanbanBoardApp() *kanbanBoardApp {
	// Like createTicket, keep tags unique even on customized starting cards.
	cards := make([]kanbanCard, len(initialKanbanBoardCards))
	for i, card := range initialKanbanBoardCards {
		card.Tags = uniqueStrings(card.Tags)
		cards[i] = card
	}
	return &kanbanBoardApp{
		cards:            cards,
		callsURL:         realtimeCallsURL,
		nextCreatedIndex: 1,
		updatedAt:        time.Now().UTC(),
		occupied:         make(chan struct{}),
		voiceStatus:      "Kanban assistant is disabled",
	}
}

func (app *kanbanBoardApp) assistantStatus() string {
	app.mu.Lock()
	defer app.mu.Unlock()
	return app.voiceStatus
}

func (app *kanbanBoardApp) setAssistantStatus(status string) {
	app.mu.Lock()
	app.voiceStatus = status
	app.mu.Unlock()
	broadcastKanbanEvent("status", status)
}

// Close occupied on the first join and replace it on the last leave. This
// lets an expired session sleep without missing a concurrent join.
func (app *kanbanBoardApp) participantJoined() func() {
	app.mu.Lock()
	defer app.mu.Unlock()
	app.participants++
	if app.participants == 1 {
		close(app.occupied)
	}
	return func() {
		app.mu.Lock()
		defer app.mu.Unlock()
		app.participants--
		if app.participants == 0 {
			app.occupied = make(chan struct{})
		}
	}
}

func (app *kanbanBoardApp) JoinConferenceRoom(mixer *audioMixer) error {
	apiKey := strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
	if apiKey == "" {
		return fmt.Errorf("OPENAI_API_KEY is not configured")
	}

	app.mu.Lock()
	defer app.mu.Unlock()
	if app.cancel != nil {
		return errors.New("realtime peer already started")
	}
	ctx, cancel := context.WithCancel(context.Background())
	app.voiceStatus = "Connecting Kanban assistant…"
	app.cancel = cancel
	app.done = make(chan struct{})
	go func() {
		defer close(app.done)
		app.runRealtime(ctx, mixer, apiKey, realtimeModel())
	}()
	return nil
}

func (app *kanbanBoardApp) Close() {
	app.mu.Lock()
	cancel, done := app.cancel, app.done
	app.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

// A single owner tears down each peer before creating its replacement.
// Warm the first session on startup, but never renew an empty room in a loop.
func (app *kanbanBoardApp) runRealtime(ctx context.Context, mixer *audioMixer, apiKey, model string) {
	var backoff time.Duration
	for ctx.Err() == nil {
		started := time.Now()
		err := app.runRealtimeSession(ctx, mixer, apiKey, model)
		if ctx.Err() != nil {
			return
		}
		log.Infof("Realtime session ended: %v", err)
		var status realtimeHTTPError
		if errors.As(err, &status) && status.permanent() {
			log.Errorf("OpenAI Realtime unavailable: %v", err)
			app.setAssistantStatus("OpenAI Realtime unavailable")
			return
		}
		// Renew immediately after a healthy session. Back off on repeated
		// setup failures or peers that close as soon as they connect.
		if time.Since(started) >= time.Minute {
			backoff = 0
		} else {
			backoff = min(max(time.Second, backoff*2), 30*time.Second)
		}
		app.setAssistantStatus("Reconnecting Kanban assistant…")
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		app.mu.Lock()
		occupied := app.occupied
		app.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-occupied:
		}
	}
}

func (app *kanbanBoardApp) runRealtimeSession(parent context.Context, mixer *audioMixer, apiKey, model string) error {
	peerConnection, err := newPeerConnection()
	if err != nil {
		return fmt.Errorf("create Realtime peer connection: %w", err)
	}

	defer func() { _ = peerConnection.Close() }()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	inputTrack, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{
			MimeType:  webrtc.MimeTypeOpus,
			ClockRate: roomAudioSampleRate,
			Channels:  roomAudioChannels,
		},
		realtimeInputTrackID,
		realtimeInputStreamID,
	)
	if err != nil {
		return fmt.Errorf("create Realtime mixed audio input track: %w", err)
	}

	inputEnc, err := newOpusEncoder(roomAudioSampleRate, roomAudioChannels)
	if err != nil {
		return fmt.Errorf("create Realtime mixed audio encoder: %w", err)
	}

	inputSender, err := peerConnection.AddTrack(inputTrack)
	if err != nil {
		return fmt.Errorf("attach Realtime mixed audio input track: %w", err)
	}
	go drainRTCP(inputSender)

	events, err := peerConnection.CreateDataChannel(realtimeEventChannelLabel, nil)
	if err != nil {
		return fmt.Errorf("create Realtime event data channel: %w", err)
	}

	session := &realtimeSession{
		kanbanBoardApp: app,
		events:         events,
		inputTrack:     inputTrack,
		inputEnc:       inputEnc,
		handledCalls:   make(map[string]struct{}),
	}
	opened := make(chan struct{})
	messages := make(chan []byte)
	peerConnection.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		log.Infof("OpenAI Realtime peer state changed: %s", state.String())
		if state == webrtc.PeerConnectionStateFailed || state == webrtc.PeerConnectionStateClosed {
			cancel()
		}
	})
	events.OnClose(cancel)
	events.OnOpen(func() { close(opened) })
	events.OnMessage(func(message webrtc.DataChannelMessage) {
		select {
		case messages <- message.Data:
		case <-ctx.Done():
		}
	})

	setup, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	if err := app.connectRealtimePeer(setup, peerConnection, apiKey, model); err != nil {
		return err
	}
	select {
	case <-setup.Done():
		return setup.Err()
	case <-opened:
		stop()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	log.Infof("OpenAI Realtime event channel opened")
	mixer.setSink(realtimeMixedAudioSinkKey, session)
	defer mixer.removeSink(realtimeMixedAudioSinkKey)
	app.setAssistantStatus("Kanban assistant is listening")

	// Process tool calls in order, never from an old peer's callbacks.
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case raw := <-messages:
			if err := session.handleRealtimeEvent(raw); err != nil {
				return err
			}
		}
	}
}

func (app *kanbanBoardApp) connectRealtimePeer(ctx context.Context, peerConnection *webrtc.PeerConnection, apiKey, model string) error {
	offer, err := peerConnection.CreateOffer(nil)
	if err != nil {
		return fmt.Errorf("create Realtime offer: %w", err)
	}

	gatherComplete := webrtc.GatheringCompletePromise(peerConnection)
	if err := peerConnection.SetLocalDescription(offer); err != nil {
		return fmt.Errorf("set Realtime local description: %w", err)
	}
	select {
	case <-gatherComplete:
	case <-ctx.Done():
		return ctx.Err()
	}

	localDescription := peerConnection.LocalDescription()
	if localDescription == nil || strings.TrimSpace(localDescription.SDP) == "" {
		return fmt.Errorf("the Realtime peer connection did not produce a local description")
	}

	answerSDP, err := app.createRealtimeCall(ctx, apiKey, model, localDescription.SDP)
	if err != nil {
		return err
	}

	if err := peerConnection.SetRemoteDescription(webrtc.SessionDescription{
		Type: webrtc.SDPTypeAnswer,
		SDP:  answerSDP,
	}); err != nil {
		return fmt.Errorf("set Realtime remote description: %w", err)
	}

	return nil
}

func (session *realtimeSession) WriteMixedPCM(roomPCM []int16) error {
	if len(roomPCM) == 0 {
		return nil
	}
	if len(roomPCM)%roomAudioMixFrameSize != 0 {
		return fmt.Errorf("mixed PCM length %d must be a multiple of %d samples", len(roomPCM), roomAudioMixFrameSize)
	}

	for offset := 0; offset < len(roomPCM); offset += roomAudioMixFrameSize {
		frame := roomPCM[offset : offset+roomAudioMixFrameSize]

		opusFrame, err := session.inputEnc.Encode(frame)
		if err != nil {
			return fmt.Errorf("encode mixed room audio: %w", err)
		}

		if err := session.inputTrack.WriteSample(media.Sample{
			Data:     opusFrame,
			Duration: roomAudioMixInterval,
		}); err != nil {
			return fmt.Errorf("write mixed room audio sample: %w", err)
		}
	}

	return nil
}

func drainRTCP(sender *webrtc.RTPSender) {
	buffer := make([]byte, 1500)
	for {
		if _, _, err := sender.Read(buffer); err != nil {
			return
		}
	}
}

type realtimeHTTPError int

func (status realtimeHTTPError) Error() string {
	return fmt.Sprintf("create Realtime session: status=%d", status)
}

func (status realtimeHTTPError) permanent() bool {
	return status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests
}

func (app *kanbanBoardApp) createRealtimeCall(ctx context.Context, apiKey string, model string, offerSDP string) (string, error) {
	contentType, body, err := buildRealtimeCallRequest(offerSDP, app.sessionConfig(model))
	if err != nil {
		return "", err
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, app.callsURL, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("create Realtime request: %w", err)
	}
	request.Header.Set("Authorization", "Bearer "+apiKey)
	request.Header.Set("Content-Type", contentType)

	response, err := (&http.Client{Timeout: 30 * time.Second}).Do(request)
	if err != nil {
		return "", fmt.Errorf("create Realtime session: %w", err)
	}
	defer func() { _ = response.Body.Close() }()

	// A truncated error body must not turn a permanent status into a retry.
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return "", realtimeHTTPError(response.StatusCode)
	}
	answerSDP, err := io.ReadAll(response.Body)
	if err != nil {
		return "", fmt.Errorf("read Realtime answer: %w", err)
	}

	return string(answerSDP), nil
}

func buildRealtimeCallRequest(offerSDP string, session map[string]any) (string, []byte, error) {
	sessionJSON, err := json.Marshal(session)
	if err != nil {
		return "", nil, fmt.Errorf("marshal Realtime session: %w", err)
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("sdp", offerSDP); err != nil {
		return "", nil, fmt.Errorf("write SDP offer: %w", err)
	}
	if err := writer.WriteField("session", string(sessionJSON)); err != nil {
		return "", nil, fmt.Errorf("write session config: %w", err)
	}
	if err := writer.Close(); err != nil {
		return "", nil, fmt.Errorf("finalize multipart request: %w", err)
	}

	return writer.FormDataContentType(), body.Bytes(), nil
}

func (session *realtimeSession) SendEvent(payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal Realtime event: %w", err)
	}

	if session.events.ReadyState() != webrtc.DataChannelStateOpen {
		return fmt.Errorf("the Realtime event channel is unavailable")
	}

	return session.events.SendText(string(raw))
}

func (app *kanbanBoardApp) sessionConfig(model string) map[string]any {
	session := map[string]any{
		"type":              "realtime",
		"model":             model,
		"output_modalities": []string{"text"},
		"audio": map[string]any{
			"input": map[string]any{
				"noise_reduction": map[string]any{
					"type": "near_field",
				},
				"turn_detection": map[string]any{
					"type":                "server_vad",
					"threshold":           0.5,
					"prefix_padding_ms":   300,
					"silence_duration_ms": 200,
					"create_response":     true,
					"interrupt_response":  false,
				},
			},
		},
		"instructions": app.sessionInstructions(),
		"tools":        app.kanbanTools(),
		"tool_choice":  "required",
	}

	if usesAdvancedCommandProfile(model) {
		session["reasoning"] = map[string]any{
			"effort": defaultReasoningEffort,
		}
	}

	return session
}

func (session *realtimeSession) sessionUpdateEvent() map[string]any {
	return map[string]any{
		"type": "session.update",
		// The call already configured the model, audio and tools. Only the
		// instructions change when the board changes.
		"session": map[string]any{
			"type":         "realtime",
			"instructions": session.sessionInstructions(),
		},
	}
}

func realtimeModel() string {
	if model := strings.TrimSpace(os.Getenv("OPENAI_REALTIME_MODEL")); model != "" {
		return model
	}

	return defaultRealtimeModel
}

func usesAdvancedCommandProfile(model string) bool {
	normalizedModel := strings.ToLower(strings.TrimSpace(model))
	return normalizedModel == defaultRealtimeModel || normalizedModel == "gpt-realtime-2"
}

func (app *kanbanBoardApp) sessionInstructions() string {
	return strings.Join([]string{
		"You are a voice-operated Kanban board operator.",
		"Listen to the user and decide whether they want to create a ticket, move a ticket between columns, add tags to a ticket, update a ticket, delete a ticket, or do nothing.",
		"Use the board card ids exactly as provided when operating on existing tickets.",
		"Users may say ticket, card, task, issue, or sticky note; treat those as Kanban cards.",
		"Available columns are Backlog, In Progress, Blocked, and Done.",
		"This is used during standups and meetings. Treat concrete first-person status updates as implicit board operations; do not wait for the user to say create a ticket.",
		"If a user says they shipped, fixed, completed, closed, or finished work, move an existing related ticket to Done if one exists; otherwise create a concise Done ticket.",
		"If a user says they started, began, picked up, or are working on something, move an existing related ticket to In Progress if one exists; otherwise create a concise In Progress ticket.",
		"If a user says they are blocked, waiting on something, dependent on another team, or that work might slip, move or create the related ticket in Blocked and add blocked, dependency, or risk tags as appropriate.",
		"Track meeting context across turns. If a follow-up sentence adds dependency, blocker, or schedule-risk context for the most recently discussed related card, update or move that existing ticket instead of creating a duplicate.",
		"If a speaker gives their name, keep it out of the title and use it only as context for notes or tags when useful.",
		"If a user asks to start, work on, pick up, or begin a ticket, move it to In Progress.",
		"If a user asks to block, mark blocked, or note a dependency for a ticket, move it to Blocked and preserve the blocker details in notes.",
		"If a user asks to ship, finish, complete, close, or mark done, move it to Done.",
		"If a user asks to park, punt, defer, or move something back, move it to Backlog.",
		"Only when the user explicitly asks to clear a ticket's notes, call update_ticket with an empty notes string. Keep the ticket itself.",
		"If a user asks to add a tag, call add_tags; do not replace existing tags.",
		"If one turn contains multiple status updates, call one tool for each board operation.",
		"If the user asks for an operation or gives an implicit status update, call the relevant tool. Prefer tools over text replies.",
		"If the user is only wrapping up, handing off, giving filler, or saying something like That's it from me, call do_nothing with a short reason.",
		"If the user is not asking for a board operation and is not giving a concrete status update, call do_nothing with a short reason.",
		"Do not narrate board operations aloud.",
		fmt.Sprintf("Current Kanban board JSON: %s", app.boardContextJSON()),
	}, " ")
}

func (app *kanbanBoardApp) boardContextJSON() string {
	raw, err := json.Marshal(app.snapshotState().Cards)
	if err != nil {
		return "[]"
	}

	return string(raw)
}

func (app *kanbanBoardApp) kanbanTools() []map[string]any {
	statusProperty := map[string]any{
		"type":        "string",
		"description": "Kanban column for the ticket.",
		"enum":        []string{"Backlog", "In Progress", "Blocked", "Done"},
	}
	tagsProperty := map[string]any{
		"type":        "array",
		"description": "Short labels that capture people, area, state, or risk. Use blocked/dependency/risk tags for blockers when appropriate.",
		"items":       map[string]any{"type": "string"},
	}

	return []map[string]any{
		{
			"type":        "function",
			"name":        "create_ticket",
			"description": "Create a new Kanban ticket/card for explicit requests or implicit meeting status updates such as shipped, started, or blocked work.",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"title":  map[string]any{"type": "string", "description": "Concise title for the work, without speaker prefixes such as Sean:."},
					"notes":  map[string]any{"type": "string", "description": "Useful context from the utterance, including blocker, dependency, or schedule-risk details."},
					"tags":   tagsProperty,
					"status": statusProperty,
				},
				"required":             []string{"title", "notes", "tags"},
				"additionalProperties": false,
			},
		},
		{
			"type":        "function",
			"name":        "move_ticket",
			"description": "Move an existing Kanban ticket/card to another column, including Blocked when work is waiting on a dependency.",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"card_id": map[string]any{"type": "string", "description": "Existing board card id."},
					"status":  statusProperty,
				},
				"required":             []string{"card_id", "status"},
				"additionalProperties": false,
			},
		},
		{
			"type":        "function",
			"name":        "add_tags",
			"description": "Add one or more tags to an existing Kanban ticket/card without removing existing tags.",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"card_id": map[string]any{"type": "string", "description": "Existing board card id."},
					"tags":    tagsProperty,
				},
				"required":             []string{"card_id", "tags"},
				"additionalProperties": false,
			},
		},
		{
			"type":        "function",
			"name":        "update_ticket",
			"description": "Update the title or notes of an existing Kanban ticket/card. Use this to merge follow-up standup details, dependency details, or slip-risk context into the existing notes.",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"card_id": map[string]any{"type": "string", "description": "Existing board card id."},
					"title":   map[string]any{"type": "string", "description": "Replacement title, when the existing title should be made clearer."},
					"notes":   map[string]any{"type": "string", "description": "Omit to keep existing notes. Send an empty string only to clear all notes on explicit request. Otherwise send the full replacement, preserving useful context."},
				},
				"required":             []string{"card_id"},
				"additionalProperties": false,
			},
		},
		{
			"type":        "function",
			"name":        "delete_ticket",
			"description": "Delete an existing Kanban ticket/card.",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"card_id": map[string]any{"type": "string", "description": "Existing board card id."},
				},
				"required":             []string{"card_id"},
				"additionalProperties": false,
			},
		},
		{
			"type":        "function",
			"name":        "do_nothing",
			"description": "Use this when the user is not asking to operate on the Kanban board, is only wrapping up, or says a handoff phrase like That's it from me.",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"reason": map[string]any{"type": "string"},
				},
				"required":             []string{"reason"},
				"additionalProperties": false,
			},
		},
	}
}

func (session *realtimeSession) handleRealtimeEvent(raw []byte) error {
	var event kanbanRealtimeEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		log.Errorf("Failed to parse OpenAI Realtime event: %v", err)
		return nil
	}

	switch event.Type {
	case "error":
		if event.Error != nil {
			if event.Error.Code == "session_expired" {
				return errors.New("realtime session expired")
			}
			log.Errorf("OpenAI Realtime error code=%s", event.Error.Code)
			broadcastKanbanEvent("status", "OpenAI Realtime reported an error")
		}
	case "response.output_item.done":
		if event.Item != nil && event.Item.Type == "function_call" {
			session.handleToolCall(*event.Item)
		}
	case "response.function_call_arguments.done":
		// Older events may omit the name. Let output_item.done or
		// response.done supply the complete call before deduplicating it.
		if strings.TrimSpace(event.Name) == "" {
			return nil
		}
		session.handleToolCall(kanbanRealtimeOutputItem{
			Type:      "function_call",
			Name:      event.Name,
			Arguments: event.Arguments,
			CallID:    event.CallID,
		})
	case "response.done":
		if event.Response == nil {
			return nil
		}
		for _, outputItem := range event.Response.Output {
			if outputItem.Type == "function_call" {
				session.handleToolCall(outputItem)
			}
		}
	}
	return nil
}

func (session *realtimeSession) handleToolCall(outputItem kanbanRealtimeOutputItem) {
	if strings.TrimSpace(outputItem.CallID) == "" {
		log.Errorf("Ignoring Kanban tool call %q without call_id", outputItem.Name)
		return
	}

	if _, ok := session.handledCalls[outputItem.CallID]; ok {
		return
	}
	session.handledCalls[outputItem.CallID] = struct{}{}

	result, changed, err := session.applyToolCall(outputItem)
	if err != nil {
		result = map[string]any{
			"ok":    false,
			"error": err.Error(),
		}
	}

	if err := session.SendEvent(map[string]any{
		"type": "conversation.item.create",
		"item": map[string]any{
			"type":    "function_call_output",
			"call_id": outputItem.CallID,
			"output":  mustMarshalJSON(result),
		},
	}); err != nil {
		log.Errorf("Failed to send Kanban function output: %v", err)
	}

	if !changed {
		return
	}

	broadcastKanbanEvent("board", session.snapshotState())
	if err := session.SendEvent(session.sessionUpdateEvent()); err != nil {
		log.Errorf("Failed to refresh Kanban Realtime session: %v", err)
	}
}

func (app *kanbanBoardApp) applyToolCall(outputItem kanbanRealtimeOutputItem) (map[string]any, bool, error) {
	args := map[string]any{}
	if rawArgs := strings.TrimSpace(outputItem.Arguments); rawArgs != "" {
		if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
			return nil, false, fmt.Errorf("parse %s arguments: %w", outputItem.Name, err)
		}
	}

	switch outputItem.Name {
	case "create_ticket":
		return app.createTicket(args)
	case "move_ticket":
		return app.moveTicket(args)
	case "add_tags":
		return app.addTags(args)
	case "update_ticket":
		return app.updateTicket(args)
	case "delete_ticket":
		return app.deleteTicket(args)
	case "do_nothing":
		reason := asString(args["reason"])
		if reason == "" {
			reason = "No board update requested."
		}
		return map[string]any{
			"ok":     true,
			"reason": reason,
		}, false, nil
	default:
		return nil, false, fmt.Errorf("unsupported function %q", outputItem.Name)
	}
}

func (app *kanbanBoardApp) createTicket(args map[string]any) (map[string]any, bool, error) {
	title := asString(args["title"])
	if title == "" {
		return nil, false, fmt.Errorf("title is required")
	}

	notes := asString(args["notes"])
	tags := uniqueStrings(asStringSlice(args["tags"]))
	status := kanbanStatusBacklog
	if rawStatus, ok := args["status"]; ok {
		parsedStatus, err := parseKanbanStatus(rawStatus)
		if err != nil {
			return nil, false, err
		}
		status = parsedStatus
	}

	app.mu.Lock()
	defer app.mu.Unlock()

	card := kanbanCard{
		ID:     app.createCardIDLocked(),
		Status: status,
		Title:  title,
		Notes:  notes,
		Tags:   tags,
	}
	app.cards = append(app.cards, card)
	app.touchLocked()

	return map[string]any{
		"ok":      true,
		"created": true,
		"card":    cloneKanbanCard(card),
	}, true, nil
}

func (app *kanbanBoardApp) moveTicket(args map[string]any) (map[string]any, bool, error) {
	cardID := asString(args["card_id"])
	if cardID == "" {
		return nil, false, fmt.Errorf("card_id is required")
	}

	status, err := parseKanbanStatus(args["status"])
	if err != nil {
		return nil, false, err
	}

	app.mu.Lock()
	defer app.mu.Unlock()

	card, ok := app.findCardLocked(cardID)
	if !ok {
		return nil, false, fmt.Errorf("unknown card_id: %s", cardID)
	}
	changed := card.Status != status
	if changed {
		card.Status = status
		app.touchLocked()
	}

	return map[string]any{
		"ok":      true,
		"moved":   changed,
		"card_id": cardID,
		"status":  status,
	}, changed, nil
}

func (app *kanbanBoardApp) addTags(args map[string]any) (map[string]any, bool, error) {
	cardID := asString(args["card_id"])
	if cardID == "" {
		return nil, false, fmt.Errorf("card_id is required")
	}

	tags := asStringSlice(args["tags"])

	app.mu.Lock()
	defer app.mu.Unlock()

	card, ok := app.findCardLocked(cardID)
	if !ok {
		return nil, false, fmt.Errorf("unknown card_id: %s", cardID)
	}
	// uniqueStrings keeps the existing tags first, in their original order.
	merged := uniqueStrings(append(card.Tags, tags...))
	changed := len(merged) > len(card.Tags)
	added := []string{}
	if changed {
		added = append(added, merged[len(card.Tags):]...)
		card.Tags = merged
		app.touchLocked()
	}

	return map[string]any{
		"ok":         true,
		"tags_added": changed,
		"card_id":    cardID,
		"tags":       added,
	}, changed, nil
}

func (app *kanbanBoardApp) updateTicket(args map[string]any) (map[string]any, bool, error) {
	cardID := asString(args["card_id"])
	if cardID == "" {
		return nil, false, fmt.Errorf("card_id is required")
	}

	title := asString(args["title"])
	notes := asString(args["notes"])

	app.mu.Lock()
	defer app.mu.Unlock()

	card, ok := app.findCardLocked(cardID)
	if !ok {
		return nil, false, fmt.Errorf("unknown card_id: %s", cardID)
	}
	if title == "" {
		title = card.Title
	}
	// asString also returns "" for omitted, non-string and whitespace-only values.
	// Only a literal empty string requests clearing the notes.
	if notes == "" && args["notes"] != "" {
		notes = card.Notes
	}
	changed := title != card.Title || notes != card.Notes
	if changed {
		card.Title, card.Notes = title, notes
		app.touchLocked()
	}

	return map[string]any{
		"ok":      true,
		"updated": changed,
		"card_id": cardID,
	}, changed, nil
}

func (app *kanbanBoardApp) deleteTicket(args map[string]any) (map[string]any, bool, error) {
	cardID := asString(args["card_id"])
	if cardID == "" {
		return nil, false, fmt.Errorf("card_id is required")
	}

	app.mu.Lock()
	defer app.mu.Unlock()

	index := -1
	for candidateIndex, card := range app.cards {
		if card.ID == cardID {
			index = candidateIndex
			break
		}
	}
	if index == -1 {
		return nil, false, fmt.Errorf("unknown card_id: %s", cardID)
	}
	app.cards = append(app.cards[:index], app.cards[index+1:]...)
	app.touchLocked()

	return map[string]any{
		"ok":      true,
		"deleted": true,
		"card_id": cardID,
	}, true, nil
}

func (app *kanbanBoardApp) snapshotState() kanbanBoardState {
	app.mu.Lock()
	defer app.mu.Unlock()

	state := kanbanBoardState{
		Cards: cloneKanbanCards(app.cards),
	}
	if !app.updatedAt.IsZero() {
		state.UpdatedAt = app.updatedAt.UTC().Format(time.RFC3339Nano)
	}

	return state
}

func (app *kanbanBoardApp) createCardIDLocked() string {
	for {
		cardID := fmt.Sprintf("kanban-card-%03d", app.nextCreatedIndex)
		app.nextCreatedIndex++
		if _, exists := app.findCardLocked(cardID); exists {
			continue
		}
		return cardID
	}
}

func (app *kanbanBoardApp) findCardLocked(cardID string) (*kanbanCard, bool) {
	for index := range app.cards {
		if app.cards[index].ID == cardID {
			return &app.cards[index], true
		}
	}

	return nil, false
}

func (app *kanbanBoardApp) touchLocked() {
	app.updatedAt = time.Now().UTC()
}

func cloneKanbanCards(cards []kanbanCard) []kanbanCard {
	clonedCards := make([]kanbanCard, 0, len(cards))
	for _, card := range cards {
		clonedCards = append(clonedCards, cloneKanbanCard(card))
	}

	return clonedCards
}

func cloneKanbanCard(card kanbanCard) kanbanCard {
	return kanbanCard{
		ID:     card.ID,
		Status: card.Status,
		Title:  card.Title,
		Notes:  card.Notes,
		Tags:   append([]string(nil), card.Tags...),
	}
}

func asString(value any) string {
	candidate, ok := value.(string)
	if !ok {
		return ""
	}

	return strings.TrimSpace(candidate)
}

func asStringSlice(value any) []string {
	rawValues, ok := value.([]any)
	if !ok {
		return nil
	}

	values := make([]string, 0, len(rawValues))
	for _, rawValue := range rawValues {
		if value := asString(rawValue); value != "" {
			values = append(values, value)
		}
	}

	return values
}

func parseKanbanStatus(value any) (kanbanStatus, error) {
	status := kanbanStatus(asString(value))
	for _, candidate := range kanbanStatuses {
		if candidate == status {
			return status, nil
		}
	}

	return "", fmt.Errorf("unknown Kanban status: %v", value)
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		normalizedValue := strings.TrimSpace(value)
		if normalizedValue == "" {
			continue
		}
		if _, ok := seen[normalizedValue]; ok {
			continue
		}
		seen[normalizedValue] = struct{}{}
		result = append(result, normalizedValue)
	}

	return result
}

func mustMarshalJSON(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		return `{"ok":false,"error":"Could not encode function output."}`
	}

	return string(raw)
}

func sendKanbanEventLocked(websocket *threadSafeWriter, event string, data any) error {
	raw, err := json.Marshal(map[string]any{
		"event": event,
		"data":  data,
	})
	if err != nil {
		return err
	}

	return websocket.writeJSONLocked(&websocketMessage{
		Event: "kanban",
		Data:  string(raw),
	})
}

func broadcastKanbanEvent(event string, data any) {
	raw, err := json.Marshal(map[string]any{
		"event": event,
		"data":  data,
	})
	if err != nil {
		log.Errorf("Failed to encode Kanban event: %v", err)
		return
	}

	listLock.RLock()
	websockets := make([]*threadSafeWriter, 0, len(peerConnections))
	for _, state := range peerConnections {
		if state.websocket != nil {
			websockets = append(websockets, state.websocket)
		}
	}
	listLock.RUnlock()

	for _, websocket := range websockets {
		if err := websocket.WriteJSON(&websocketMessage{
			Event: "kanban",
			Data:  string(raw),
		}); err != nil {
			log.Errorf("Failed to send Kanban event: %v", err)
		}
	}
}
