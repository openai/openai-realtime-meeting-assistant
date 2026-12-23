package main

import (
	"crypto/rand"
	"encoding/json"
	"flag"
	"maps"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/logging"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
)

const maxSignalBytes = 1 << 20

var (
	addr = flag.String("addr", ":3000", "http service address")
	// Use Gorilla's default same-host check for browser requests.
	upgrader websocket.Upgrader

	// lock for peerConnections and trackLocals
	listLock        sync.RWMutex
	peerConnections []peerConnectionState
	trackLocals     map[string]*webrtc.TrackLocalStaticRTP

	log = logging.NewDefaultLoggerFactory().NewLogger("openai-realtime-meeting-assistant")

	kanbanApp *kanbanBoardApp
	roomMixer *audioMixer
)

type websocketMessage struct {
	Event string `json:"event"`
	Data  string `json:"data"`
}

type peerConnectionState struct {
	peerConnection *webrtc.PeerConnection
	websocket      *threadSafeWriter
	offers         chan struct{}
	streamID       string
}

// Coalesce changes while another offer is pending. Always reconcile against
// the current track list after the client answers.
func (p peerConnectionState) requestOffer() {
	select {
	case p.offers <- struct{}{}:
	default:
	}
}

func roomHandler(indexHTML []byte, stunURLs []string) http.Handler {
	iceServers := []browserICEServer{}
	if len(stunURLs) > 0 {
		iceServers = append(iceServers, browserICEServer{URLs: stunURLs})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ice-servers", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if err := json.NewEncoder(w).Encode(iceServers); err != nil {
			log.Errorf("Failed to serve browser ICE configuration: %v", err)
		}
	})
	mux.HandleFunc("GET /websocket", websocketHandler)
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		if _, err := w.Write(indexHTML); err != nil {
			log.Errorf("Failed to serve index: %v", err)
		}
	})
	return mux
}

func main() {
	// Parse the flags passed to program
	flag.Parse()

	stunURLs, err := browserSTUNURLs(os.Getenv("BROWSER_STUN_URLS"))
	if err != nil {
		log.Errorf("%v", err)
		os.Exit(1)
	}

	// Init other state
	trackLocals = map[string]*webrtc.TrackLocalStaticRTP{}
	roomMixer = newAudioMixer()
	defer roomMixer.close()
	kanbanApp = newKanbanBoardApp()
	defer kanbanApp.Close()
	if err := kanbanApp.JoinConferenceRoom(roomMixer); err != nil {
		log.Errorf("Kanban Realtime peer disabled: %v", err)
	}

	// Read index.html from disk into memory, serve whenever anyone requests /
	indexHTML, err := os.ReadFile("index.html")
	if err != nil {
		panic(err)
	}

	// Request a keyframe every 3 seconds.
	go func() {
		for range time.NewTicker(time.Second * 3).C {
			dispatchKeyFrame()
		}
	}()

	// start HTTP server
	server := &http.Server{
		Addr:              *addr,
		Handler:           roomHandler(indexHTML, stunURLs),
		ReadHeaderTimeout: 5 * time.Second,
	}
	if err := server.ListenAndServe(); err != nil {
		log.Errorf("Failed to start http server: %v", err)
	}
}

func newPeerConnection() (*webrtc.PeerConnection, error) {
	settingEngine := webrtc.SettingEngine{}
	if nat1To1IP := os.Getenv("PION_NAT1TO1_IP"); nat1To1IP != "" {
		if err := settingEngine.SetICEAddressRewriteRules(webrtc.ICEAddressRewriteRule{
			External:        []string{nat1To1IP},
			AsCandidateType: webrtc.ICECandidateTypeHost,
			Mode:            webrtc.ICEAddressRewriteReplace,
		}); err != nil {
			return nil, err
		}
	}

	return webrtc.NewAPI(webrtc.WithSettingEngine(settingEngine)).NewPeerConnection(webrtc.Configuration{})
}

// Add to list of tracks and fire renegotiation for all PeerConnections.
func addTrack(t *webrtc.TrackRemote, streamID string) *webrtc.TrackLocalStaticRTP {
	listLock.Lock()
	defer func() {
		listLock.Unlock()
		signalPeerConnections()
	}()

	// Scope outgoing identifiers to the connection. Different clients can
	// advertise identical track and stream identifiers.
	trackLocal, err := webrtc.NewTrackLocalStaticRTP(t.Codec().RTPCodecCapability, streamID+"-"+t.Kind().String(), streamID)
	if err != nil {
		panic(err)
	}

	trackLocals[trackLocal.ID()] = trackLocal

	return trackLocal
}

