package server

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/gartnera/gofin/ent"
	"github.com/gartnera/gofin/internal/jellyfin"
	"github.com/sj14/jellyfin-go/api"
)

func (s *Server) handlePlaybackInfo(w http.ResponseWriter, r *http.Request) {
	it := s.lookupItem(w, r)
	if it == nil {
		return
	}
	profile, startTicks := parsePlaybackInfoBody(r)

	resp := api.NewPlaybackInfoResponse()
	resp.SetPlaySessionId(jellyfin.FormatID(it.ID))
	if !jellyfin.IsPlayable(it.Kind) {
		resp.SetMediaSources([]api.MediaSourceInfo{})
	} else {
		resp.SetMediaSources([]api.MediaSourceInfo{s.mediaSourceFor(it, profile, tokenFromRequest(r), startTicks)})
	}
	writeJSON(w, http.StatusOK, resp)
}

// mediaSourceFor decides how to serve a playable item to the requesting client:
// direct play when the client (per its device profile) can play it as-is or no
// transcoder is available, otherwise an on-the-fly transcode. The web client
// can't seek a transcode locally, so it re-requests PlaybackInfo with a new
// StartTimeTicks per scrub and replays the returned TranscodingUrl — hence the
// offset is carried into that URL.
func (s *Server) mediaSourceFor(it *ent.MediaItem, profile *jellyfin.DeviceProfile, token string, startTicks int64) api.MediaSourceInfo {
	if !s.transcodeAvailable() {
		return jellyfin.MediaSource(it)
	}
	plan := jellyfin.PlanForProfile(it, profile)
	if !plan.Needed {
		// The client can play it directly (or streams are unknown) — don't transcode.
		return jellyfin.MediaSource(it)
	}
	if !s.allowVideoReencode && !plan.IsAudio && !plan.VideoCopy {
		// Copy-only mode refuses a video re-encode: fall back to direct play.
		return jellyfin.MediaSource(it)
	}
	return jellyfin.TranscodeSource(it, plan, token, startTicks)
}

// parsePlaybackInfoBody reads the client's device profile and requested seek
// offset from a PlaybackInfo request. The web client sends both in the
// PlaybackInfoDto JSON body (POST); StartTimeTicks also falls back to a query
// param. Either may be nil/0 when absent.
func parsePlaybackInfoBody(r *http.Request) (*jellyfin.DeviceProfile, int64) {
	var dto struct {
		StartTimeTicks *int64                  `json:"StartTimeTicks"`
		DeviceProfile  *jellyfin.DeviceProfile `json:"DeviceProfile"`
	}
	if r.Method == http.MethodPost && r.Body != nil {
		// The body is otherwise unused by this handler, so consuming it is fine.
		_ = json.NewDecoder(r.Body).Decode(&dto)
	}
	ticks := int64(0)
	if dto.StartTimeTicks != nil && *dto.StartTimeTicks > 0 {
		ticks = *dto.StartTimeTicks
	} else {
		ticks = startTimeTicksParam(r)
	}
	return dto.DeviceProfile, ticks
}

// startTimeTicksParam reads the StartTimeTicks query param (Jellyfin 100-ns
// ticks), used by the transcode stream request (which carries it in the URL)
// and as a PlaybackInfo fallback. Returns 0 when absent or invalid.
func startTimeTicksParam(r *http.Request) int64 {
	q := r.URL.Query()
	v := q.Get("StartTimeTicks")
	if v == "" {
		v = q.Get("startTimeTicks")
	}
	ticks, err := strconv.ParseInt(v, 10, 64)
	if err != nil || ticks < 0 {
		return 0
	}
	return ticks
}
