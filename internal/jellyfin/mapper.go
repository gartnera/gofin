package jellyfin

import (
	"fmt"
	"strings"

	"github.com/gartnera/gofin/ent"
	"github.com/gartnera/gofin/ent/mediaitem"
	"github.com/gartnera/gofin/internal/nfo"
	"github.com/gartnera/gofin/internal/probe"
	"github.com/google/uuid"
	"github.com/sj14/jellyfin-go/api"
)

// folderKinds are item kinds that act as browsable containers rather than
// playable media.
var folderKinds = map[mediaitem.Kind]bool{
	mediaitem.KindSeries:      true,
	mediaitem.KindSeason:      true,
	mediaitem.KindMusicArtist: true,
	mediaitem.KindMusicAlbum:  true,
}

// IsFolder reports whether items of the given kind are containers.
func IsFolder(k mediaitem.Kind) bool {
	return folderKinds[k]
}

// IsPlayable reports whether items of the given kind have a streamable file.
func IsPlayable(k mediaitem.Kind) bool {
	return !folderKinds[k]
}

// MediaTypeFor returns the Jellyfin MediaType for a playable kind.
func MediaTypeFor(k mediaitem.Kind) api.MediaType {
	switch k {
	case mediaitem.KindAudio:
		return api.MEDIATYPE_AUDIO
	case mediaitem.KindMovie, mediaitem.KindEpisode:
		return api.MEDIATYPE_VIDEO
	default:
		return api.MEDIATYPE_UNKNOWN
	}
}

// MapUser converts an ent.User into a Jellyfin UserDto. The web client reads
// dto.Policy.IsAdministrator to gate admin UI, so we always include a Policy.
func MapUser(u *ent.User, serverID string) api.UserDto {
	dto := api.NewUserDto()
	id := FormatID(u.ID)
	dto.SetId(id)
	dto.SetName(u.Name)
	dto.SetServerId(serverID)
	dto.SetHasPassword(true)
	dto.SetHasConfiguredPassword(true)
	policy := api.NewUserPolicy("", "")
	policy.SetIsAdministrator(u.IsAdmin)
	policy.SetEnableContentDeletion(false)
	policy.SetEnableMediaPlayback(true)
	policy.SetEnableAudioPlaybackTranscoding(false)
	policy.SetEnableVideoPlaybackTranscoding(false)
	policy.SetEnablePlaybackRemuxing(false)
	policy.SetEnableLiveTvManagement(false)
	policy.SetEnableLiveTvAccess(false)
	policy.SetEnableMediaConversion(false)
	dto.SetPolicy(*policy)
	cfg := api.NewUserConfiguration()
	cfg.SetPlayDefaultAudioTrack(true)
	cfg.SetRememberAudioSelections(true)
	cfg.SetRememberSubtitleSelections(true)
	cfg.SetEnableNextEpisodeAutoPlay(true)
	cfg.SetSubtitleMode(api.SUBTITLEPLAYBACKMODE_DEFAULT)
	dto.SetConfiguration(*cfg)
	return *dto
}

