package system

// Image is a component image pinned by the digest of its multi-architecture
// index: one digest serves amd64 and arm64. tools/pin-images.sh rewrites the
// digests in this file from the tags. When Local is true, Digest is a local
// image ID (sha256:...) shared with the running core container.
type Image struct {
	Name   string
	Tag    string // for people; Docker gets the digest
	Digest string
	Local  bool
}

// Ref is the reference Docker pulls and runs.
func (i Image) Ref() string {
	if i.Local {
		return i.Digest
	}
	return i.Name + "@" + i.Digest
}

// String is the image as people read it.
func (i Image) String() string { return i.Name + ":" + i.Tag }

// Images of the system components.
var (
	NATSImage = Image{
		Name:   "nats",
		Tag:    "2.15.3",
		Digest: "sha256:6de28a10aa577754e6075e0471b4c9c700d62effc23ad62574f7302646210493",
	}
	PostgresImage = Image{
		Name:   "pgvector/pgvector",
		Tag:    "0.8.2-pg18",
		Digest: "sha256:42e7f6b4e1eceb02ff14e3e6bc6108bbe259abbe83879dc1845d0da1ddeb555d",
	}
)
