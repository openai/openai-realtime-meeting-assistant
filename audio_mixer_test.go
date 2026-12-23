package main

import (
	"slices"
	"testing"
	"time"
)

func TestRoomAudio(t *testing.T) {
	encoder, err := newOpusEncoder(roomAudioSampleRate, 1)
	if err != nil {
		t.Fatal(err)
	}
	decoder, err := newOpusDecoder(roomAudioSampleRate, 1)
	if err != nil {
		t.Fatal(err)
	}
	frame := make([]int16, roomAudioMixFrameSize/2)
	for i := range frame {
		frame[i] = int16(i * 7)
	}
	packet, err := encoder.Encode(frame)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]int16, roomAudioDecodeBufferSize(1))
	// A subslice can have spare capacity owned by another caller.
	if _, err := decoder.Decode(packet, buf[:1]); err == nil {
		t.Fatal("accepted an undersized decode destination")
	}
	decoded, err := decodeOpusToRoomPCM(decoder, buf, 1, packet)
	if err != nil {
		t.Fatal(err)
	}
	if len(decoded) != roomAudioMixFrameSize {
		t.Fatalf("decoded %d samples", len(decoded))
	}
	for i := range frame {
		if decoded[2*i] != decoded[2*i+1] || decoded[2*i] != buf[i] {
			t.Fatalf("mono sample %d not duplicated", i)
		}
	}
	other := make([]int16, len(decoded))
	for i, v := range decoded {
		other[i] = -v
	}
	sources := map[string]*audioSource{"first": {decoded}, "second": {other}, "partial": {[]int16{100}}}
	mixed := mixAudioFrame(sources)
	if !slices.Equal(mixed, make([]int16, roomAudioMixFrameSize)) || len(sources["partial"].buffer) != 1 {
		t.Fatal("expected opposite samples to cancel and partial frame to remain buffered")
	}
	if mixAudioFrame(sources) != nil {
		t.Fatal("replayed consumed audio")
	}
}

func TestRemoveTrackWhenQueueFull(t *testing.T) {
	m := &audioMixer{input: make(chan audioInput, 1), stop: make(chan struct{})}
	defer close(m.stop)
	m.submit("participant", []int16{42})
	done := make(chan struct{})
	go func() {
		m.removeTrack("participant")
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("removal was lost despite a full queue")
	case <-time.After(10 * time.Millisecond):
	}
	<-m.input
	select {
	case event := <-m.input:
		if !event.remove || event.trackKey != "participant" {
			t.Fatalf("unexpected event %+v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("did not queue removal")
	}
}
