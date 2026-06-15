package scanner

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/gartnera/gofin/ent/mediaitem"
	"github.com/gartnera/gofin/internal/db"
	"github.com/gartnera/gofin/internal/probe"
)

// TestScanIgnoresSampleAndExtras checks that a typical scene-release layout —
// a real episode alongside a throwaway sample clip (both in a Sample/ subdir and
// loose in the folder) and an extras directory — indexes only the real episode.
// Indexing the sample used to both create a junk Episode and, because the sample
// filename is lower-cased, spawn a duplicate Series.
func TestScanIgnoresSampleAndExtras(t *testing.T) {
	root := t.TempDir()
	tv := filepath.Join(root, "tv")
	rel := filepath.Join(tv, "Show.Name.S01E01.1080p.WEB-GRP")

	// The real episode.
	writeFile(t, filepath.Join(rel, "Show.Name.S01E01.1080p.WEB-GRP.mkv"))
	// A loose sample clip sitting directly in the release folder (lower-cased,
	// as release tools name them).
	writeFile(t, filepath.Join(rel, "show.name.s01e01.1080p.web-grp.sample.mkv"))
	// A sample clip inside a Sample/ subdirectory.
	writeFile(t, filepath.Join(rel, "Sample", "show.name.s01e01.1080p.web-grp.sample.mkv"))
	// An extras directory that also parses as an episode-ish name.
	writeFile(t, filepath.Join(rel, "Featurettes", "Show.Name.S01E01.Behind.The.Scenes.mkv"))

	ctx := context.Background()
	client, err := db.OpenMemory(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	sc := New(client, WithProber(probe.Noop{}))
	lib, err := sc.EnsureLibrary(ctx, "TV", "tvshows", tv)
	if err != nil {
		t.Fatal(err)
	}
	if err := sc.ScanLibrary(ctx, lib); err != nil {
		t.Fatal(err)
	}

	if got := countKind(t, client, mediaitem.KindSeries); got != 1 {
		t.Errorf("series count = %d, want 1", got)
	}
	if got := countKind(t, client, mediaitem.KindSeason); got != 1 {
		t.Errorf("season count = %d, want 1", got)
	}
	if got := countKind(t, client, mediaitem.KindEpisode); got != 1 {
		t.Errorf("episode count = %d, want 1 (sample/extras must be excluded)", got)
	}

	// The watcher's single-file path must reject the sample/extras too.
	for _, p := range []string{
		filepath.Join(rel, "show.name.s01e01.1080p.web-grp.sample.mkv"),
		filepath.Join(rel, "Sample", "show.name.s01e01.1080p.web-grp.sample.mkv"),
		filepath.Join(rel, "Featurettes", "Show.Name.S01E01.Behind.The.Scenes.mkv"),
	} {
		if err := sc.Index(ctx, lib, p); err != nil {
			t.Fatal(err)
		}
	}
	if got := countKind(t, client, mediaitem.KindEpisode); got != 1 {
		t.Errorf("after single-file Index of sample/extras: episode count = %d, want 1", got)
	}
}

// TestRescanPrunesNowIgnoredSampleRow simulates an upgrade: an older scan
// (before sample exclusion) indexed a sample clip as a real episode. A rescan
// with the current rules must drop the now-ignored sample row — and any folder
// it would otherwise keep alive — without requiring a DB rebuild.
func TestRescanPrunesNowIgnoredSampleRow(t *testing.T) {
	root := t.TempDir()
	tv := filepath.Join(root, "tv")
	rel := filepath.Join(tv, "Show.Name.S01E01.1080p.WEB-GRP")
	real := filepath.Join(rel, "Show.Name.S01E01.1080p.WEB-GRP.mkv")
	sample := filepath.Join(rel, "Sample", "show.name.s01e01.sample.mkv")
	writeFile(t, real)
	writeFile(t, sample)

	ctx := context.Background()
	client, err := db.OpenMemory(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	sc := New(client, WithProber(probe.Noop{}))
	lib, err := sc.EnsureLibrary(ctx, "TV", "tvshows", tv)
	if err != nil {
		t.Fatal(err)
	}
	// Force-index the sample directly, mimicking what the older scanner did
	// before sample exclusion existed.
	sampleInfo, err := os.Stat(sample)
	if err != nil {
		t.Fatal(err)
	}
	if err := sc.indexEpisode(ctx, lib, sample, sampleInfo); err != nil {
		t.Fatal(err)
	}
	if got := countKind(t, client, mediaitem.KindEpisode); got != 1 {
		t.Fatalf("setup: episode count = %d, want 1 (the sample)", got)
	}

	// A full rescan indexes the real file and must prune the now-ignored sample.
	if err := sc.ScanLibrary(ctx, lib); err != nil {
		t.Fatal(err)
	}
	if got := countKind(t, client, mediaitem.KindSeries); got != 1 {
		t.Errorf("series count = %d, want 1", got)
	}
	if got := countKind(t, client, mediaitem.KindEpisode); got != 1 {
		t.Errorf("episode count = %d, want 1 (only the real file)", got)
	}
	ep, err := client.MediaItem.Query().Where(mediaitem.KindEQ(mediaitem.KindEpisode)).Only(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ep.Path != real {
		t.Errorf("surviving episode path = %q, want the real file", ep.Path)
	}
}

// TestScanMergesCaseInsensitiveSeries checks that the same show indexed under
// inconsistently-cased names (e.g. one file's series fragment is lower-cased)
// resolves to a single Series rather than duplicating.
func TestScanMergesCaseInsensitiveSeries(t *testing.T) {
	root := t.TempDir()
	tv := filepath.Join(root, "tv")

	writeFile(t, filepath.Join(tv, "Show Name", "Season 01", "Show Name - S01E01.mkv"))
	writeFile(t, filepath.Join(tv, "show name", "Season 01", "show name - S01E02.mkv"))

	ctx := context.Background()
	client, err := db.OpenMemory(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	sc := New(client, WithProber(probe.Noop{}))
	lib, err := sc.EnsureLibrary(ctx, "TV", "tvshows", tv)
	if err != nil {
		t.Fatal(err)
	}
	if err := sc.ScanLibrary(ctx, lib); err != nil {
		t.Fatal(err)
	}

	if got := countKind(t, client, mediaitem.KindSeries); got != 1 {
		t.Errorf("series count = %d, want 1 (case-variant names must merge)", got)
	}
	if got := countKind(t, client, mediaitem.KindSeason); got != 1 {
		t.Errorf("season count = %d, want 1", got)
	}
	if got := countKind(t, client, mediaitem.KindEpisode); got != 2 {
		t.Errorf("episode count = %d, want 2", got)
	}
}
