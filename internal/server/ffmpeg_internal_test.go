package server

import (
	"strings"
	"testing"

	"github.com/gartnera/gofin/internal/jellyfin"
)

// joined renders args as a single space-joined string for substring assertions.
func joined(args []string) string { return strings.Join(args, " ") }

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
	// -copyts keeps copied video and re-encoded audio on one origin (A/V sync),
	// and must come after -i (it's an output-side option).
	cp := indexOf(args, "-copyts")
	if cp < 0 || cp < in {
		t.Errorf("expected -copyts after -i for a seek, got %v", args)
	}
}

func TestFFmpegArgsNoSeekOmitsCopyts(t *testing.T) {
	// From the top there's no offset to preserve; output rebases to 0 and the
	// client adds no offset, so -copyts must be absent.
	plan := jellyfin.TranscodePlan{VideoCopy: true, AudioCopy: false}
	if got := joined(ffmpegArgs("/m/x.mkv", plan, 0, "aac")); strings.Contains(got, "-copyts") {
		t.Errorf("position 0 should omit -copyts: %s", got)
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
