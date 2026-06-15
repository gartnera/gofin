package server

import (
	"strings"
	"testing"

	"github.com/gartnera/gofin/internal/jellyfin"
)

// joined renders args as a single space-joined string for substring assertions.
func joined(args []string) string { return strings.Join(args, " ") }

func TestFFmpegArgsFlushPackets(t *testing.T) {
	// Both pipelines flush the muxer per packet for prompt streaming start.
	video := joined(ffmpegArgs("/m/x.mkv", jellyfin.TranscodePlan{Needed: true, VideoCopy: true, AudioCopy: false}, 0, "aac"))
	if !strings.Contains(video, "-flush_packets 1") {
		t.Errorf("video args missing -flush_packets 1: %s", video)
	}
	audio := joined(ffmpegArgs("/m/x.mka", jellyfin.TranscodePlan{IsAudio: true}, 0, "aac"))
	if !strings.Contains(audio, "-flush_packets 1") {
		t.Errorf("audio args missing -flush_packets 1: %s", audio)
	}
}

func TestTailBufferBounded(t *testing.T) {
	tb := &tailBuffer{max: 16}
	// Write far more than the cap across many small writes; only the last 16
	// bytes are retained and the backing array stays bounded.
	for i := 0; i < 1000; i++ {
		if _, err := tb.Write([]byte("0123456789")); err != nil {
			t.Fatal(err)
		}
	}
	if got := tb.String(); len(got) != 16 {
		t.Fatalf("retained %d bytes, want 16", len(got))
	}
	if cap(tb.buf) > 64 { // generously bounded; must not grow with total input
		t.Errorf("backing array grew to cap %d, expected it bounded near max", cap(tb.buf))
	}
	// A single write larger than max keeps only its tail.
	tb.Write([]byte("ABCDEFGHIJKLMNOPQRSTUVWXYZ"))
	if got := tb.String(); got != "KLMNOPQRSTUVWXYZ" {
		t.Errorf("tail after big write = %q, want KLMNOPQRSTUVWXYZ", got)
	}
}

func TestFFmpegArgsAudioRemuxCopiesVideo(t *testing.T) {
	// E-AC3 audio, H.264 video: copy video, encode audio.
	plan := jellyfin.TranscodePlan{VideoCopy: true, AudioCopy: false}
	got := joined(ffmpegArgs("/m/x.mkv", plan, 0, "aac_at"))
	for _, want := range []string{"-c:v copy", "-c:a aac_at", "-ac 2", "-f mp4", "pipe:1", "-movflags"} {
		if !strings.Contains(got, want) {
			t.Errorf("args missing %q: %s", want, got)
		}
	}
	if strings.Contains(got, "libx264") {
		t.Errorf("video should be copied, not re-encoded: %s", got)
	}
}

func TestFFmpegArgsFullVideoTranscode(t *testing.T) {
	plan := jellyfin.TranscodePlan{VideoCopy: false, AudioCopy: false}
	got := joined(ffmpegArgs("/m/x.mkv", plan, 0, "aac"))
	for _, want := range []string{"-c:v libx264", "-preset veryfast", "-crf 23", "-pix_fmt yuv420p", "-c:a aac"} {
		if !strings.Contains(got, want) {
			t.Errorf("args missing %q: %s", want, got)
		}
	}
}

func TestFFmpegArgsRemuxCopiesBoth(t *testing.T) {
	// Compatible codecs in an incompatible container: pure stream-copy remux.
	plan := jellyfin.TranscodePlan{VideoCopy: true, AudioCopy: true}
	got := joined(ffmpegArgs("/m/x.mkv", plan, 0, "aac"))
	if !strings.Contains(got, "-c:v copy") || !strings.Contains(got, "-c:a copy") {
		t.Errorf("remux should copy both streams: %s", got)
	}
}

func TestFFmpegArgsSeekUsesInputSeek(t *testing.T) {
	plan := jellyfin.TranscodePlan{VideoCopy: true, AudioCopy: true}
	args := ffmpegArgs("/m/x.mkv", plan, 12.5, "aac")
	// -ss must precede -i for a fast input seek.
	ss, in := indexOf(args, "-ss"), indexOf(args, "-i")
	if ss < 0 || in < 0 || ss > in {
		t.Fatalf("expected -ss before -i, got %v", args)
	}
	if args[ss+1] != "12.500" {
		t.Errorf("seek value = %q, want 12.500", args[ss+1])
	}
	// Copied video must seek without accurate-seek, else audio is trimmed to the
	// exact target while video starts at its keyframe — and they desync. It's an
	// input option (before -i).
	na := indexOf(args, "-noaccurate_seek")
	if na < 0 || na > in {
		t.Errorf("expected -noaccurate_seek before -i for a copied-video seek, got %v", args)
	}
	// Output stays rebased to 0 (no -copyts): the client adds the seek offset, and
	// a native <video> can't surface absolute timestamps anyway.
	if strings.Contains(joined(args), "-copyts") {
		t.Errorf("seek should not use -copyts: %v", args)
	}
}

func TestFFmpegArgsReencodeSeekKeepsAccurate(t *testing.T) {
	// A re-encoded video is decoded in step with the audio, so accurate seek is
	// safe and gives frame-aligned seeking — don't disable it.
	plan := jellyfin.TranscodePlan{VideoCopy: false, AudioCopy: false}
	if got := joined(ffmpegArgs("/m/x.mkv", plan, 30, "aac")); strings.Contains(got, "-noaccurate_seek") {
		t.Errorf("re-encoded seek should keep accurate seek: %s", got)
	}
}

func TestFFmpegArgsNoSeekOmitsSeekOptions(t *testing.T) {
	plan := jellyfin.TranscodePlan{VideoCopy: true, AudioCopy: false}
	got := joined(ffmpegArgs("/m/x.mkv", plan, 0, "aac"))
	for _, bad := range []string{"-ss", "-noaccurate_seek", "-copyts"} {
		if strings.Contains(got, bad) {
			t.Errorf("position 0 should omit %s: %s", bad, got)
		}
	}
}

func TestFFmpegArgsAudioItemMP3(t *testing.T) {
	plan := jellyfin.TranscodePlan{IsAudio: true}
	got := joined(ffmpegArgs("/m/x.mka", plan, 0, "aac"))
	for _, want := range []string{"-map 0:a:0", "libmp3lame", "-f mp3", "pipe:1"} {
		if !strings.Contains(got, want) {
			t.Errorf("args missing %q: %s", want, got)
		}
	}
	if strings.Contains(got, "0:v:0") {
		t.Errorf("audio item should not map a video stream: %s", got)
	}
}

func indexOf(s []string, v string) int {
	for i, x := range s {
		if x == v {
			return i
		}
	}
	return -1
}