// Remove from list of tracks and fire renegotiation for all PeerConnections.
func removeTrack(t *webrtc.TrackLocalStaticRTP) {
	listLock.Lock()
	defer func() {
		listLock.Unlock()
		signalPeerConnections()
	}()

	if trackLocals[t.ID()] == t {
		delete(trackLocals, t.ID())
	}
}

// signalPeerConnections updates each PeerConnection so that it is getting all the expected media tracks.
func signalPeerConnections() {
	listLock.RLock()
	defer listLock.RUnlock()
	for _, peer := range peerConnections {
		peer.requestOffer()
	}
}

// Only the peer's own worker writes offers. Never wait on a socket or Pion
// while holding the room lock.
func (p peerConnectionState) syncTracks() error {
	pc := p.peerConnection
	if pc.SignalingState() != webrtc.SignalingStateStable {
		return nil
	}

	listLock.RLock()
	wanted := maps.Clone(trackLocals)
	listLock.RUnlock()
	for id, track := range wanted {
		if track.StreamID() == p.streamID {
			delete(wanted, id)
		}
	}

	changed := pc.LocalDescription() == nil
	for _, sender := range pc.GetSenders() {
		track := sender.Track()
		if track == nil {
			continue
		}
		if wanted[track.ID()] == track {
			delete(wanted, track.ID())
			continue
		}
		if err := pc.RemoveTrack(sender); err != nil {
			return err
		}
		changed = true
	}
	for _, track := range wanted {
		sender, err := pc.AddTrack(track)
		if err != nil {
			return err
		}
		go drainRTCP(sender)
		changed = true
	}
	if !changed {
		return nil
	}

	offer, err := pc.CreateOffer(nil)
	if err != nil {
		return err
	}
	data, err := json.Marshal(offer)
	if err != nil {
		return err
	}

	// SetLocalDescription starts trickle ICE. Send the offer before allowing
	// candidate callbacks to write to the socket.
	p.websocket.Lock()
	defer p.websocket.Unlock()
	if err := pc.SetLocalDescription(offer); err != nil {
		return err
	}
	return p.websocket.writeJSONLocked(websocketMessage{Event: "offer", Data: string(data)})
}

// Ask each video source to send a fresh keyframe.
func dispatchKeyFrame() {
	listLock.RLock()
	peers := slices.Clone(peerConnections)
	listLock.RUnlock()
	for _, peer := range peers {
		for _, receiver := range peer.peerConnection.GetReceivers() {
			track := receiver.Track()
			if track == nil || track.Kind() != webrtc.RTPCodecTypeVideo {
				continue
			}
			_ = peer.peerConnection.WriteRTCP([]rtcp.Packet{
				&rtcp.PictureLossIndication{MediaSSRC: uint32(track.SSRC())},
			})
		}
	}
}

