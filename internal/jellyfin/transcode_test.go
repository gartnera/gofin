package jellyfin

import (
	"strings"
	"testing"

	"github.com/gartnera/gofin/ent"
	"github.com/gartnera/gofin/ent/mediaitem"
	"github.com/gartnera/gofin/internal/probe"
	"github.com/google/uuid"
	"github.com/sj14/jellyfin-go/api"
)

func videoItem(container string, streams ...probe.Stream) *ent.MediaItem {
	return &ent.MediaItem{
		ID:           uuid.New(),
		Kind:         mediaitem.KindMovie,
		Name:         "Test",
		Path:         "/media/Test." + container,
		Container:    container,
		MediaStreams: streams,
	}
}

func vstream(codec string) probe.Stream { return probe.Stream{Type: "Video", Codec: codec} }
func astream(codec string) probe.Stream { return probe.Stream{Type: "Audio", Codec: codec} }

func TestPlanTranscode(t *testing.T) {
	tests := []struct {
		name          string
		it            *ent.MediaItem
		wantNeeded    bool
		wantVideoCopy bool
		wantAudioCopy bool
	}{
		{
			name:          "h264+aac in mp4 is direct play",
			it:            videoItem("mp4", vstream("h264"), astream("aac")),
			wantNeeded:    false,
			wantVideoCopy: true,
			wantAudioCopy: true,
		},
		{
			name:          "eac3 audio needs transcode, video copied",
			it:            videoItem("mp4", vstream("h264"), astream("eac3")),
			wantNeeded:    true,
			wantVideoCopy: true,
			wantAudioCopy: false,
		},
		{
			name:          "hevc video needs transcode, aac copied",
			it:            videoItem("mp4", vstream("hevc"), astream("aac")),
			wantNeeded:    true,
			wantVideoCopy: false,
			wantAudioCopy: true,
		},
		{
			name:          "compatible codecs in mkv is a remux (copy both)",
			it:            videoItem("mkv", vstream("h264"), astream("aac")),
			wantNeeded:    true,
			wantVideoCopy: true,
			wantAudioCopy: true,
		},
		{
			name:          "both incompatible needs full transcode",
			it:            videoItem("mkv", vstream("vc1"), astream("dts")),
			wantNeeded:    true,
			wantVideoCopy: false,
			wantAudioCopy: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			plan := PlanTranscode(tc.it)
			if plan.Needed != tc.wantNeeded {
				t.Errorf("Needed = %v, want %v", plan.Needed, tc.wantNeeded)
			}
			if plan.VideoCopy != tc.wantVideoCopy {
				t.Errorf("VideoCopy = %v, want %v", plan.VideoCopy, tc.wantVideoCopy)
			}
			if plan.AudioCopy != tc.wantAudioCopy {
				t.Errorf("AudioCopy = %v, want %v", plan.AudioCopy, tc.wantAudioCopy)
			}
		})
	}
}

func TestPlanTranscodeNoStreamsLeavesDirectPlay(t *testing.T) {
	// A file probed without streams (e.g. ffprobe absent) shouldn't be guessed at.
	if NeedsTranscode(videoItem("mkv")) {
		t.Error("item with no streams should not be flagged for transcode")
	}
}

func TestPlanTranscodeAudioItem(t *testing.T) {
	flac := &ent.MediaItem{
		ID: uuid.New(), Kind: mediaitem.KindAudio, Container: "flac",
		MediaStreams: []probe.Stream{astream("flac")},
	}
	if NeedsTranscode(flac) {
		t.Error("flac in .flac should direct-play")
	}
	// A lossless/exotic codec in a non-browser container needs transcode to MP3.
	exotic := &ent.MediaItem{
		ID: uuid.New(), Kind: mediaitem.KindAudio, Container: "mka",
		MediaStreams: []probe.Stream{astream("truehd")},
	}
	plan := PlanTranscode(exotic)
	if !plan.Needed || !plan.IsAudio {
		t.Errorf("expected audio transcode, got %+v", plan)
	}
}

func TestTranscodeSourceAdvertisesTranscoding(t *testing.T) {
	it := videoItem("mkv", vstream("h264"), astream("eac3"))
	ms := TranscodeSource(it, "tok123", 0)
	if ms.GetSupportsDirectPlay() || ms.GetSupportsDirectStream() {
		t.Error("transcode source should not support direct play/stream")
	}
	if !ms.GetSupportsTranscoding() {
		t.Error("transcode source should support transcoding")
	}
	if ms.GetTranscodingSubProtocol() != api.MEDIASTREAMPROTOCOL_HTTP {
		t.Errorf("sub-protocol = %v, want http", ms.GetTranscodingSubProtocol())
	}
	url := ms.GetTranscodingUrl()
	for _, want := range []string{"/Videos/" + FormatID(it.ID), "transcode=1", "api_key=tok123"} {
		if !strings.Contains(url, want) {
			t.Errorf("TranscodingUrl %q missing %q", url, want)
		}
	}
	// Codec metadata from the direct source is preserved.
	if len(ms.MediaStreams) != 2 {
		t.Errorf("MediaStreams = %d, want 2", len(ms.MediaStreams))
	}
}

func TestTranscodeURLAudioUsesAudioRoute(t *testing.T) {
	it := &ent.MediaItem{ID: uuid.New(), Kind: mediaitem.KindAudio, Container: "mka"}
	url := TranscodeURL(it, "", 0)
	if !strings.HasPrefix(url, "/Audio/") || !strings.Contains(url, "stream.mp3") {
		t.Errorf("audio transcode URL = %q, want /Audio/.../stream.mp3", url)
	}
}

func TestTranscodeURLCarriesStartTimeTicks(t *testing.T) {
	it := videoItem("mkv", vstream("h264"), astream("eac3"))
	// The web client re-requests with a seek position; it must reach the URL so
	// the stream resumes from there rather than restarting at 0.
	url := TranscodeURL(it, "tok", 50_000_000) // 5s in 100-ns ticks
	if !strings.Contains(url, "StartTimeTicks=50000000") {
		t.Errorf("URL %q missing StartTimeTicks", url)
	}
	// A seek stream carries absolute timestamps; the client must be told so it
	// reads position from the stream instead of adding the offset (the case the
	// client matches, lower-cased, is "copytimestamps=true").
	if !strings.Contains(strings.ToLower(url), "copytimestamps=true") {
		t.Errorf("seek URL %q missing CopyTimestamps=true", url)
	}
	// Position 0 (top of playback) keeps the URL clean.
	got := TranscodeURL(it, "tok", 0)
	if strings.Contains(got, "StartTimeTicks") {
		t.Errorf("URL at position 0 should omit StartTimeTicks: %q", got)
	}
	if strings.Contains(strings.ToLower(got), "copytimestamps") {
		t.Errorf("URL at position 0 should omit CopyTimestamps: %q", got)
	}
}
