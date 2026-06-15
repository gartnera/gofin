package scanner

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/gartnera/gofin/ent"
	"github.com/gartnera/gofin/ent/filesystemname"
	"github.com/gartnera/gofin/ent/mediaitem"
	"github.com/gartnera/gofin/internal/db"
	"github.com/gartnera/gofin/internal/metadata"
	"github.com/gartnera/gofin/internal/nfo"
	"github.com/gartnera/gofin/internal/probe"
)

// fakeProvider is a counting metadata.Provider for tests. Its name is "Tmdb" so
// the provider-id key, cache rows and poster filenames match a real run.
type fakeProvider struct {
	mu        sync.Mutex
	name      string // provider name; defaults to "Tmdb" when empty
	movie     int
	series    int
	poster    string            // PosterURL returned for movies
	notFound  map[string]bool   // titles that resolve to ErrNotFound
	transport map[string]bool   // titles that fail with a transport error
	titles    map[string]string // queried name -> official title to return
}

func (f *fakeProvider) Name() string {
	if f.name != "" {
		return f.name
	}
	return "Tmdb"
}

func (f *fakeProvider) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.movie, f.series
}

func (f *fakeProvider) MovieSearch(_ context.Context, title string, _ *int32) (metadata.Result, error) {
	f.mu.Lock()
	f.movie++
	f.mu.Unlock()
	if f.transport[title] {
		return metadata.Result{}, http.ErrServerClosed // any non-ErrNotFound error
	}
	if f.notFound[title] {
		return metadata.Result{}, metadata.ErrNotFound
	}
	return metadata.Result{
		ProviderIDs: metadata.ProviderIDs{f.Name(): "m-" + title},
		Title:       f.titles[title],
		Overview:    "Remote overview of " + title,
		Genres:      []string{"Drama"},
		People:      []nfo.Person{{Name: "Some Actor", Type: "Actor"}},
		PosterURL:   f.poster,
	}, nil
}

func (f *fakeProvider) SeriesSearch(_ context.Context, name string, _ *int32) (metadata.Result, error) {
	f.mu.Lock()
	f.series++
	f.mu.Unlock()
	if f.notFound[name] {
		return metadata.Result{}, metadata.ErrNotFound
	}
	return metadata.Result{
		ProviderIDs: metadata.ProviderIDs{f.Name(): "s-" + name},
		Title:       f.titles[name],
		Overview:    "Remote overview of " + name,
		Genres:      []string{"Sci-Fi"},
	}, nil
}

// drainEnrich processes the enrich queue synchronously until it is empty, so
// tests observe enrichment deterministically without racing the worker.
func (s *Scanner) drainEnrich(ctx context.Context) {
	for {
		select {
		case id := <-s.enrichQ:
			s.enrichItem(ctx, id)
			s.dequeued(id)
		default:
			return
		}
	}
}

func newEnrichScanner(client *ent.Client, prov metadata.Provider, imageDir string) *Scanner {
	return New(client,
		WithProber(probe.Noop{}),
		WithMetadataProvider(prov),
		WithImageCacheDir(imageDir),
		WithMetadataTTL(time.Hour),
	)
}

func movieByName(t *testing.T, client *ent.Client, name string) *ent.MediaItem {
	t.Helper()
	it, err := client.MediaItem.Query().
		Where(mediaitem.KindEQ(mediaitem.KindMovie), mediaitem.NameEQ(name)).
		First(context.Background())
	if err != nil {
		t.Fatalf("query movie %q: %v", name, err)
	}
	return it
}

