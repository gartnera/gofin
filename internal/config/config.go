package config

import (
	"fmt"
	"os"

	"gopkg.in/yaml.v3"
)

// Library describes a single type-tagged media folder.
type Library struct {
	Name string `yaml:"name"`
	// Type is one of: movies, tvshows, music.
	Type string `yaml:"type"`
	Path string `yaml:"path"`
}

// Metadata configures optional remote metadata fetching. When Enabled is false
// (the default) gofin makes no outbound network calls and relies solely on local
// filename/NFO/artwork sources. One or more providers may be configured; when
// several are, they form a chain consulted in the order documented on Providers
// — each fills only the gaps the earlier ones (and local NFO/locks) left.
type Metadata struct {
	Enabled bool `yaml:"enabled"`
	// TMDbToken is a TMDb v4 read-access token. Set it to enable the TMDb
	// provider; at least one provider is required when Enabled.
	TMDbToken string `yaml:"tmdb_token"`
	// Jellyfin, when set, enables a peer Jellyfin/Emby server as a metadata
	// provider (for running gofin alongside an existing server).
	Jellyfin *JellyfinProvider `yaml:"jellyfin"`
	// CacheDir is where downloaded posters are cached on disk.
	CacheDir string `yaml:"cache_dir"`
	// TTLDays is how long a cached remote response is considered fresh.
	TTLDays int `yaml:"ttl_days"`
}

// JellyfinProvider configures a peer Jellyfin/Emby server consulted for
// metadata. Both fields are required when the block is present.
type JellyfinProvider struct {
	// URL is the peer server's base address, e.g. http://localhost:8097.
	URL string `yaml:"url"`
	// APIKey is an API key issued by the peer (Dashboard → API Keys).
	APIKey string `yaml:"api_key"`
}

// Providers reports whether any metadata provider is configured. Used by
// validation to require at least one when metadata is enabled.
func (m Metadata) hasProvider() bool {
	return m.TMDbToken != "" || m.Jellyfin != nil
}

// Watch tunes the filesystem watcher that keeps the index live. Its defaults
// bound the number of inotify watches on large libraries (Linux enforces
// fs.inotify.max_user_watches): container directories are always watched so new
// folders are detected, but individual leaf directories (a movie folder, a
// season, an album) get a watch only when recently modified.
type Watch struct {
	// WindowDays is the recency window for watching a leaf directory at startup:
	// only leaves modified within this many days are watched. 0 watches every
	// directory (the pre-windowing behaviour). Omitted defaults to 7.
	WindowDays *int `yaml:"window_days"`
	// RescanHours is the interval of a periodic full rescan that heals drift in
	// directories the window left unwatched (e.g. a file replaced in an old movie
	// folder). 0 disables it. Omitted defaults to 24.
	RescanHours *int `yaml:"rescan_hours"`
}

// Transcoding configures on-the-fly transcoding for browser playback of media
// whose codecs/container a browser can't direct-play (E-AC3/AC3/DTS audio, HEVC
// video, Matroska, ...). It requires an ffmpeg binary; when ffmpeg can't be
// found the feature is logged as disabled and the server falls back to direct
// play only.
type Transcoding struct {
	// Enabled toggles transcoding. Defaults to true; set false to advertise
	// direct play only even when ffmpeg is present.
	Enabled *bool `yaml:"enabled"`
	// FFmpegPath overrides the ffmpeg binary name/path (default: "ffmpeg",
	// resolved on PATH).
	FFmpegPath string `yaml:"ffmpeg_path"`
	// AllowVideoReencode permits re-encoding the video stream to H.264 when the
	// source video codec isn't browser-playable (HEVC/VC1/...). Defaults to true.
	// Set false to only ever copy/remux video (and re-encode audio): items whose
	// video would need re-encoding are left as direct play instead of burning CPU
	// on a live video encode.
	AllowVideoReencode *bool `yaml:"allow_video_reencode"`
}

// Config is the gofin server configuration loaded from YAML.
type Config struct {
	ServerName string      `yaml:"server_name"`
	Listen     string      `yaml:"listen"`
	Database   string      `yaml:"database"`
	WebRoot    string      `yaml:"web_root"`
	Libraries  []Library   `yaml:"libraries"`
	Metadata   Metadata    `yaml:"metadata"`
	Watch      Watch       `yaml:"watch"`
	Transcode  Transcoding `yaml:"transcoding"`
	// QuickConnect toggles Quick Connect login. Enabled by default; set to false
	// to advertise it as disabled and reject the handshake endpoints.
	QuickConnect *bool `yaml:"quick_connect"`
	// Discovery toggles the UDP client auto-discovery responder (port 7359).
	// Enabled by default; set to false to stop answering discovery broadcasts.
	Discovery *bool `yaml:"discovery"`
}

