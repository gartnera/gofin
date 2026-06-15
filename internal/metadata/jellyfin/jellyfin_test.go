package jellyfin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/gartnera/gofin/internal/metadata"
)

const movieJSON = `{
  "Items": [
    {
      "Id": "abc123",
      "Name": "Inception",
      "Overview": "A thief who steals corporate secrets.",
      "Taglines": ["Your mind is the scene of the crime."],
      "Genres": ["Action", "Science Fiction"],
      "Studios": [{"Name": "Legendary Pictures"}, {"Name": ""}],
      "People": [
        {"Name": "Leonardo DiCaprio", "Role": "Cobb", "Type": "Actor"},
        {"Name": "Christopher Nolan", "Type": "Director"}
      ],
      "CommunityRating": 8.4,
      "OfficialRating": "PG-13",
      "PremiereDate": "2010-07-15T00:00:00.0000000Z",
      "ProductionYear": 2010,
      "ProviderIds": {"Tmdb": "27205", "Imdb": "tt1375666"}
    }
  ],
  "TotalRecordCount": 1
}`

func TestMovieSearchMapsItem(t *testing.T) {
	var gotPath, gotToken string
	var gotQuery url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.Query()
		gotToken = r.Header.Get("X-Emby-Token")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(movieJSON))
	}))
	defer srv.Close()

	c := New(srv.URL+"/", "secret-key")
	year := int32(2010)
	res, err := c.MovieSearch(context.Background(), "Inception", &year)
	if err != nil {
		t.Fatalf("MovieSearch: %v", err)
	}

	if gotPath != "/Items" {
		t.Errorf("path = %q, want /Items", gotPath)
	}
	if gotToken != "secret-key" {
		t.Errorf("X-Emby-Token = %q, want secret-key", gotToken)
	}
	if gotQuery.Get("IncludeItemTypes") != "Movie" {
		t.Errorf("IncludeItemTypes = %q, want Movie", gotQuery.Get("IncludeItemTypes"))
	}
	if gotQuery.Get("Recursive") != "true" {
		t.Errorf("Recursive = %q, want true", gotQuery.Get("Recursive"))
	}
	if gotQuery.Get("years") != "2010" {
		t.Errorf("years = %q, want 2010", gotQuery.Get("years"))
	}

	if res.Title != "Inception" {
		t.Errorf("Title = %q", res.Title)
	}
	if res.Overview == "" {
		t.Error("Overview empty")
	}
	if res.Tagline != "Your mind is the scene of the crime." {
		t.Errorf("Tagline = %q", res.Tagline)
	}
	if len(res.Genres) != 2 {
		t.Errorf("Genres = %v, want 2", res.Genres)
	}
	if len(res.Studios) != 1 || res.Studios[0] != "Legendary Pictures" {
		t.Errorf("Studios = %v, want [Legendary Pictures] (empty dropped)", res.Studios)
	}
	if len(res.People) != 2 {
		t.Fatalf("People = %v, want 2", res.People)
	}
	if res.People[0].Name != "Leonardo DiCaprio" || res.People[0].Role != "Cobb" || res.People[0].Type != "Actor" {
		t.Errorf("People[0] = %+v", res.People[0])
	}
	if res.OfficialRating != "PG-13" {
		t.Errorf("OfficialRating = %q", res.OfficialRating)
	}
	if res.CommunityRating == nil || *res.CommunityRating != 8.4 {
		t.Errorf("CommunityRating = %v, want 8.4", res.CommunityRating)
	}
	if res.Year == nil || *res.Year != 2010 {
		t.Errorf("Year = %v, want 2010", res.Year)
	}
	if res.PremiereDate == nil {
		t.Error("PremiereDate nil")
	}
	// The peer's own id is stamped under "Jellyfin"; external ids pass through.
	if res.ProviderIDs["Jellyfin"] != "abc123" {
		t.Errorf("ProviderIDs[Jellyfin] = %q, want abc123", res.ProviderIDs["Jellyfin"])
	}
	if res.ProviderIDs["Tmdb"] != "27205" || res.ProviderIDs["Imdb"] != "tt1375666" {
		t.Errorf("passthrough ids = %v", res.ProviderIDs)
	}
	wantPoster := srv.URL + "/Items/abc123/Images/Primary"
	if res.PosterURL != wantPoster {
		t.Errorf("PosterURL = %q, want %q", res.PosterURL, wantPoster)
	}
}

func TestSeriesSearchUsesSeriesType(t *testing.T) {
	var gotType string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotType = r.URL.Query().Get("IncludeItemTypes")
		w.Write([]byte(`{"Items":[{"Id":"s1","Name":"Firefly"}]}`))
	}))
	defer srv.Close()

	c := New(srv.URL, "k")
	res, err := c.SeriesSearch(context.Background(), "Firefly", nil)
	if err != nil {
		t.Fatalf("SeriesSearch: %v", err)
	}
	if gotType != "Series" {
		t.Errorf("IncludeItemTypes = %q, want Series", gotType)
	}
	if res.Title != "Firefly" {
		t.Errorf("Title = %q", res.Title)
	}
}

func TestSearchNoResultsIsNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"Items":[],"TotalRecordCount":0}`))
	}))
	defer srv.Close()

	c := New(srv.URL, "k")
	_, err := c.MovieSearch(context.Background(), "Nonexistent", nil)
	if err != metadata.ErrNotFound {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestSearchTransportErrorPropagates(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	c := New(srv.URL, "bad-key")
	_, err := c.MovieSearch(context.Background(), "X", nil)
	if err == nil || err == metadata.ErrNotFound {
		t.Errorf("err = %v, want a transport error (not ErrNotFound)", err)
	}
}
