package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// FilesystemName is a normalized, lower-cased name a folder-like MediaItem
// (Series/Season/MusicArtist/MusicAlbum) has been seen under on disk. It is the
// stable identity the scanner matches on when looking up or creating a folder,
// deliberately decoupled from the MediaItem's display `name`: remote enrichment
// may rewrite the display name to an official, differently-cased title, but a
// rescan must still resolve the original on-disk spelling or the folder would
// duplicate. Modelled as its own table (one MediaItem -> many names) so the
// match is a direct indexed lookup rather than a scan over a JSON column.
type FilesystemName struct {
	ent.Schema
}

// Fields of the FilesystemName.
func (FilesystemName) Fields() []ent.Field {
	return []ent.Field{
		// name is already normalized and lower-cased by the scanner
		// (folderNameKey), so equality matching is case-insensitive by
		// construction and needs no collation.
		field.String("name").
			NotEmpty(),
	}
}

// Edges of the FilesystemName.
func (FilesystemName) Edges() []ent.Edge {
	return []ent.Edge{
		// A name is meaningless without its folder. The ON DELETE CASCADE that
		// drops it when the folder is pruned is declared on the owning edge.To in
		// MediaItem (ent reads the referential action from the assoc edge).
		edge.From("owner", MediaItem.Type).
			Ref("filesystem_names").
			Unique().
			Required(),
	}
}

// Indexes of the FilesystemName.
func (FilesystemName) Indexes() []ent.Index {
	return []ent.Index{
		// The hot path: resolve a folder by an on-disk name. Leads with name so
		// the lookup seeks directly even across a large library.
		index.Fields("name"),
		// A folder lists each alias at most once.
		index.Edges("owner").
			Fields("name").
			Unique(),
	}
}