// QuickConnectEnabled reports whether Quick Connect is enabled, defaulting to
// true when the config omits the field.
func (c *Config) QuickConnectEnabled() bool {
	return c.QuickConnect == nil || *c.QuickConnect
}

// DiscoveryEnabled reports whether the UDP auto-discovery responder is enabled,
// defaulting to true when the config omits the field.
func (c *Config) DiscoveryEnabled() bool {
	return c.Discovery == nil || *c.Discovery
}

// TranscodingEnabled reports whether on-the-fly transcoding is enabled,
// defaulting to true when the config omits the field.
func (c *Config) TranscodingEnabled() bool {
	return c.Transcode.Enabled == nil || *c.Transcode.Enabled
}

// FFmpegPath returns the ffmpeg binary name/path, defaulting to "ffmpeg".
func (c *Config) FFmpegPath() string {
	if c.Transcode.FFmpegPath != "" {
		return c.Transcode.FFmpegPath
	}
	return "ffmpeg"
}

// VideoReencodeAllowed reports whether video may be re-encoded to H.264,
// defaulting to true when the config omits the field.
func (c *Config) VideoReencodeAllowed() bool {
	return c.Transcode.AllowVideoReencode == nil || *c.Transcode.AllowVideoReencode
}

// WatchWindowDays returns the leaf-directory recency window in days, defaulting
// to DefaultWatchWindowDays when the config omits it (an explicit 0 means watch
// every directory).
func (c *Config) WatchWindowDays() int {
	if c.Watch.WindowDays == nil {
		return DefaultWatchWindowDays
	}
	return *c.Watch.WindowDays
}

// WatchRescanHours returns the periodic full-rescan interval in hours,
// defaulting to DefaultWatchRescanHours when the config omits it (an explicit 0
// disables the periodic rescan).
func (c *Config) WatchRescanHours() int {
	if c.Watch.RescanHours == nil {
		return DefaultWatchRescanHours
	}
	return *c.Watch.RescanHours
}

// Default values applied when a field is omitted from the YAML file.
const (
	DefaultServerName   = "gofin"
	DefaultListen       = ":8096"
	DefaultDatabase     = "gofin.db"
	DefaultMetaCacheDir = "metadata-cache"
	DefaultMetaTTLDays  = 14
	// DefaultWatchWindowDays is the leaf-directory watch recency window applied
	// when watch.window_days is omitted.
	DefaultWatchWindowDays = 7
	// DefaultWatchRescanHours is the periodic full-rescan interval applied when
	// watch.rescan_hours is omitted.
	DefaultWatchRescanHours = 24
)

// Load reads and validates a YAML config file from path.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var c Config
	if err := yaml.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	c.applyDefaults()
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) applyDefaults() {
	if c.ServerName == "" {
		c.ServerName = DefaultServerName
	}
	if c.Listen == "" {
		c.Listen = DefaultListen
	}
	if c.Database == "" {
		c.Database = DefaultDatabase
	}
	if c.Metadata.CacheDir == "" {
		c.Metadata.CacheDir = DefaultMetaCacheDir
	}
	if c.Metadata.TTLDays == 0 {
		c.Metadata.TTLDays = DefaultMetaTTLDays
	}
}

func (c *Config) validate() error {
	valid := map[string]bool{"movies": true, "tvshows": true, "music": true}
	for i, lib := range c.Libraries {
		if lib.Name == "" {
			return fmt.Errorf("library %d: name is required", i)
		}
		if lib.Path == "" {
			return fmt.Errorf("library %q: path is required", lib.Name)
		}
		if !valid[lib.Type] {
			return fmt.Errorf("library %q: type must be movies, tvshows or music (got %q)", lib.Name, lib.Type)
		}
	}
	if c.Metadata.Enabled && !c.Metadata.hasProvider() {
		return fmt.Errorf("metadata.enabled requires at least one provider (set metadata.tmdb_token and/or metadata.jellyfin)")
	}
	if j := c.Metadata.Jellyfin; j != nil {
		if j.URL == "" {
			return fmt.Errorf("metadata.jellyfin.url is required")
		}
		if j.APIKey == "" {
			return fmt.Errorf("metadata.jellyfin.api_key is required")
		}
	}
	return nil
}
