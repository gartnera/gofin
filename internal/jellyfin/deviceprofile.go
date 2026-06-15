package jellyfin

import (
	"strings"

	"github.com/gartnera/gofin/ent"
	"github.com/sj14/jellyfin-go/api"
)

// DeviceProfile is the subset of a Jellyfin client device profile gofin uses to
// decide direct play vs transcode. The client sends it in the PlaybackInfoDto
// body of a PlaybackInfo request; it describes exactly what that client can
// play, so decisions become per-client instead of a one-size browser guess.
//
// Only DirectPlayProfiles (container + codec compatibility) are consulted.
// CodecProfiles/ContainerProfiles — the bitrate/level/channel *conditions* — are
// not yet evaluated, so a stream a client lists as a playable codec is taken at
// its word even if it would exceed e.g. a bitrate cap. That's an acceptable gap
// for LAN/self-hosted use and the natural next increment.
type DeviceProfile struct {
	DirectPlayProfiles  []DirectPlayProfile  `json:"DirectPlayProfiles"`
	TranscodingProfiles []TranscodingProfile `json:"TranscodingProfiles"`
}

// DirectPlayProfile lists a container plus the codecs a client can play within
// it directly. Container/VideoCodec/AudioCodec are comma-separated lists.
type DirectPlayProfile struct {
	Container  string `json:"Container"`
	AudioCodec string `json:"AudioCodec"`
	VideoCodec string `json:"VideoCodec"`
	Type       string `json:"Type"` // "Video" or "Audio"
}

// TranscodingProfile describes a transcode target the client accepts. gofin
// fixes its own progressive output (MP4/MP3), so this is parsed but not yet used
// for target selection; kept for completeness and future HLS support.
type TranscodingProfile struct {
	Container  string `json:"Container"`
	Type       string `json:"Type"`
	VideoCodec string `json:"VideoCodec"`
	AudioCodec string `json:"AudioCodec"`
	Protocol   string `json:"Protocol"`
}

// containsToken reports whether token appears in a comma-separated list,
// case-insensitively. An empty list matches anything; a leading '-' turns it
// into a blacklist (matches everything not listed). This mirrors Jellyfin's
// ContainerHelper.ContainsContainer.
func containsToken(list, token string) bool {
	if list == "" {
		return true
	}
	negate := false
	if strings.HasPrefix(list, "-") {
		negate = true
		list = list[1:]
	}
	for _, p := range strings.Split(list, ",") {
		if token != "" && strings.EqualFold(strings.TrimSpace(p), token) {
			return !negate
		}
	}
	return negate
}

// videoAudioCodecs returns the first video and audio stream codecs (lower-cased)
// and whether each was present.
func videoAudioCodecs(it *ent.MediaItem) (vcodec, acodec string, hasVideo, hasAudio bool) {
	for _, s := range it.MediaStreams {
		switch s.Type {
		case "Video":
			if !hasVideo {
				vcodec, hasVideo = strings.ToLower(s.Codec), true
			}
		case "Audio":
			if !hasAudio {
				acodec, hasAudio = strings.ToLower(s.Codec), true
			}
		}
	}
	return
}

// canDirectPlayVideo reports whether any of the client's video DirectPlayProfiles
// accepts the item's container and codecs as-is.
func (p *DeviceProfile) canDirectPlayVideo(container, vcodec, acodec string, hasAudio bool) bool {
	for _, dp := range p.DirectPlayProfiles {
		if !strings.EqualFold(dp.Type, "Video") {
			continue
		}
		if containsToken(dp.Container, container) &&
			containsToken(dp.VideoCodec, vcodec) &&
			(!hasAudio || containsToken(dp.AudioCodec, acodec)) {
			return true
		}
	}
	return false
}

// canDirectPlayAudio reports whether any audio DirectPlayProfile accepts the
// item's container and audio codec as-is.
func (p *DeviceProfile) canDirectPlayAudio(container, acodec string) bool {
	for _, dp := range p.DirectPlayProfiles {
		if !strings.EqualFold(dp.Type, "Audio") {
			continue
		}
		if containsToken(dp.Container, container) && containsToken(dp.AudioCodec, acodec) {
			return true
		}
	}
	return false
}

// playsCodecInMP4 reports whether the client can play the given video/audio codec
// inside an MP4 (our transcode output container). Used to decide whether a stream
// can be copied into the transcode or must be re-encoded.
func (p *DeviceProfile) playsCodecInMP4(vcodec, acodec string, video bool) bool {
	for _, dp := range p.DirectPlayProfiles {
		if !strings.EqualFold(dp.Type, "Video") {
			continue
		}
		if !containsToken(dp.Container, "mp4") && !containsToken(dp.Container, "m4v") {
			continue
		}
		if video {
			if containsToken(dp.VideoCodec, vcodec) {
				return true
			}
		} else if containsToken(dp.AudioCodec, acodec) {
			return true
		}
	}
	return false
}

// PlanForProfile decides how to serve an item to a client described by profile.
// With no usable profile it falls back to PlanTranscode (the browser-centric
// default), preserving behavior for clients that don't send one. Otherwise the
// decision is driven by the client's own DirectPlayProfiles: an item the client
// can play as-is gets direct play (Needed=false); otherwise it is transcoded,
// copying any stream the client can already decode in MP4 and re-encoding the
// rest.
func PlanForProfile(it *ent.MediaItem, profile *DeviceProfile) TranscodePlan {
	if profile == nil || len(profile.DirectPlayProfiles) == 0 {
		return PlanTranscode(it)
	}
	switch MediaTypeFor(it.Kind) {
	case api.MEDIATYPE_VIDEO:
		vcodec, acodec, hasVideo, hasAudio := videoAudioCodecs(it)
		if !hasVideo {
			// Unknown streams: don't guess, leave it to direct play.
			return TranscodePlan{}
		}
		if profile.canDirectPlayVideo(strings.ToLower(it.Container), vcodec, acodec, hasAudio) {
			return TranscodePlan{}
		}
		return TranscodePlan{
			Needed:    true,
			VideoCopy: profile.playsCodecInMP4(vcodec, "", true),
			AudioCopy: hasAudio && profile.playsCodecInMP4("", acodec, false),
		}
	case api.MEDIATYPE_AUDIO:
		acodec, _, _, hasAudio := videoAudioCodecs(it)
		if !hasAudio {
			return TranscodePlan{}
		}
		if profile.canDirectPlayAudio(strings.ToLower(it.Container), acodec) {
			return TranscodePlan{IsAudio: true}
		}
		return TranscodePlan{Needed: true, IsAudio: true}
	default:
		return TranscodePlan{}
	}
}
