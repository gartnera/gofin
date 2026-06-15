package jellyfin

import (
	"testing"

	"github.com/gartnera/gofin/ent"
	"github.com/gartnera/gofin/ent/mediaitem"
	"github.com/gartnera/gofin/internal/probe"
	"github.com/google/uuid"
)

func TestContainsToken(t *testing.T) {
	tests := []struct {
		list, token string
		want        bool
	}{
		{"", "h264", true},              // empty list = matches anything
		{"h264,hevc,vp9", "hevc", true}, // present
		{"h264,hevc", "av1", false},     // absent
		{"H264", "h264", true},          // case-insensitive
		{"h264, hevc", "hevc", true},    // tolerates spaces
		{"-eac3,ac3", "eac3", false},    // blacklist: listed -> denied
		{"-eac3,ac3", "aac", true},      // blacklist: not listed -> allowed
	}
	for _, tc := range tests {
		if got := containsToken(tc.list, tc.token); got != tc.want {
			t.Errorf("containsToken(%q,%q) = %v, want %v", tc.list, tc.token, got, tc.want)
		}
	}
}

// chromeLike approximates a browser that plays H.264 (not HEVC) and AAC (not
// E-AC3) in mp4/mkv — the case that motivates transcoding.
func chromeLike() *DeviceProfile {
	return &DeviceProfile{
		DirectPlayProfiles: []DirectPlayProfile{
			{Type: "Video", Container: "mp4,m4v,mkv", VideoCodec: "h264,vp9,av1", AudioCodec: "aac,mp3,opus,flac"},
			{Type: "Audio", Container: "mp3,aac,flac,opus,wav", AudioCodec: "mp3,aac,flac,opus"},
		},
	}
}

// hevcCapable plays HEVC + E-AC3 in mkv (e.g. a native app / TV).
func hevcCapable() *DeviceProfile {
	return &DeviceProfile{
		DirectPlayProfiles: []DirectPlayProfile{
			{Type: "Video", Container: "mp4,mkv", VideoCodec: "h264,hevc", AudioCodec: "aac,ac3,eac3,dts"},
		},
	}
}

func TestPlanForProfileDirectPlayWhenClientSupports(t *testing.T) {
	// H.264 + AAC in mp4: the browser plays it directly, no transcode.
	it := videoItem("mp4", vstream("h264"), astream("aac"))
	if PlanForProfile(it, chromeLike()).Needed {
		t.Error("h264+aac/mp4 should direct-play on a browser profile")
	}
}

func TestPlanForProfileTranscodesUnsupportedAudio(t *testing.T) {
	// H.264 + E-AC3: browser can't decode the audio, so transcode — copying the
	// (supported) video and re-encoding only the audio.
	it := videoItem("mkv", vstream("h264"), astream("eac3"))
	plan := PlanForProfile(it, chromeLike())
	if !plan.Needed {
		t.Fatal("h264+eac3 should need transcode on a browser profile")
	}
	if !plan.VideoCopy {
		t.Error("h264 video should be copied")
	}
	if plan.AudioCopy {
		t.Error("eac3 audio should be re-encoded, not copied")
	}
}

func TestPlanForProfileSameItemDiffersByClient(t *testing.T) {
	// The crux: an HEVC + E-AC3 file transcodes for a browser but direct-plays on
	// a capable client — the per-client decision the device profile enables.
	it := videoItem("mkv", vstream("hevc"), astream("eac3"))

	if !PlanForProfile(it, chromeLike()).Needed {
		t.Error("HEVC+EAC3 should transcode for a browser")
	}
	if PlanForProfile(it, hevcCapable()).Needed {
		t.Error("HEVC+EAC3 should direct-play for an HEVC/EAC3-capable client")
	}
}

func TestPlanForProfileVideoReencodeWhenUnsupported(t *testing.T) {
	// Browser that can't play HEVC: video must be re-encoded.
	it := videoItem("mkv", vstream("hevc"), astream("aac"))
	plan := PlanForProfile(it, chromeLike())
	if !plan.Needed || plan.VideoCopy {
		t.Errorf("HEVC should require a video re-encode for a browser, got %+v", plan)
	}
	if !plan.AudioCopy {
		t.Error("aac audio should still be copied")
	}
}

func audioItem(container, codec string) *ent.MediaItem {
	return &ent.MediaItem{
		ID:           uuid.New(),
		Kind:         mediaitem.KindAudio,
		Container:    container,
		MediaStreams: []probe.Stream{{Type: "Audio", Codec: codec}},
	}
}

func TestPlanForProfileAudioDirectPlayWhenSupported(t *testing.T) {
	// A FLAC track on a client whose Audio profile lists flac must direct-play —
	// regressions here force a needless (and lossy) re-encode to MP3.
	p := &DeviceProfile{DirectPlayProfiles: []DirectPlayProfile{
		{Type: "Audio", Container: "mp3,flac,aac,opus", AudioCodec: "mp3,flac,aac,opus"},
	}}
	if PlanForProfile(audioItem("flac", "flac"), p).Needed {
		t.Error("flac on a flac-capable client should direct-play, not transcode")
	}
}

func TestPlanForProfileAudioTranscodesUnsupported(t *testing.T) {
	// An exotic codec the client can't play still transcodes (to MP3).
	p := &DeviceProfile{DirectPlayProfiles: []DirectPlayProfile{
		{Type: "Audio", Container: "mp3,aac", AudioCodec: "mp3,aac"},
	}}
	plan := PlanForProfile(audioItem("mka", "truehd"), p)
	if !plan.Needed || !plan.IsAudio {
		t.Errorf("unsupported audio should transcode, got %+v", plan)
	}
}

func TestPlanForProfileNilFallsBackToDefault(t *testing.T) {
	// No profile: behave exactly like the browser-centric default.
	it := videoItem("mp4", vstream("h264"), astream("eac3"))
	got := PlanForProfile(it, nil)
	want := PlanTranscode(it)
	if got != want {
		t.Errorf("nil profile = %+v, want default %+v", got, want)
	}
}
