// Package jellyfin implements metadata.Provider against a peer Jellyfin (or
// Emby) server's public API using only the standard library. It is meant for
// the common deployment where gofin runs alongside an existing Jellyfin server
// that has already curated its library: gofin reuses that server's metadata
// (overview, genres, studios, cast/crew, ratings, premiere date and poster)
// instead of (or in addition to) hitting a remote database like TMDb.
//
// Construct a client with the peer's base URL and an API key
// (Dashboard → API Keys). Searches go through GET /Items with Recursive=true;
// the peer's own ProviderIds (Tmdb/Imdb/Tvdb) are passed through so they remain
// available to gofin, and PosterURL points at the peer's
// /Items/{id}/Images/Primary route.
package jellyfin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gartnera/gofin/internal/metadata"
	"github.com/gartnera/gofin/internal/nfo"
)

// providerName is the metadata.Provider name and the ProviderIDs key gofin
// stamps with the peer's item id (so a downloaded poster is cached under a
// stable name and the peer item can be re-resolved).
const providerName = "Jellyfin"

// itemFields are the extended BaseItemDto fields gofin needs that the peer does
// not return by default. Name/ProductionYear/OfficialRating/CommunityRating/
// PremiereDate come back without being requested.
const itemFields = "Overview,Genres,Studios,People,Taglines,ProviderIds"

// Client is a peer-Jellyfin-backed metadata.Provider.
type Client struct {
	baseURL string // peer base URL, no trailing slash
	apiKey  string
	http    *http.Client
}

// Option configures a Client.
type Option func(*Client)

// WithHTTPClient overrides the HTTP client (tests point it at a stub server).
func WithHTTPClient(h *http.Client) Option {
	return func(c *Client) { c.http = h }
}

// New returns a peer-Jellyfin Client. baseURL is the peer server's address
// (e.g. http://localhost:8097); apiKey is an API key issued by that server.
func New(baseURL, apiKey string, opts ...Option) *Client {
	c := &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		http:    &http.Client{Timeout: 15 * time.Second},
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// Name implements metadata.Provider.
func (c *Client) Name() string { return providerName }

// rawItem mirrors the subset of a Jellyfin BaseItemDto gofin maps.
type rawItem struct {
	ID              string            `json:"Id"`
	Name            string            `json:"Name"`
	Overview        string            `json:"Overview"`
	Taglines        []string          `json:"Taglines"`
	Genres          []string          `json:"Genres"`
	Studios         []rawNamed        `json:"Studios"`
	People          []rawPerson       `json:"People"`
	CommunityRating *float32          `json:"CommunityRating"`
	OfficialRating  string            `json:"OfficialRating"`
	PremiereDate    string            `json:"PremiereDate"`
	ProductionYear  *int32            `json:"ProductionYear"`
	ProviderIds     map[string]string `json:"ProviderIds"`
}

type rawNamed struct {
	Name string `json:"Name"`
}

type rawPerson struct {
	Name string `json:"Name"`
	Role string `json:"Role"`
	Type string `json:"Type"`
}

type itemsResponse struct {
	Items []rawItem `json:"Items"`
}

// MovieSearch implements metadata.Provider.
func (c *Client) MovieSearch(ctx context.Context, title string, year *int32) (metadata.Result, error) {
	return c.search(ctx, "Movie", title, year)
}

// SeriesSearch implements metadata.Provider.
func (c *Client) SeriesSearch(ctx context.Context, name string, year *int32) (metadata.Result, error) {
	return c.search(ctx, "Series", name, year)
}

// search resolves an item of the given Jellyfin item type by title (and
// optional year) via a recursive /Items query, returning the first match.
func (c *Client) search(ctx context.Context, itemType, title string, year *int32) (metadata.Result, error) {
	q := url.Values{
		"searchTerm":       {title},
		"IncludeItemTypes": {itemType},
		"Recursive":        {"true"},
		"Limit":            {"1"},
		"Fields":           {itemFields},
	}
	if year != nil {
		q.Set("years", strconv.Itoa(int(*year)))
	}
	var resp itemsResponse
	if err := c.get(ctx, "/Items", q, &resp); err != nil {
		return metadata.Result{}, err
	}
	if len(resp.Items) == 0 {
		return metadata.Result{}, metadata.ErrNotFound
	}
	return c.mapItem(&resp.Items[0]), nil
}

// mapItem converts a peer BaseItemDto into a normalized metadata.Result. It is
// pure (no I/O) so it can be unit tested against captured JSON fixtures.
func (c *Client) mapItem(it *rawItem) metadata.Result {
	res := metadata.Result{
		Title:           strings.TrimSpace(it.Name),
		Overview:        strings.TrimSpace(it.Overview),
		OfficialRating:  strings.TrimSpace(it.OfficialRating),
		CommunityRating: it.CommunityRating,
		Year:            it.ProductionYear,
	}
	if len(it.Taglines) > 0 {
		res.Tagline = strings.TrimSpace(it.Taglines[0])
	}
	for _, g := range it.Genres {
		if n := strings.TrimSpace(g); n != "" {
			res.Genres = append(res.Genres, n)
		}
	}
	for _, s := range it.Studios {
		if n := strings.TrimSpace(s.Name); n != "" {
			res.Studios = append(res.Studios, n)
		}
	}
	for _, p := range it.People {
		if n := strings.TrimSpace(p.Name); n != "" {
			res.People = append(res.People, nfo.Person{Name: n, Role: strings.TrimSpace(p.Role), Type: strings.TrimSpace(p.Type)})
		}
	}
	if t := parseDate(it.PremiereDate); t != nil {
		res.PremiereDate = t
		if res.Year == nil {
			y := int32(t.Year())
			res.Year = &y
		}
	}
	// Stamp our own id (the peer item id) so the poster caches under a stable
	// name, then pass through the peer's external ids (Tmdb/Imdb/Tvdb) so they
	// stay available to gofin and other providers.
	res.ProviderIDs = metadata.ProviderIDs{providerName: it.ID}
	for k, v := range it.ProviderIds {
		if v = strings.TrimSpace(v); v != "" {
			res.ProviderIDs[k] = v
		}
	}
	if it.ID != "" {
		res.PosterURL = fmt.Sprintf("%s/Items/%s/Images/Primary", c.baseURL, it.ID)
	}
	return res
}

var dateLayouts = []string{time.RFC3339, "2006-01-02T15:04:05.0000000Z", "2006-01-02"}

func parseDate(v string) *time.Time {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	for _, layout := range dateLayouts {
		if t, err := time.Parse(layout, v); err == nil {
			return &t
		}
	}
	return nil
}

// get performs a GET against the peer API, decoding the JSON body into out. The
// API key is sent via the X-Emby-Token header (accepted by both Jellyfin and
// Emby).
func (c *Client) get(ctx context.Context, path string, q url.Values, out any) error {
	u := c.baseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Emby-Token", c.apiKey)
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("jellyfin %s: status %d", path, resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