// MapItem converts an ent.MediaItem into a Jellyfin BaseItemDto. The item's
// parent edge should be eager-loaded (WithParent) so ParentId is populated.
// ps is the requesting user's play state for the item, or nil.
func MapItem(it *ent.MediaItem, serverID string, ps *ent.PlayState) api.BaseItemDto {
	dto := api.NewBaseItemDto()
	dto.SetId(FormatID(it.ID))
	dto.SetServerId(serverID)
	dto.SetName(it.Name)
	if it.SortName != "" {
		dto.SetSortName(it.SortName)
	}
	kind := api.BaseItemKind(it.Kind)
	dto.SetType(kind)
	dto.SetIsFolder(IsFolder(it.Kind))

	if it.Overview != "" {
		dto.SetOverview(it.Overview)
	}
	if it.Tagline != "" {
		dto.SetTaglines([]string{it.Tagline})
	}
	if len(it.Genres) > 0 {
		dto.SetGenres(it.Genres)
		dto.SetGenreItems(nameGuidPairs(it.Genres))
	}
	if len(it.Studios) > 0 {
		dto.SetStudios(nameGuidPairs(it.Studios))
	}
	if len(it.People) > 0 {
		dto.SetPeople(mapPeople(it.People))
	}
	if it.CommunityRating != nil {
		dto.SetCommunityRating(*it.CommunityRating)
	}
	if it.OfficialRating != "" {
		dto.SetOfficialRating(it.OfficialRating)
	}
	if it.PremiereDate != nil {
		dto.SetPremiereDate(*it.PremiereDate)
	}
	if it.ProductionYear != nil {
		dto.SetProductionYear(*it.ProductionYear)
	}
	if it.IndexNumber != nil {
		dto.SetIndexNumber(*it.IndexNumber)
	}
	if it.IndexNumberEnd != nil {
		dto.SetIndexNumberEnd(*it.IndexNumberEnd)
	}
	if it.ParentIndexNumber != nil {
		dto.SetParentIndexNumber(*it.ParentIndexNumber)
	}
	if it.AlbumArtist != "" {
		dto.SetAlbumArtist(it.AlbumArtist)
		dto.SetArtists([]string{it.AlbumArtist})
		// The album-detail view calls `track.ArtistItems.map(...)` and
		// `track.AlbumArtists.map(...)` unconditionally, so populate both as
		// NameGuidPair so the page doesn't crash before play is available. The
		// Id is left empty when we don't have the artist's row in hand.
		pair := api.NewNameGuidPair()
		pair.SetName(it.AlbumArtist)
		if it.Edges.Parent != nil && it.Edges.Parent.Edges.Parent != nil {
			pair.SetId(FormatID(it.Edges.Parent.Edges.Parent.ID))
		}
		dto.SetArtistItems([]api.NameGuidPair{*pair})
		dto.SetAlbumArtists([]api.NameGuidPair{*pair})
	}
	if it.Edges.Parent != nil {
		dto.SetParentId(FormatID(it.Edges.Parent.ID))
		if it.Kind == mediaitem.KindAudio && it.Edges.Parent.Kind == mediaitem.KindMusicAlbum {
			dto.SetAlbum(it.Edges.Parent.Name)
			dto.SetAlbumId(FormatID(it.Edges.Parent.ID))
		}
	}
	// An item with its own image advertises a Primary tag (the image route serves
	// it by item ID). Otherwise it inherits the nearest ancestor's poster — a
	// series poster for an episode, an album cover for a track — so the client
	// renders a thumbnail instead of a blank tile. Inheritance relies on the
	// parent chain being eager-loaded; it is best-effort when it isn't.
	if it.ImagePath != "" {
		dto.SetImageTags(map[string]string{"Primary": FormatID(it.ID)})
	} else if anc := nearestImageAncestor(it); anc != nil {
		dto.SetParentPrimaryImageItemId(FormatID(anc.ID))
		dto.SetParentPrimaryImageTag(FormatID(anc.ID))
	}
	// The web client's episode and track detail views read the series/album image
	// tags specifically, so surface them when the relevant ancestor carries one.
	switch it.Kind {
	case mediaitem.KindEpisode:
		if series := seriesOf(it); series != nil {
			dto.SetSeriesId(FormatID(series.ID))
			dto.SetSeriesName(series.Name)
			if series.ImagePath != "" {
				dto.SetSeriesPrimaryImageTag(FormatID(series.ID))
			}
		}
		// The episode's direct parent is its Season; the web client keys season
		// navigation and episode grouping off SeasonId/SeasonName.
		if season := it.Edges.Parent; season != nil && season.Kind == mediaitem.KindSeason {
			dto.SetSeasonId(FormatID(season.ID))
			dto.SetSeasonName(season.Name)
		}
	case mediaitem.KindSeason:
		// The season-detail page calls getEpisodes(item.SeriesId, {seasonId:
		// item.Id}); without a SeriesId it requests /Shows/undefined/Episodes and
		// renders no episodes at all. (ParentId is set above but the client uses
		// SeriesId here specifically.)
		if series := seriesOf(it); series != nil {
			dto.SetSeriesId(FormatID(series.ID))
			dto.SetSeriesName(series.Name)
			if series.ImagePath != "" {
				dto.SetSeriesPrimaryImageTag(FormatID(series.ID))
			}
		}
	case mediaitem.KindAudio:
		if it.Edges.Parent != nil && it.Edges.Parent.ImagePath != "" {
			dto.SetAlbumPrimaryImageTag(FormatID(it.Edges.Parent.ID))
		}
	}

	// Reflect the persisted lock state so the web metadata editor shows the
	// "Lock this item" checkbox and per-field locks as they were saved.
	dto.SetLockData(it.LockData)
	if len(it.LockedFields) > 0 {
		fields := make([]api.MetadataField, 0, len(it.LockedFields))
		for _, f := range it.LockedFields {
			fields = append(fields, api.MetadataField(f))
		}
		dto.SetLockedFields(fields)
	}

	if IsPlayable(it.Kind) {
		dto.SetMediaType(MediaTypeFor(it.Kind))
		dto.SetRunTimeTicks(it.RunTimeTicks)
		if it.Path != "" {
			dto.SetPath(it.Path)
		}
		dto.SetMediaSources([]api.MediaSourceInfo{MediaSource(it)})
	}
	dto.SetUserData(UserDataFor(it.ID, it.RunTimeTicks, ps))
	return *dto
}

