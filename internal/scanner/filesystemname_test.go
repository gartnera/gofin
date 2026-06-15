package scanner

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/gartnera/gofin/ent"
	"github.com/gartnera/gofin/ent/filesystemname"
	"github.com/gartnera/gofin/ent/mediaitem"
	"github.com/gartnera/gofin/internal/db"
	"github.com/gartnera/gofin/internal/probe"
)

// seriesByKind returns the single Series row (failing if there isn't exactly
// one), used to assert no duplicate was created.
func onlySeries(t *testing.T, client *ent.Client) *ent.MediaItem {
	t.Helper()
	all, err := client.MediaItem.Query().Where(mediaitem.KindEQ(mediaitem.KindSeries)).All(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 {
		names := make([]string, len(all))
		for i, s := range all {
			names[i] = s.Name
		}
		t.Fatalf("series count = %d %v, want 1", len(all), names)
	}
	return all[0]
}

// TestRescanAfterMetadataRenameDoesNotDuplicate is the core regression: when
// remote enrichment rewrites a Series' display name to an official title, a
// subsequent rescan must still resolve the folder by its on-disk filesystem name
// (the alias) rather than creating a duplicate under the original name.
func TestRescanAfterMetadataRenameDoesNotDuplicate(t *testing.T) {
	root := t.TempDir()
	tv := filepath.Join(root, "tv")
	writeFile(t, filepath.Join(tv, "lioness", "Season 02", "lioness - S02E01.mkv"))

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

	series := onlySeries(t, client)
	// The on-disk name is recorded as a (lower-cased) alias.
	aliases, err := series.QueryFilesystemNames().All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(aliases) != 1 || aliases[0].Name != "lioness" {
		t.Fatalf("aliases = %v, want [lioness]", aliases)
	}

	// Simulate remote enrichment promoting the official, differently-cased title.
	if err := series.Update().SetName("Special Ops: Lioness").Exec(ctx); err != nil {
		t.Fatal(err)
	}

	// Rescan: the folder must resolve via its alias, not duplicate.
	if err := sc.ScanLibrary(ctx, lib); err != nil {
		t.Fatal(err)
	}
	got := onlySeries(t, client)
	if got.ID != series.ID {
		t.Fatalf("rescan created a new Series %s, want reuse of %s", got.ID, series.ID)
	}
	if got.Name != "Special Ops: Lioness" {
		t.Errorf("rescan clobbered the enriched name to %q", got.Name)
	}
	if got := countKind(t, client, mediaitem.KindEpisode); got != 1 {
		t.Errorf("episode count = %d, want 1", got)
	}
}

// TestPruneCascadesAliases checks that pruning a folder drops its FilesystemName
// rows (the ON DELETE CASCADE), leaving no orphans.
func TestPruneCascadesAliases(t *testing.T) {
	root := t.TempDir()
	tv := filepath.Join(root, "tv")
	ep := filepath.Join(tv, "Show", "Season 01", "Show - S01E01.mkv")
	writeFile(t, ep)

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
	if n, _ := client.FilesystemName.Query().Count(ctx); n == 0 {
		t.Fatal("expected FilesystemName rows after scan")
	}

	// Remove every file and rescan so prune drops the now-empty Series/Season.
	if err := os.RemoveAll(filepath.Join(tv, "Show")); err != nil {
		t.Fatal(err)
	}
	if err := sc.ScanLibrary(ctx, lib); err != nil {
		t.Fatal(err)
	}

	if got := countKind(t, client, mediaitem.KindSeries); got != 0 {
		t.Fatalf("series after prune = %d, want 0", got)
	}
	if n, _ := client.FilesystemName.Query().Count(ctx); n != 0 {
		t.Errorf("orphaned FilesystemName rows after prune = %d, want 0", n)
	}
	// Sanity: querying by a now-deleted alias finds nothing.
	if n, _ := client.FilesystemName.Query().Where(filesystemname.NameEQ("show")).Count(ctx); n != 0 {
		t.Errorf("alias 'show' still present = %d, want 0", n)
	}
}
