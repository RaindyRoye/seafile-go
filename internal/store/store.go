package store

import "errors"

// Kind is the Seafile object class. Paths mirror the original server layout:
// <root>/<kind>/<repo_id>/<id[:2]>/<id[2:]>.
type Kind string

const (
	Blocks  Kind = "blocks"
	Fs      Kind = "fs"
	Commits Kind = "commits"
)

var (
	// ErrNotFound is returned when an object does not exist.
	ErrNotFound = errors.New("store: object not found")
	// ErrBadID is returned for malformed object ids / repo ids.
	ErrBadID = errors.New("store: malformed id")
)

// Store is the content-addressed object backend. Implementations must be
// idempotent on Put: writing the same id twice is a no-op.
type Store interface {
	Has(kind Kind, repoID, id string) (bool, error)
	Put(kind Kind, repoID, id string, data []byte) error
	Get(kind Kind, repoID, id string) ([]byte, error)
	Size(kind Kind, repoID, id string) (int64, error)
	// Walk enumerates stored object ids of one kind for one repo.
	Walk(kind Kind, repoID string, fn func(id string, size int64) error) error
}
