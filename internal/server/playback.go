package server

import (
	"net/http"
	"strconv"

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
	case s.transcodeAvailable() && jellyfin.NeedsTranscode(it):
		// The web client can't seek a transcode locally: each scrub re-requests
		// PlaybackInfo with a new StartTimeTicks and replays the returned
		// TranscodingUrl. Carry that offset into the URL so the stream resumes
		// from the seek point rather than restarting at 0.
		resp.SetMediaSources([]api.MediaSourceInfo{jellyfin.TranscodeSource(it, tokenFromRequest(r), startTimeTicksParam(r))})
	default:
		resp.SetMediaSources([]api.MediaSourceInfo{jellyfin.MediaSource(it)})
	}
	writeJSON(w, http.StatusOK, resp)
}

// startTimeTicksParam reads the StartTimeTicks query param (Jellyfin 100-ns
// ticks) the client sends on PlaybackInfo and the transcode stream request,
// returning 0 when absent or invalid.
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