// Handle incoming websockets.
func websocketHandler(w http.ResponseWriter, r *http.Request) {
	// Upgrade HTTP request to Websocket
	unsafeConn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Errorf("Failed to upgrade HTTP to Websocket: %v", err)

		return
	}

	c := &threadSafeWriter{Conn: unsafeConn}
	c.SetReadLimit(maxSignalBytes)
	defer func() { _ = c.Close() }()
	if err := c.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return
	}

	// Create new PeerConnection
	peerConnection, err := newPeerConnection()
	if err != nil {
		log.Errorf("Failed to create a PeerConnection: %v", err)

		return
	}

	// When this frame returns close the PeerConnection
	defer func() { _ = peerConnection.Close() }()

	// Accept one audio and one video track incoming
	for _, typ := range []webrtc.RTPCodecType{webrtc.RTPCodecTypeVideo, webrtc.RTPCodecTypeAudio} {
		if _, err := peerConnection.AddTransceiverFromKind(typ, webrtc.RTPTransceiverInit{
			Direction: webrtc.RTPTransceiverDirectionRecvonly,
		}); err != nil {
			log.Errorf("Failed to add transceiver: %v", err)

			return
		}
	}

	peer := peerConnectionState{
		peerConnection: peerConnection,
		websocket:      c,
		offers:         make(chan struct{}, 1),
		streamID:       rand.Text(),
	}
	// Register with the writer locked so newer broadcasts cannot arrive
	// before the initial board and then be overwritten by a stale snapshot.
	c.Lock()
	listLock.Lock()
	peerConnections = append(peerConnections, peer)
	listLock.Unlock()
	defer func() {
		listLock.Lock()
		peerConnections = slices.DeleteFunc(peerConnections, func(other peerConnectionState) bool {
			return other.peerConnection == peerConnection
		})
		listLock.Unlock()
	}()

	err = sendKanbanEventLocked(c, "board", kanbanApp.snapshotState())
	if err == nil {
		err = sendKanbanEventLocked(c, "status", kanbanApp.assistantStatus())
	}
	c.Unlock()
	if err != nil {
		log.Errorf("Failed to initialize board: %v", err)
		return
	}

	leave := kanbanApp.participantJoined()
	defer leave()

	// Trickle ICE. Emit server candidate to client
	peerConnection.OnICECandidate(func(i *webrtc.ICECandidate) {
		if i == nil {
			return
		}
		// If you are serializing a candidate make sure to use ToJSON
		// Using Marshal will result in errors around `sdpMid`
		candidateString, err := json.Marshal(i.ToJSON())
		if err != nil {
			log.Errorf("Failed to marshal candidate to json: %v", err)

			return
		}

		if writeErr := c.WriteJSON(&websocketMessage{
			Event: "candidate",
			Data:  string(candidateString),
		}); writeErr != nil {
			log.Errorf("Failed to write JSON: %v", writeErr)
		}
	})

	peerConnection.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		if state == webrtc.PeerConnectionStateFailed {
			_ = c.Close()
		}
	})

	peerConnection.OnTrack(func(t *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		// Create a track to fan out our incoming media to all browser peers.
		trackLocal := addTrack(t, peer.streamID)
		defer removeTrack(trackLocal)

		audioDecoder, audioChannels, err := newRoomAudioDecoder(t)
		if err != nil {
			log.Errorf("Failed to create audio decoder for track=%s: %v", trackLocal.ID(), err)
		}
		audioTrackKey := trackLocal.ID()
		if audioDecoder != nil {
			defer roomMixer.removeTrack(audioTrackKey)
		}
		audioDecodeBuffer := make([]int16, roomAudioDecodeBufferSize(audioChannels))

		for {
			packet, _, err := t.ReadRTP()
			if err != nil {
				return
			}

			if audioDecoder != nil {
				pcm, decodeErr := decodeOpusToRoomPCM(audioDecoder, audioDecodeBuffer, audioChannels, packet.Payload)
				if decodeErr != nil {
					log.Errorf("Failed to decode room audio for track=%s: %v", trackLocal.ID(), decodeErr)
				} else {
					roomMixer.submit(audioTrackKey, pcm)
				}
			}

			packet.Extension = false
			packet.Extensions = nil

			// A departing subscriber can fail a write after other subscribers
			// received the packet. Only stop forwarding when the publisher exits.
			_ = trackLocal.WriteRTP(packet)
		}
	})

	peerConnection.OnICEConnectionStateChange(func(is webrtc.ICEConnectionState) {
		log.Infof("ICE connection state changed: %s", is)
	})

	// Serialize local offers with the entire application of remote answers.
	var negotiation sync.Mutex
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case <-done:
				return
			case <-peer.offers:
				negotiation.Lock()
				signalErr := peer.syncTracks()
				negotiation.Unlock()
				if signalErr != nil {
					log.Errorf("Failed to signal peer: %v", signalErr)
					_ = c.Close()
					return
				}
			}
		}
	}()
	peer.requestOffer()

	for {
		var message websocketMessage
		messageType, raw, err := c.ReadMessage()
		if err != nil || messageType != websocket.TextMessage || json.Unmarshal(raw, &message) != nil {
			return
		}

		switch message.Event {
		case "candidate":
			candidate := webrtc.ICECandidateInit{}
			if err := json.Unmarshal([]byte(message.Data), &candidate); err != nil {
				log.Errorf("Failed to unmarshal json to candidate: %v", err)

				return
			}

			if err := peerConnection.AddICECandidate(candidate); err != nil {
				log.Errorf("Failed to add ICE candidate: %v", err)

				return
			}
		case "answer":
			answer := webrtc.SessionDescription{}
			if err := json.Unmarshal([]byte(message.Data), &answer); err != nil {
				log.Errorf("Failed to unmarshal json to answer: %v", err)

				return
			}

			if answer.Type != webrtc.SDPTypeAnswer {
				return
			}
			negotiation.Lock()
			err := peerConnection.SetRemoteDescription(answer)
			negotiation.Unlock()
			if err != nil {
				log.Errorf("Failed to set remote description: %v", err)

				return
			}
			if err := c.SetReadDeadline(time.Time{}); err != nil {
				return
			}
			peer.requestOffer()
		default:
			return
		}
	}
}

// Helper to make Gorilla Websockets threadsafe.
type threadSafeWriter struct {
	*websocket.Conn
	sync.Mutex
}

func (t *threadSafeWriter) WriteJSON(v any) error {
	t.Lock()
	defer t.Unlock()

	return t.writeJSONLocked(v)
}

func (t *threadSafeWriter) writeJSONLocked(v any) error {
	if err := t.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	return t.Conn.WriteJSON(v)
}
