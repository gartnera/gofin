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

	resp := api.NewPlaybackInfoResponse()
	resp.SetPlaySessionId(jellyfin.FormatID(it.ID))
	switch {
	case !jellyfin.IsPlayable(it.Kind):
		resp.SetMediaSources([]api.MediaSourceInfo{})
	case s.shouldTranscode(it):
		// The web client can't seek a transcode locally: each scrub re-requests
		// PlaybackInfo with a new StartTimeTicks and replays the returned
		// TranscodingUrl. Carry that offset into the URL so the stream resumes
		// from the seek point rather than restarting at 0.
		resp.SetMediaSources([]api.MediaSourceInfo{jellyfin.TranscodeSource(it, tokenFromRequest(r), playbackStartTimeTicks(r))})
	default:
		resp.SetMediaSources([]api.MediaSourceInfo{jellyfin.MediaSource(it)})
	}
	writeJSON(w, http.StatusOK, resp)
}

// shouldTranscode decides whether to offer a transcoding source for a playable
// item. It requires ffmpeg and an item a browser can't direct-play; when video
// re-encoding is disabled it additionally declines items whose video would need
// re-encoding (leaving them as direct play), still allowing copy/remux and
// audio-only transcodes.
func (s *Server) shouldTranscode(it *ent.MediaItem) bool {
	if !s.transcodeAvailable() {
		return false
	}
	plan := jellyfin.PlanTranscode(it)
	if !plan.Needed {
		return false
	}
	if s.allowVideoReencode {
		return true
	}
	// Copy-only mode: permit audio items (audio re-encode) and video that can be
	// stream-copied (remux, possibly with audio re-encode); refuse video that
	// would require a video re-encode.
	return plan.IsAudio || plan.VideoCopy
}

// playbackStartTimeTicks resolves the requested seek offset for a PlaybackInfo
// request. The web client sends it in the PlaybackInfoDto JSON body (POST), so
// that is preferred; a query param is accepted as a fallback for clients that
// send it there. Returns 0 when absent or invalid.
func playbackStartTimeTicks(r *http.Request) int64 {
	if r.Method == http.MethodPost && r.Body != nil {
		var dto struct {
			StartTimeTicks *int64 `json:"StartTimeTicks"`
		}
		// The body is otherwise unused by this handler, so consuming it is fine.
		if err := json.NewDecoder(r.Body).Decode(&dto); err == nil && dto.StartTimeTicks != nil && *dto.StartTimeTicks > 0 {
			return *dto.StartTimeTicks
		}
	}
	return startTimeTicksParam(r)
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