// nearestImageAncestor walks an item's eager-loaded parent chain and returns
// the closest ancestor that has a poster on disk, or nil if none does (or the
// chain isn't loaded). Used so an episode/track without its own image inherits
// its season/series or album/artist artwork.
func nearestImageAncestor(it *ent.MediaItem) *ent.MediaItem {
	for p := it.Edges.Parent; p != nil; p = p.Edges.Parent {
		if p.ImagePath != "" {
			return p
		}
	}
	return nil
}

// seriesOf returns the Series ancestor of an episode from its eager-loaded
// parent chain (parent is the Season, grandparent the Series), or nil.
func seriesOf(it *ent.MediaItem) *ent.MediaItem {
	for p := it.Edges.Parent; p != nil; p = p.Edges.Parent {
		if p.Kind == mediaitem.KindSeries {
			return p
		}
	}
	return nil
}

// UserDataFor builds the per-user UserItemDataDto for an item. runtimeTicks is
// used to compute the played percentage and may be 0 when unknown.
func UserDataFor(itemID uuid.UUID, runtimeTicks int64, ps *ent.PlayState) api.UserItemDataDto {
	ud := api.NewUserItemDataDto()
	ud.SetItemId(FormatID(itemID))
	if ps == nil {
		ud.SetPlayed(false)
		ud.SetPlaybackPositionTicks(0)
		ud.SetPlayCount(0)
		return *ud
	}
	ud.SetPlayed(ps.Played)
	ud.SetPlaybackPositionTicks(ps.PlaybackPositionTicks)
	ud.SetPlayCount(int32(ps.PlayCount))
	if runtimeTicks > 0 && ps.PlaybackPositionTicks > 0 {
		ud.SetPlayedPercentage(float64(ps.PlaybackPositionTicks) / float64(runtimeTicks) * 100)
	}
	if ps.LastPlayedDate != nil {
		ud.SetLastPlayedDate(*ps.LastPlayedDate)
	}
	return *ud
}

// nameGuidPairs wraps plain names (genres, studios) as NameGuidPair values with
// an empty Id, which the Jellyfin client tolerates when it has no backing row.
func nameGuidPairs(names []string) []api.NameGuidPair {
	out := make([]api.NameGuidPair, 0, len(names))
	for _, n := range names {
		p := api.NewNameGuidPair()
		p.SetName(n)
		out = append(out, *p)
	}
	return out
}

// mapPeople converts stored NFO people into Jellyfin BaseItemPerson values,
// translating the stored kind ("Actor"/"Director"/"Writer") into a PersonKind.
func mapPeople(people []nfo.Person) []api.BaseItemPerson {
	out := make([]api.BaseItemPerson, 0, len(people))
	for _, p := range people {
		bp := api.NewBaseItemPerson()
		bp.SetName(p.Name)
		if p.Role != "" {
			bp.SetRole(p.Role)
		}
		if kind, err := api.NewPersonKindFromValue(p.Type); err == nil {
			bp.SetType(*kind)
		}
		out = append(out, *bp)
	}
	return out
}

