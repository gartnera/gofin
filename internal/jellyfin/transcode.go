package jellyfin

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/gartnera/gofin/ent"
	"github.com/sj14/jellyfin-go/api"
)

// Browser-playable codecs/containers for a progressive MP4 (video) or MP3
// (audio) delivered to the web client. Anything outside these sets — E-AC3/AC3/
// DTS/TrueHD audio, HEVC/VC1/MPEG-2 video, or a Matroska/AVI/TS container the
// browser can't demux — is transcoded/remuxed on the fly. Names match ffprobe's
// `codec_name` / gofin's `Container` (the lower-cased file extension).
var (
	browserVideoCodecs = map[string]bool{
		"h264": true,
	}
	browserAudioCodecs = map[string]bool{
		"aac":    true,
		"mp3":    true,
		"opus":   true,
		"flac":   true,
		"vorbis": true,
	}
	// Containers a browser can demux for direct play. Video output is MP4, so an
	// otherwise-compatible file in one of these needs no work; anything else is
	// remuxed even when every codec is already compatible.
	browserVideoContainers = map[string]bool{
		"mp4":  true,
		"m4v":  true,
		"mov":  true,
		"webm": true,
	}
	browserAudioContainers = map[string]bool{
		"mp3":  true,
		"m4a":  true,
		"aac":  true,
		"flac": true,
		"ogg":  true,
		"oga":  true,
		"opus": true,
		"wav":  true,
	}
)

// TranscodePlan describes how to repackage a playable item into something the
// browser can play. VideoCopy/AudioCopy say whether each track can be stream-
// copied (remuxed) or must be re-encoded; IsAudio selects the audio-only
// pipeline (MP3 output) over the video one (progressive MP4).
type TranscodePlan struct {
	Needed    bool
	IsAudio   bool
	VideoCopy bool
	AudioCopy bool
}

// PlanTranscode inspects an item's probed streams and container and decides what
// (if anything) must be transcoded for browser playback. Video is re-encoded to
// H.264 only when its source codec isn't browser-decodable; audio to AAC/MP3
// likewise — so a compatible-codec file in an incompatible container is a cheap
// stream-copy remux, not a full re-encode.
func PlanTranscode(it *ent.MediaItem) TranscodePlan {
	switch MediaTypeFor(it.Kind) {
	case api.MEDIATYPE_VIDEO:
		return planVideo(it)
	case api.MEDIATYPE_AUDIO:
		return planAudio(it)
	default:
		return TranscodePlan{}
	}
}

func planVideo(it *ent.MediaItem) TranscodePlan {
	plan := TranscodePlan{VideoCopy: true, AudioCopy: true}
	var hasVideo, hasAudio bool
	for _, s := range it.MediaStreams {
		switch s.Type {
		case "Video":
			hasVideo = true
			if !browserVideoCodecs[strings.ToLower(s.Codec)] {
				plan.VideoCopy = false
			}
		case "Audio":
			hasAudio = true
			if !browserAudioCodecs[strings.ToLower(s.Codec)] {
				plan.AudioCopy = false
			}
		}
	}
	if !hasVideo {
		// No video stream to reason about (or streams unknown): leave it to
		// direct play rather than guessing.
		return TranscodePlan{}
	}
	containerOK := browserVideoContainers[strings.ToLower(it.Container)]
	plan.Needed = !plan.VideoCopy || (hasAudio && !plan.AudioCopy) || !containerOK
	return plan
}

func planAudio(it *ent.MediaItem) TranscodePlan {
	plan := TranscodePlan{IsAudio: true, AudioCopy: true}
	var hasAudio bool
	for _, s := range it.MediaStreams {
		if s.Type == "Audio" {
			hasAudio = true
			if !browserAudioCodecs[strings.ToLower(s.Codec)] {
				plan.AudioCopy = false
			}
		}
	}
	if !hasAudio {
		return TranscodePlan{}
	}
	// The audio pipeline always re-encodes to MP3 (simplest universally-seekable
	// progressive audio), so a codec miss or an unplayable container both need it.
	containerOK := browserAudioContainers[strings.ToLower(it.Container)]
	plan.Needed = !plan.AudioCopy || !containerOK
	return plan
}

// NeedsTranscode reports whether an item must be transcoded/remuxed for browser
// playback.
func NeedsTranscode(it *ent.MediaItem) bool {
	return PlanTranscode(it).Needed
}

// TranscodeURL is the relative URL the web client fetches for an on-the-fly
// transcoded stream of an item. The api_key is embedded because the client uses
// TranscodingUrl verbatim and stream routes require auth. The `transcode=1`
// marker is what the stream handler keys off to take the transcode path rather
// than serving the raw file. startTimeTicks (Jellyfin 100-ns ticks) is baked in
// as the stream's start offset: the web client can't seek a transcode locally,
// so on every scrub it re-requests PlaybackInfo with a new StartTimeTicks and
// reloads this URL verbatim — the position must therefore live in the URL.
func TranscodeURL(it *ent.MediaItem, apiKey string, startTimeTicks int64) string {
	base, container := "Videos", "mp4"
	if MediaTypeFor(it.Kind) == api.MEDIATYPE_AUDIO {
		base, container = "Audio", "mp3"
	}
	q := url.Values{}
	q.Set("transcode", "1")
	q.Set("Container", container)
	q.Set("Static", "false")
	if startTimeTicks > 0 {
		q.Set("StartTimeTicks", strconv.FormatInt(startTimeTicks, 10))
		// Signal that the stream carries absolute (source) timestamps, so the
		// web client reads the position from the stream rather than adding the
		// seek offset on top — matching the server's -copyts seek. The client
		// matches this case-insensitively on "copytimestamps=true".
		q.Set("CopyTimestamps", "true")
	}
	if apiKey != "" {
		q.Set("api_key", apiKey)
	}
	return fmt.Sprintf("/%s/%s/stream.%s?%s", base, FormatID(it.ID), container, q.Encode())
}

// TranscodeSource builds the MediaSourceInfo advertising on-the-fly transcoding
// for an item that needs it. It starts from the direct-play source so codec
// metadata is preserved, then flips the direct-play flags and points the client
// at the transcode URL (progressive http: video as MP4, audio as MP3).
// startTimeTicks is the playback start offset (0 from the top), carried into the
// transcode URL so a seek — which re-requests this source — resumes from there.
func TranscodeSource(it *ent.MediaItem, apiKey string, startTimeTicks int64) api.MediaSourceInfo {
	ms := MediaSource(it)
	ms.SetSupportsDirectPlay(false)
	ms.SetSupportsDirectStream(false)
	ms.SetSupportsTranscoding(true)
	ms.SetTranscodingUrl(TranscodeURL(it, apiKey, startTimeTicks))
	ms.SetTranscodingSubProtocol(api.MEDIASTREAMPROTOCOL_HTTP)
	if MediaTypeFor(it.Kind) == api.MEDIATYPE_AUDIO {
		ms.SetTranscodingContainer("mp3")
	} else {
		ms.SetTranscodingContainer("mp4")
	}
	return ms
}