func TestEnrichFillsAndCachesAcrossDuplicates(t *testing.T) {
	root := t.TempDir()
	// Two distinct files with the same parsed title+year: enrichment must hit
	// the provider once (the second resolves from the persistent cache).
	writeFile(t, filepath.Join(root, "movies", "Inception (2010).mp4"))
	writeFile(t, filepath.Join(root, "movies", "extra", "Inception (2010).mkv"))

	ctx := context.Background()
	client, err := db.OpenMemory(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	prov := &fakeProvider{}
	sc := newEnrichScanner(client, prov, filepath.Join(root, "cache"))
	lib, err := sc.EnsureLibrary(ctx, "Movies", "movies", filepath.Join(root, "movies"))
	if err != nil {
		t.Fatal(err)
	}
	if err := sc.ScanLibrary(ctx, lib); err != nil {
		t.Fatal(err)
	}
	sc.drainEnrich(ctx)

	if m, _ := prov.counts(); m != 1 {
		t.Errorf("MovieSearch calls = %d, want 1 (duplicate title should hit cache)", m)
	}
	movies, err := client.MediaItem.Query().Where(mediaitem.KindEQ(mediaitem.KindMovie)).All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(movies) != 2 {
		t.Fatalf("movie count = %d, want 2", len(movies))
	}
	for _, m := range movies {
		if m.Overview == "" {
			t.Errorf("movie %q: overview not filled", m.Path)
		}
		if m.ProviderIds["Tmdb"] != "m-Inception" {
			t.Errorf("movie %q: provider id = %v, want m-Inception", m.Path, m.ProviderIds)
		}
		if m.MetadataSyncedAt == nil {
			t.Errorf("movie %q: metadata_synced_at not set", m.Path)
		}
	}

	// The marker means the sweep finds nothing more to do.
	sc.sweep(ctx)
	sc.drainEnrich(ctx)
	if m, _ := prov.counts(); m != 1 {
		t.Errorf("after sweep MovieSearch calls = %d, want 1", m)
	}
}

// TestEnrichPromotesMovieTitle checks the official title is promoted onto a
// path-matched Movie whose name is still the filename-derived one.
func TestEnrichPromotesMovieTitle(t *testing.T) {
	root := t.TempDir()
	moviesDir := filepath.Join(root, "movies")
	writeFile(t, filepath.Join(moviesDir, "Blade Runner (1982).mp4"))

	ctx := context.Background()
	client, err := db.OpenMemory(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	prov := &fakeProvider{titles: map[string]string{"Blade Runner": "Blade Runner: The Final Cut"}}
	sc := newEnrichScanner(client, prov, filepath.Join(root, "cache"))
	lib, _ := sc.EnsureLibrary(ctx, "Movies", "movies", moviesDir)
	if err := sc.ScanLibrary(ctx, lib); err != nil {
		t.Fatal(err)
	}
	sc.drainEnrich(ctx)

	if _, err := client.MediaItem.Query().
		Where(mediaitem.KindEQ(mediaitem.KindMovie), mediaitem.NameEQ("Blade Runner: The Final Cut")).
		Only(ctx); err != nil {
		got := movieByName(t, client, "Blade Runner")
		t.Fatalf("movie name not promoted (still %q): %v", got.Name, err)
	}
}

// TestEnrichDoesNotOverrideMovieNFOTitle checks an NFO-supplied movie title
// (unlocked, but not the filename-derived name) is preserved.
func TestEnrichDoesNotOverrideMovieNFOTitle(t *testing.T) {
	root := t.TempDir()
	moviesDir := filepath.Join(root, "movies")
	writeFile(t, filepath.Join(moviesDir, "Blade Runner (1982).mp4"))
	writeFileContent(t, filepath.Join(moviesDir, "Blade Runner (1982).nfo"),
		`<movie><title>Curated Title</title></movie>`)

	ctx := context.Background()
	client, err := db.OpenMemory(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	prov := &fakeProvider{titles: map[string]string{"Curated Title": "Provider Title", "Blade Runner": "Provider Title"}}
	sc := newEnrichScanner(client, prov, filepath.Join(root, "cache"))
	lib, _ := sc.EnsureLibrary(ctx, "Movies", "movies", moviesDir)
	if err := sc.ScanLibrary(ctx, lib); err != nil {
		t.Fatal(err)
	}
	sc.drainEnrich(ctx)

	if m := movieByName(t, client, "Curated Title"); m.Name != "Curated Title" {
		t.Errorf("Name = %q, want NFO title preserved", m.Name)
	}
}

func TestEnrichRespectsNFO(t *testing.T) {
	root := t.TempDir()
	moviesDir := filepath.Join(root, "movies")
	writeFile(t, filepath.Join(moviesDir, "Heat (1995).mp4"))
	// A local NFO supplies the overview; remote must not overwrite it, but may
	// fill the genres the NFO omitted.
	writeFileContent(t, filepath.Join(moviesDir, "Heat (1995).nfo"),
		`<movie><title>Heat</title><plot>Local plot wins</plot></movie>`)

	ctx := context.Background()
	client, err := db.OpenMemory(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	prov := &fakeProvider{}
	sc := newEnrichScanner(client, prov, filepath.Join(root, "cache"))
	lib, _ := sc.EnsureLibrary(ctx, "Movies", "movies", moviesDir)
	if err := sc.ScanLibrary(ctx, lib); err != nil {
		t.Fatal(err)
	}
	sc.drainEnrich(ctx)

	m := movieByName(t, client, "Heat")
	if m.Overview != "Local plot wins" {
		t.Errorf("overview = %q, want local NFO value preserved", m.Overview)
	}
	if len(m.Genres) != 1 || m.Genres[0] != "Drama" {
		t.Errorf("genres = %v, want remote [Drama] (NFO left them empty)", m.Genres)
	}
}

func TestEnrichSkipsLockedItem(t *testing.T) {
	ctx := context.Background()
	client, err := db.OpenMemory(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	prov := &fakeProvider{}
	sc := newEnrichScanner(client, prov, t.TempDir())

	it, err := client.MediaItem.Create().
		SetKind(mediaitem.KindMovie).
		SetName("Locked Movie").
		SetOverview("Keep me").
		SetLockData(true).
		Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sc.enqueueID(it.ID)
	sc.drainEnrich(ctx)

	if m, _ := prov.counts(); m != 0 {
		t.Errorf("MovieSearch calls = %d, want 0 for locked item", m)
	}
	got, _ := client.MediaItem.Get(ctx, it.ID)
	if got.Overview != "Keep me" {
		t.Errorf("overview = %q, want unchanged", got.Overview)
	}
	if got.MetadataSyncedAt == nil {
		t.Error("locked item should be marked synced so it isn't re-swept")
	}
}

func TestEnrichDisabledMakesNoCalls(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "movies", "Alien (1979).mp4"))

	ctx := context.Background()
	client, err := db.OpenMemory(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	// Default scanner: no provider configured.
	sc := New(client, WithProber(probe.Noop{}))
	if sc.metaEnabled {
		t.Fatal("metaEnabled should be false without a provider")
	}
	lib, _ := sc.EnsureLibrary(ctx, "Movies", "movies", filepath.Join(root, "movies"))
	if err := sc.ScanLibrary(ctx, lib); err != nil {
		t.Fatal(err)
	}
	sc.drainEnrich(ctx)

	m := movieByName(t, client, "Alien")
	if len(m.ProviderIds) != 0 {
		t.Errorf("provider ids = %v, want none when disabled", m.ProviderIds)
	}
	if m.MetadataSyncedAt != nil {
		t.Error("metadata_synced_at should be nil when enrichment is disabled")
	}
}

func TestEnrichDownloadsPosterAndLocalWins(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.Write([]byte("JPEGBYTES"))
	}))
	defer srv.Close()

	root := t.TempDir()
	moviesDir := filepath.Join(root, "movies")
	writeFile(t, filepath.Join(moviesDir, "Dune (2021).mp4"))
	// A second movie that already has a local poster sidecar — remote must not
	// override it.
	writeFile(t, filepath.Join(moviesDir, "Arrival (2016).mp4"))
	localPoster := filepath.Join(moviesDir, "Arrival (2016)-poster.jpg")
	writeFileContent(t, localPoster, "localart")

	ctx := context.Background()
	client, err := db.OpenMemory(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	cacheDir := filepath.Join(root, "cache")
	prov := &fakeProvider{poster: srv.URL + "/poster.jpg"}
	sc := newEnrichScanner(client, prov, cacheDir)
	lib, _ := sc.EnsureLibrary(ctx, "Movies", "movies", moviesDir)
	if err := sc.ScanLibrary(ctx, lib); err != nil {
		t.Fatal(err)
	}
	sc.drainEnrich(ctx)

	dune := movieByName(t, client, "Dune")
	if filepath.Dir(dune.ImagePath) != cacheDir {
		t.Errorf("Dune image_path = %q, want a file in the cache dir %q", dune.ImagePath, cacheDir)
	}
	if b, err := os.ReadFile(dune.ImagePath); err != nil || string(b) != "JPEGBYTES" {
		t.Errorf("cached poster contents = %q (err %v), want JPEGBYTES", b, err)
	}

	arrival := movieByName(t, client, "Arrival")
	if arrival.ImagePath != localPoster {
		t.Errorf("Arrival image_path = %q, want local poster %q (local wins)", arrival.ImagePath, localPoster)
	}
	if hits != 1 {
		t.Errorf("poster downloads = %d, want 1 (only Dune; Arrival uses local art)", hits)
	}
}

func TestEnrichNegativeCacheAvoidsRefetch(t *testing.T) {
	ctx := context.Background()
	client, err := db.OpenMemory(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	prov := &fakeProvider{notFound: map[string]bool{"Unknown Film": true}}
	sc := newEnrichScanner(client, prov, t.TempDir())

	it, err := client.MediaItem.Create().
		SetKind(mediaitem.KindMovie).
		SetName("Unknown Film").
		Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sc.enqueueID(it.ID)
	sc.drainEnrich(ctx)

	got, _ := client.MediaItem.Get(ctx, it.ID)
	if got.MetadataSyncedAt == nil {
		t.Error("a definitive not-found should mark the item synced")
	}

	// Force another attempt: the negative cache must prevent a second call.
	if err := got.Update().ClearMetadataSyncedAt().Exec(ctx); err != nil {
		t.Fatal(err)
	}
	sc.enqueueID(it.ID)
	sc.drainEnrich(ctx)
	if m, _ := prov.counts(); m != 1 {
		t.Errorf("MovieSearch calls = %d, want 1 (negative cache should suppress refetch)", m)
	}
}

func TestEnrichTransportErrorIsRetryable(t *testing.T) {
	ctx := context.Background()
	client, err := db.OpenMemory(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	prov := &fakeProvider{transport: map[string]bool{"Flaky": true}}
	sc := newEnrichScanner(client, prov, t.TempDir())

	it, err := client.MediaItem.Create().
		SetKind(mediaitem.KindMovie).
		SetName("Flaky").
		Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sc.enqueueID(it.ID)
	sc.drainEnrich(ctx)

	got, _ := client.MediaItem.Get(ctx, it.ID)
	if got.MetadataSyncedAt != nil {
		t.Error("a transport error must leave the item unsynced so the sweep retries")
	}
	// The sweep should re-enqueue it (still unsynced).
	sc.sweep(ctx)
	sc.drainEnrich(ctx)
	if m, _ := prov.counts(); m != 2 {
		t.Errorf("MovieSearch calls = %d, want 2 (retried after transport error)", m)
	}
}

// staticProvider returns a fixed Result for every search, counting calls. It
// lets a test exercise the multi-provider merge with precise control over which
// fields each provider supplies.
type staticProvider struct {
	name  string
	res   metadata.Result
	err   error
	calls int
}

func (p *staticProvider) Name() string { return p.name }
func (p *staticProvider) MovieSearch(context.Context, string, *int32) (metadata.Result, error) {
	p.calls++
	return p.res, p.err
}
func (p *staticProvider) SeriesSearch(context.Context, string, *int32) (metadata.Result, error) {
	p.calls++
	return p.res, p.err
}

// TestEnrichFirstMatchWins checks that a match on the first provider in the
// chain (the peer Jellyfin server) short-circuits the rest — the later TMDb
// lookup is never made.
func TestEnrichFirstMatchWins(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "movies", "Inception (2010).mp4"))

	ctx := context.Background()
	client, err := db.OpenMemory(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	peer := &staticProvider{name: "Jellyfin", res: metadata.Result{
		ProviderIDs: metadata.ProviderIDs{"Jellyfin": "peer-1", "Imdb": "tt1375666"},
		Overview:    "Overview from peer",
		Genres:      []string{"Action"},
	}}
	tmdb := &staticProvider{name: "Tmdb", res: metadata.Result{
		ProviderIDs: metadata.ProviderIDs{"Tmdb": "27205"},
		Overview:    "Overview from tmdb",
	}}

	sc := New(client,
		WithProber(probe.Noop{}),
		WithMetadataProvider(peer, tmdb),
		WithImageCacheDir(filepath.Join(root, "cache")),
		WithMetadataTTL(time.Hour),
	)
	lib, _ := sc.EnsureLibrary(ctx, "Movies", "movies", filepath.Join(root, "movies"))
	if err := sc.ScanLibrary(ctx, lib); err != nil {
		t.Fatal(err)
	}
	sc.drainEnrich(ctx)

	m := movieByName(t, client, "Inception")
	if m.Overview != "Overview from peer" {
		t.Errorf("Overview = %q, want the peer's value", m.Overview)
	}
	if m.ProviderIds["Tmdb"] != "" {
		t.Errorf("ProviderIds has a Tmdb id %q; TMDb should not have been consulted", m.ProviderIds["Tmdb"])
	}
	if peer.calls != 1 {
		t.Errorf("peer calls = %d, want 1", peer.calls)
	}
	if tmdb.calls != 0 {
		t.Errorf("tmdb calls = %d, want 0 (a peer match short-circuits the chain)", tmdb.calls)
	}
}

// TestEnrichFallsThroughOnNotFound checks the chain advances to the next
// provider when an earlier one has no match.
func TestEnrichFallsThroughOnNotFound(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "movies", "Inception (2010).mp4"))

	ctx := context.Background()
	client, err := db.OpenMemory(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	peer := &staticProvider{name: "Jellyfin", err: metadata.ErrNotFound}
	tmdb := &staticProvider{name: "Tmdb", res: metadata.Result{
		ProviderIDs: metadata.ProviderIDs{"Tmdb": "27205"},
		Overview:    "Overview from tmdb",
	}}

	sc := New(client,
		WithProber(probe.Noop{}),
		WithMetadataProvider(peer, tmdb),
		WithImageCacheDir(filepath.Join(root, "cache")),
		WithMetadataTTL(time.Hour),
	)
	lib, _ := sc.EnsureLibrary(ctx, "Movies", "movies", filepath.Join(root, "movies"))
	if err := sc.ScanLibrary(ctx, lib); err != nil {
		t.Fatal(err)
	}
	sc.drainEnrich(ctx)

	m := movieByName(t, client, "Inception")
	if m.Overview != "Overview from tmdb" {
		t.Errorf("Overview = %q, want TMDb's value after the peer missed", m.Overview)
	}
	if peer.calls != 1 || tmdb.calls != 1 {
		t.Errorf("provider calls: peer=%d tmdb=%d, want 1 each", peer.calls, tmdb.calls)
	}
}

func TestEnrichSeries(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "tv", "Firefly", "Firefly S01E01.mkv"))
	writeFile(t, filepath.Join(root, "tv", "Firefly", "Firefly S01E02.mkv"))

	ctx := context.Background()
	client, err := db.OpenMemory(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	prov := &fakeProvider{}
	sc := newEnrichScanner(client, prov, filepath.Join(root, "cache"))
	lib, _ := sc.EnsureLibrary(ctx, "TV", "tvshows", filepath.Join(root, "tv"))
	if err := sc.ScanLibrary(ctx, lib); err != nil {
		t.Fatal(err)
	}
	sc.drainEnrich(ctx)

	// Two episodes, one series: SeriesSearch must run exactly once.
	if _, srs := prov.counts(); srs != 1 {
		t.Errorf("SeriesSearch calls = %d, want 1", srs)
	}
	series, err := client.MediaItem.Query().Where(mediaitem.KindEQ(mediaitem.KindSeries)).Only(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if series.Overview == "" || series.ProviderIds["Tmdb"] != "s-Firefly" {
		t.Errorf("series not enriched: overview=%q ids=%v", series.Overview, series.ProviderIds)
	}
}

// TestEnrichPromotesOfficialTitle checks that the enricher rewrites the display
// name to the provider's official title when the current name is still the
// filesystem-derived one, while leaving the filesystem alias intact so rescans
// still resolve the folder.
func TestEnrichPromotesOfficialTitle(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "tv", "lioness", "lioness S02E01.mkv"))

	ctx := context.Background()
	client, err := db.OpenMemory(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	prov := &fakeProvider{titles: map[string]string{"lioness": "Special Ops: Lioness"}}
	sc := newEnrichScanner(client, prov, filepath.Join(root, "cache"))
	lib, _ := sc.EnsureLibrary(ctx, "TV", "tvshows", filepath.Join(root, "tv"))
	if err := sc.ScanLibrary(ctx, lib); err != nil {
		t.Fatal(err)
	}
	sc.drainEnrich(ctx)

	series, err := client.MediaItem.Query().Where(mediaitem.KindEQ(mediaitem.KindSeries)).Only(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if series.Name != "Special Ops: Lioness" {
		t.Errorf("Name = %q, want the official title", series.Name)
	}
	// The on-disk alias must survive the rename so rescans still match.
	if ok, _ := series.QueryFilesystemNames().Where(filesystemname.NameEQ("lioness")).Exist(ctx); !ok {
		t.Error("filesystem alias 'lioness' lost after title promotion")
	}
}

// TestEnrichDoesNotOverrideNFOTitle checks that a name set by a local NFO (or a
// user edit) — i.e. a name that is not one of the folder's filesystem aliases —
// is never clobbered by the provider's title.
func TestEnrichDoesNotOverrideNFOTitle(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "tv", "lioness", "lioness S02E01.mkv"))

	ctx := context.Background()
	client, err := db.OpenMemory(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	prov := &fakeProvider{titles: map[string]string{"lioness": "Special Ops: Lioness"}}
	sc := newEnrichScanner(client, prov, filepath.Join(root, "cache"))
	lib, _ := sc.EnsureLibrary(ctx, "TV", "tvshows", filepath.Join(root, "tv"))
	if err := sc.ScanLibrary(ctx, lib); err != nil {
		t.Fatal(err)
	}
	// Simulate a curated display name (as an NFO/user edit would leave it) that
	// is not one of the filesystem aliases.
	series, err := client.MediaItem.Query().Where(mediaitem.KindEQ(mediaitem.KindSeries)).Only(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := series.Update().SetName("My Custom Title").ClearMetadataSyncedAt().Exec(ctx); err != nil {
		t.Fatal(err)
	}
	sc.maybeEnrich(series)
	sc.drainEnrich(ctx)

	got, err := client.MediaItem.Get(ctx, series.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "My Custom Title" {
		t.Errorf("Name = %q, want the curated title preserved", got.Name)
	}
}