// mapStreams converts stored probe streams into Jellyfin MediaStream values.
func mapStreams(streams []probe.Stream) []api.MediaStream {
	out := make([]api.MediaStream, 0, len(streams))
	for _, s := range streams {
		ms := api.NewMediaStream()
		ms.SetIndex(s.Index)
		ms.SetType(api.MediaStreamType(s.Type))
		if s.Codec != "" {
			ms.SetCodec(s.Codec)
		}
		if s.Width > 0 {
			ms.SetWidth(s.Width)
		}
		if s.Height > 0 {
			ms.SetHeight(s.Height)
		}
		if s.Channels > 0 {
			ms.SetChannels(s.Channels)
			if layout := channelLayout(s.Channels); layout != "" {
				ms.SetChannelLayout(layout)
			}
		}
		if s.SampleRate > 0 {
			ms.SetSampleRate(s.SampleRate)
		}
		if s.BitRate > 0 {
			ms.SetBitRate(int32(s.BitRate))
		}
		if s.Language != "" {
			ms.SetLanguage(s.Language)
		}
		ms.SetIsDefault(s.IsDefault)
		if title := streamDisplayTitle(s); title != "" {
			ms.SetDisplayTitle(title)
		}
		out = append(out, *ms)
	}
	return out
}

// streamDisplayTitle builds a human-readable label for a stream, mirroring
// Jellyfin's MediaStream.GetDisplayTitle: a " - " joined list of the stream's
// salient attributes. Without it the web client renders track selectors as
// "undefined".
func streamDisplayTitle(s probe.Stream) string {
	var parts []string
	switch s.Type {
	case "Audio":
		if lang := languageDisplayName(s.Language); lang != "" {
			parts = append(parts, lang)
		}
		if codec := codecDisplayName(s.Codec); codec != "" {
			parts = append(parts, codec)
		}
		if layout := channelLayout(s.Channels); layout != "" {
			parts = append(parts, layout)
		}
	case "Subtitle":
		if lang := languageDisplayName(s.Language); lang != "" {
			parts = append(parts, lang)
		}
		if codec := codecDisplayName(s.Codec); codec != "" {
			parts = append(parts, codec)
		}
		if s.IsDefault {
			parts = append(parts, "Default")
		}
	case "Video":
		if res := videoResolution(s.Height); res != "" {
			parts = append(parts, res)
		}
		if codec := codecDisplayName(s.Codec); codec != "" {
			parts = append(parts, codec)
		}
	}
	return strings.Join(parts, " - ")
}

// channelLayout maps a channel count to its common layout label.
func channelLayout(channels int32) string {
	switch channels {
	case 0:
		return ""
	case 1:
		return "Mono"
	case 2:
		return "Stereo"
	case 6:
		return "5.1"
	case 8:
		return "7.1"
	default:
		return fmt.Sprintf("%d ch", channels)
	}
}

// videoResolution maps a pixel height to its common shorthand (e.g. 1080p).
func videoResolution(height int32) string {
	switch {
	case height <= 0:
		return ""
	case height >= 2160:
		return "4K"
	case height >= 1440:
		return "1440p"
	case height >= 1080:
		return "1080p"
	case height >= 720:
		return "720p"
	case height >= 480:
		return "480p"
	default:
		return fmt.Sprintf("%dp", height)
	}
}

// codecDisplayNames maps ffprobe codec names to friendly labels. Unmapped
// codecs fall back to an upper-cased name.
var codecDisplayNames = map[string]string{
	"aac":               "AAC",
	"ac3":               "Dolby Digital",
	"eac3":              "Dolby Digital+",
	"truehd":            "Dolby TrueHD",
	"dts":               "DTS",
	"flac":              "FLAC",
	"mp3":               "MP3",
	"opus":              "Opus",
	"vorbis":            "Vorbis",
	"pcm_s16le":         "PCM",
	"h264":              "H.264",
	"hevc":              "HEVC",
	"mpeg4":             "MPEG-4",
	"vp9":               "VP9",
	"av1":               "AV1",
	"subrip":            "SRT",
	"srt":               "SRT",
	"ass":               "ASS",
	"hdmv_pgs_subtitle": "PGS",
}

