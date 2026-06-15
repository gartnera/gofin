package server_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gartnera/gofin/internal/db"
	"github.com/gartnera/gofin/internal/probe"
	"github.com/gartnera/gofin/internal/scanner"
	"github.com/gartnera/gofin/internal/server"
	jfapi "github.com/sj14/jellyfin-go/api"
)

// eac3Prober reports an H.264 video with E-AC3 audio (browser-incompatible),
// the canonical case audio transcoding exists to handle.
type eac3Prober struct{}

func (eac3Prober) Probe(context.Context, string) (probe.Result, error) {
	return probe.Result{
		RunTimeTicks: fakeRuntimeTicks,
		Streams: []probe.Stream{
			{Index: 0, Type: "Video", Codec: "h264", Width: 320, Height: 240},
			{Index: 1, Type: "Audio", Codec: "eac3", Channels: 6},
		},
	}, nil
}

// buildMovieEnv indexes a single movies library (populated by the caller via
// populate, which receives the movies dir) with the given prober, optionally
// wiring ffmpeg for transcoding.
func buildMovieEnv(t *testing.T, prober probe.Prober, ffmpeg string, populate func(dir string)) *testEnv {
	t.Helper()
	root := t.TempDir()
	moviesDir := filepath.Join(root, "movies")
	if err := os.MkdirAll(moviesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	populate(moviesDir)

	ctx := context.Background()
	client, err := db.OpenMemory(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	seedUser(t, ctx, client)

	hub := server.NewSocketHub()
	sc := scanner.New(client, scanner.WithProber(prober), scanner.WithChangeHook(hub.NotifyLibraryChanged))
	opts := []server.Option{server.WithHub(hub), server.WithScanner(sc)}
	if ffmpeg != "" {
		opts = append(opts, server.WithFFmpeg(ffmpeg))
	}
	lib, err := sc.EnsureLibrary(ctx, "Movies", "movies", moviesDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := sc.ScanLibrary(ctx, lib); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(server.New(client, "test-server", opts...))
	t.Cleanup(srv.Close)
	env := &testEnv{srv: srv}
	env.token = authToken(t, srv.URL)
	return env
}

func TestPlaybackInfoAdvertisesTranscoding(t *testing.T) {
	// WithFFmpeg need not point at a real binary: advertising the transcode
	// source doesn't execute ffmpeg.
	env := buildMovieEnv(t, eac3Prober{}, "ffmpeg", func(dir string) {
		writeMedia(t, filepath.Join(dir, "Inception (2010).mkv"), "payload")
	})
	client := authedClient(env.srv.URL, env.token)
	movieID := firstMovie(t, client)

	pb, _, err := client.MediaInfoAPI.GetPostedPlaybackInfo(context.Background(), movieID).Execute()
	if err != nil {
		t.Fatalf("PlaybackInfo: %v", err)
	}
	if len(pb.MediaSources) != 1 {
		t.Fatalf("media sources = %d, want 1", len(pb.MediaSources))
	}
	src := pb.MediaSources[0]
	if src.GetSupportsDirectPlay() {
		t.Error("E-AC3 source should not advertise direct play")
	}
	if !src.GetSupportsTranscoding() {
		t.Error("E-AC3 source should advertise transcoding")
	}
	if src.GetTranscodingUrl() == "" {
		t.Error("expected a TranscodingUrl")
	}
	if src.GetTranscodingSubProtocol() != jfapi.MEDIASTREAMPROTOCOL_HTTP {
		t.Errorf("sub-protocol = %v, want http", src.GetTranscodingSubProtocol())
	}
}

func TestPlaybackInfoDirectPlayWithoutFFmpeg(t *testing.T) {
	// Same E-AC3 item, but no ffmpeg wired: fall back to direct play (the
	// pre-transcoding behaviour).
	env := buildMovieEnv(t, eac3Prober{}, "", func(dir string) {
		writeMedia(t, filepath.Join(dir, "Inception (2010).mkv"), "payload")
	})
	client := authedClient(env.srv.URL, env.token)
	movieID := firstMovie(t, client)

	pb, _, err := client.MediaInfoAPI.GetPostedPlaybackInfo(context.Background(), movieID).Execute()
	if err != nil {
		t.Fatalf("PlaybackInfo: %v", err)
	}
	if !pb.MediaSources[0].GetSupportsDirectPlay() {
		t.Error("without ffmpeg the source should advertise direct play")
	}
}

func TestPlaybackInfoSeekCarriesStartTimeTicks(t *testing.T) {
	// The web client can't seek a transcode locally; it re-requests PlaybackInfo
	// with a new StartTimeTicks on each scrub, sent in the PlaybackInfoDto JSON
	// body (not the query string). That offset must reach the returned
	// TranscodingUrl or the stream restarts at 0 (the "can't scrub" bug).
	env := buildMovieEnv(t, eac3Prober{}, "ffmpeg", func(dir string) {
		writeMedia(t, filepath.Join(dir, "Inception (2010).mkv"), "payload")
	})
	client := authedClient(env.srv.URL, env.token)
	movieID := firstMovie(t, client)

	body := strings.NewReader(`{"StartTimeTicks":50000000,"DeviceProfile":{}}`)
	req, _ := http.NewRequest(http.MethodPost,
		env.srv.URL+"/Items/"+movieID+"/PlaybackInfo?api_key="+env.token, body)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PlaybackInfo POST: %v", err)
	}
	defer resp.Body.Close()

	var pb struct {
		MediaSources []struct {
			TranscodingUrl      string
			SupportsTranscoding bool
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&pb); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(pb.MediaSources) != 1 || !pb.MediaSources[0].SupportsTranscoding {
		t.Fatalf("expected a transcoding source, got %+v", pb.MediaSources)
	}
	transcodeURL := pb.MediaSources[0].TranscodingUrl
	if !strings.Contains(transcodeURL, "StartTimeTicks=50000000") {
		t.Errorf("TranscodingUrl %q does not carry the seek position", transcodeURL)
	}
	// The seek stream uses -copyts; the client must be told to read absolute
	// position (else it double-counts the offset and A/V appears desynced).
	if !strings.Contains(strings.ToLower(transcodeURL), "copytimestamps=true") {
		t.Errorf("TranscodingUrl %q missing CopyTimestamps=true", transcodeURL)
	}
}

// TestTranscodeStreamsPlayableMP4 is an end-to-end check that the transcode
// handler actually produces a browser-playable MP4 from a real E-AC3 file. It
// requires ffmpeg (and ffprobe to build the fixture); skipped when absent.
func TestTranscodeStreamsPlayableMP4(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}

	env := buildMovieEnv(t, eac3Prober{}, ffmpeg, func(dir string) {
		out := filepath.Join(dir, "Sample (2024).mkv")
		// A 1s clip: H.264 video + E-AC3 audio in a Matroska container.
		gen := exec.Command(ffmpeg, "-nostdin", "-loglevel", "error",
			"-f", "lavfi", "-i", "testsrc=duration=1:size=320x240:rate=10",
			"-f", "lavfi", "-i", "sine=frequency=1000:duration=1",
			"-c:v", "libx264", "-preset", "ultrafast",
			"-c:a", "eac3",
			out,
		)
		if outErr, err := gen.CombinedOutput(); err != nil {
			t.Skipf("could not generate E-AC3 fixture: %v: %s", err, outErr)
		}
	})

	client := authedClient(env.srv.URL, env.token)
	movieID := firstMovie(t, client)

	pb, _, err := client.MediaInfoAPI.GetPostedPlaybackInfo(context.Background(), movieID).Execute()
	if err != nil {
		t.Fatalf("PlaybackInfo: %v", err)
	}
	transcodeURL := pb.MediaSources[0].GetTranscodingUrl()
	if transcodeURL == "" {
		t.Fatal("no TranscodingUrl advertised")
	}

	// The TranscodingUrl is relative and already carries the api_key.
	resp, err := http.Get(env.srv.URL + transcodeURL)
	if err != nil {
		t.Fatalf("GET transcode: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "video/mp4" {
		t.Errorf("Content-Type = %q, want video/mp4", ct)
	}
	// Read enough to see the MP4 box structure: a fragmented MP4 begins with an
	// ftyp box ("....ftyp" — size prefix then the type at bytes 4-8).
	head := make([]byte, 12)
	n, _ := io.ReadFull(resp.Body, head)
	if n < 12 || string(head[4:8]) != "ftyp" {
		t.Fatalf("output does not start with an MP4 ftyp box: %q", head[:n])
	}
	// Drain the rest so ffmpeg finishes and the request completes cleanly.
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("draining transcode body: %v", err)
	}
}
