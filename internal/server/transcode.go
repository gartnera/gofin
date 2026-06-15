package server

import (
	"bytes"
	"io"
	"log"
	"net/http"
	"os/exec"
	"strconv"

	"github.com/gartnera/gofin/ent"
	"github.com/gartnera/gofin/internal/jellyfin"
	"github.com/sj14/jellyfin-go/api"
)

// stderrTailBytes caps how much ffmpeg stderr is retained for error logging.
const stderrTailBytes = 8 << 10

// tailBuffer is an io.Writer that retains only the most recent max bytes
// written — enough to log the tail of a subprocess's stderr without growing
// unbounded over a long-running transcode.
type tailBuffer struct {
	max int
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if len(p) >= t.max {
		t.buf = append(t.buf[:0], p[len(p)-t.max:]...)
		return n, nil
	}
	if over := len(t.buf) + len(p) - t.max; over > 0 {
		// Drop the oldest bytes, compacting in place so the backing array stays
		// bounded rather than growing with each reslice.
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	t.buf = append(t.buf, p...)
	return n, nil
}

func (t *tailBuffer) String() string { return string(t.buf) }

// aacEncoderName returns the AAC encoder to use, detected once from `ffmpeg
// -encoders` and cached. It mirrors Jellyfin's quality preference order — Apple
// AudioToolbox (aac_at, present on macOS) and Fraunhofer FDK (libfdk_aac, custom
// builds) beat the stock native encoder — falling back to the always-available
// "aac".
func (s *Server) aacEncoderName() string {
	s.aacOnce.Do(func() {
		s.aacEnc = "aac"
		out, err := exec.Command(s.ffmpegBin, "-hide_banner", "-encoders").Output()
		if err != nil {
			return
		}
		for _, enc := range []string{"aac_at", "libfdk_aac"} {
			// The encoder list prints " A..... <name>  <description>"; match the
			// token bounded by spaces so "aac" doesn't shadow "aac_at".
			if bytes.Contains(out, []byte(" "+enc+" ")) {
				s.aacEnc = enc
				return
			}
		}
	})
	return s.aacEnc
}

// handleTranscode streams an item transcoded/remuxed on the fly into a
// browser-playable progressive container: video items become a fragmented MP4
// (video copied when already H.264, else re-encoded to H.264; audio copied when
// already browser-playable, else AAC), audio items become MP3. It is the
// fallback advertised via the transcoding MediaSource in PlaybackInfo for files
// whose codecs/container a browser can't direct-play (E-AC3/AC3/DTS audio, HEVC
// video, Matroska, ...).
//
// The stream is progressive, not HLS: there is no byte-range seeking, but the
// web client re-requests the URL with a new StartTimeTicks when the user seeks,
// which we honour with ffmpeg's fast input seek.
func (s *Server) handleTranscode(w http.ResponseWriter, r *http.Request) {
	it := s.lookupItem(w, r)
	if it == nil {
		return
	}
	if !jellyfin.IsPlayable(it.Kind) || it.Path == "" {
		http.Error(w, "not playable", http.StatusBadRequest)
		return
	}
	plan := planFromRequest(r, it)

	// Honor the copy-only policy at the stream layer too, not just when
	// advertising in PlaybackInfo: a stale, cached, or hand-built transcode URL
	// must not be able to trigger a video re-encode the config forbids. (In normal
	// flow such a URL is never advertised in copy-only mode, so this only rejects
	// out-of-band requests.)
	if !s.allowVideoReencode && !plan.IsAudio && !plan.VideoCopy {
		http.Error(w, "video transcoding is disabled", http.StatusForbidden)
		return
	}

	contentType := "video/mp4"
	if plan.IsAudio {
		contentType = "audio/mpeg"
	}
	w.Header().Set("Content-Type", contentType)
	// Progressive transcode: the length is unknown ahead of time and the stream
	// is not seekable by byte range.
	w.Header().Set("Accept-Ranges", "none")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}

	args := ffmpegArgs(it.Path, plan, startSeconds(r), s.aacEncoderName())

	// Bind to the request context so a client disconnect kills ffmpeg.
	cmd := exec.CommandContext(r.Context(), s.ffmpegBin, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		http.Error(w, "transcode error", http.StatusInternalServerError)
		return
	}
	stderr := &tailBuffer{max: stderrTailBytes}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		http.Error(w, "transcode error", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
	// Copy ffmpeg's output to the client. Errors here are usually the client
	// disconnecting (ServeContent-style), so they are not surfaced as failures.
	_, _ = io.Copy(w, stdout)
	if err := cmd.Wait(); err != nil && r.Context().Err() == nil {
		log.Printf("transcode %q: %v: %s", it.Path, err, stderr.String())
	}
}

// planFromRequest reconstructs the transcode plan from the stream URL's
// VideoCodec/AudioCodec params (set by TranscodeSource from the client's device
// profile). "copy" means stream-copy; anything else means re-encode. When the
// params are absent (e.g. a hand-built URL) it falls back to the browser-centric
// PlanTranscode so the handler still does something sensible.
func planFromRequest(r *http.Request, it *ent.MediaItem) jellyfin.TranscodePlan {
	if jellyfin.MediaTypeFor(it.Kind) == api.MEDIATYPE_AUDIO {
		return jellyfin.TranscodePlan{IsAudio: true}
	}
	q := r.URL.Query()
	vc, ac := q.Get("VideoCodec"), q.Get("AudioCodec")
	if vc == "" && ac == "" {
		return jellyfin.PlanTranscode(it)
	}
	return jellyfin.TranscodePlan{
		Needed:    true,
		VideoCopy: vc == "copy",
		AudioCopy: ac == "copy",
	}
}

// ffmpegArgs builds the ffmpeg command line for a transcode plan. startSecs > 0
// applies a fast input seek (for client-driven seeking on a progressive stream).
// aacEnc is the AAC encoder to use when audio is re-encoded.
func ffmpegArgs(path string, plan jellyfin.TranscodePlan, startSecs float64, aacEnc string) []string {
	seeking := startSecs > 0
	args := []string{"-nostdin", "-loglevel", "error"}
	if seeking {
		args = append(args, "-ss", strconv.FormatFloat(startSecs, 'f', 3, 64))
		// When the video is copied, disable accurate seek. The default decodes
		// and discards up to the exact target for the *re-encoded* audio, but the
		// copied video can only start at the keyframe at/before the target — so
		// audio ends up ahead of video by up to one GOP (audible desync). With
		// accurate seek off, both streams start at the same keyframe; ffmpeg then
		// rebases both to zero by the same amount, so they stay in sync and the
		// output still starts at 0 (the web client adds the seek offset itself —
		// see the StartTimeTicks handling in PlaybackInfo). The seek lands up to a
		// GOP early, which is inherent to stream copy. (A re-encoded video is
		// decoded/discarded in step with the audio, so it keeps accurate seeking.)
		if plan.VideoCopy && !plan.IsAudio {
			args = append(args, "-noaccurate_seek")
		}
	}
	args = append(args, "-i", path)

	if plan.IsAudio {
		// Audio-only: first audio stream -> MP3. -flush_packets pushes each packet
		// out of the muxer immediately instead of buffering, so playback starts
		// promptly on a progressive stream.
		args = append(args,
			"-map", "0:a:0",
			"-c:a", "libmp3lame", "-q:a", "2",
			"-flush_packets", "1",
			"-f", "mp3",
			"pipe:1",
		)
		return args
	}

	// Video: first video + first audio stream -> fragmented MP4. Subtitle/data
	// streams are dropped (they'd abort the mux).
	args = append(args, "-map", "0:v:0", "-map", "0:a:0?")
	if plan.VideoCopy {
		args = append(args, "-c:v", "copy")
	} else {
		// faststart-friendly H.264; veryfast keeps a single-stream live encode
		// within real-time on a modern core.
		args = append(args,
			"-c:v", "libx264", "-preset", "veryfast", "-crf", "23",
			"-pix_fmt", "yuv420p",
		)
	}
	if plan.AudioCopy {
		args = append(args, "-c:a", "copy")
	} else {
		// Downmix to stereo at 256k (= Jellyfin's 128k/channel for 2ch). Stereo
		// guarantees the audio is audible in every browser — the point of the
		// feature — at the cost of surround; channel preservation would need the
		// client's DeviceProfile, which gofin doesn't parse.
		args = append(args, "-c:a", aacEnc, "-ac", "2", "-b:a", "256k")
	}
	args = append(args,
		// Fragmented MP4 so the file can be streamed before it is fully written;
		// -flush_packets pushes bytes out of the muxer promptly so the init segment
		// (and playback) reach the client without waiting for the AVIO buffer.
		"-movflags", "+frag_keyframe+empty_moov+default_base_moof",
		"-flush_packets", "1",
		"-f", "mp4",
		"pipe:1",
	)
	return args
}

// startSeconds returns the seek offset in seconds from the request's
// StartTimeTicks query param (Jellyfin 100-ns ticks), or 0 if absent/invalid.
func startSeconds(r *http.Request) float64 {
	return float64(startTimeTicksParam(r)) / 1e7
}