func codecDisplayName(codec string) string {
	if codec == "" {
		return ""
	}
	if name, ok := codecDisplayNames[codec]; ok {
		return name
	}
	return strings.ToUpper(codec)
}

// languageDisplayName maps an ISO-639 language code to its English name.
// "und" (undetermined) and unmapped codes outside the common set fall back to
// the upper-cased code; an empty code yields "".
var languageDisplayNames = map[string]string{
	"eng": "English",
	"spa": "Spanish",
	"fre": "French",
	"fra": "French",
	"ger": "German",
	"deu": "German",
	"ita": "Italian",
	"por": "Portuguese",
	"rus": "Russian",
	"jpn": "Japanese",
	"kor": "Korean",
	"chi": "Chinese",
	"zho": "Chinese",
	"dut": "Dutch",
	"nld": "Dutch",
	"pol": "Polish",
	"swe": "Swedish",
	"nor": "Norwegian",
	"dan": "Danish",
	"fin": "Finnish",
	"ara": "Arabic",
	"hin": "Hindi",
}

func languageDisplayName(lang string) string {
	if lang == "" || lang == "und" {
		return ""
	}
	if name, ok := languageDisplayNames[lang]; ok {
		return name
	}
	return strings.ToUpper(lang)
}

// MediaSource builds the single direct-play MediaSourceInfo for a playable item.
func MediaSource(it *ent.MediaItem) api.MediaSourceInfo {
	ms := api.NewMediaSourceInfo()
	id := FormatID(it.ID)
	ms.SetId(id)
	ms.SetProtocol(api.MEDIAPROTOCOL_FILE)
	if it.Path != "" {
		ms.SetPath(it.Path)
	}
	if it.Container != "" {
		ms.SetContainer(it.Container)
	}
	ms.SetName(it.Name)
	ms.SetRunTimeTicks(it.RunTimeTicks)
	ms.SetIsRemote(false)
	ms.SetSupportsDirectPlay(true)
	ms.SetSupportsDirectStream(true)
	ms.SetSupportsTranscoding(false)
	if len(it.MediaStreams) > 0 {
		ms.SetMediaStreams(mapStreams(it.MediaStreams))
	}
	return *ms
}

// MapLibraryView converts a Library into a CollectionFolder BaseItemDto for the
// /UserViews response.
func MapLibraryView(lib *ent.Library, serverID string) api.BaseItemDto {
	dto := api.NewBaseItemDto()
	dto.SetId(FormatID(lib.ID))
	dto.SetServerId(serverID)
	dto.SetName(lib.Name)
	dto.SetType(api.BASEITEMKIND_COLLECTION_FOLDER)
	dto.SetIsFolder(true)
	switch lib.Type {
	case "movies":
		dto.SetCollectionType(api.COLLECTIONTYPE_MOVIES)
	case "tvshows":
		dto.SetCollectionType(api.COLLECTIONTYPE_TVSHOWS)
	case "music":
		dto.SetCollectionType(api.COLLECTIONTYPE_MUSIC)
	}
	return *dto
}

// QueryResult wraps items in a BaseItemDtoQueryResult. total is the number of
// records available before paging; startIndex is the offset of the first item.
// The SDK serialises a nil Items slice as `omitempty` (i.e. missing), but the
// jellyfin web client reads `.Items.length` unconditionally — so always emit an
// empty array.
func QueryResult(items []api.BaseItemDto, total, startIndex int) api.BaseItemDtoQueryResult {
	if items == nil {
		items = []api.BaseItemDto{}
	}
	res := api.NewBaseItemDtoQueryResult()
	res.SetItems(items)
	res.SetTotalRecordCount(int32(total))
	res.SetStartIndex(int32(startIndex))
	return *res
}
