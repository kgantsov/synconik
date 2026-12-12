package store

import "github.com/kgantsov/synconik/internal/entity"

// FileEntry pairs a stored file with its relative path key.
type FileEntry struct {
	Path string
	File *entity.File
}

type Store interface {
	// Get returns the value for the given key
	GetFile(path string) (*entity.File, error)
	ExistsFile(path string) (bool, error)
	SaveFile(path string, file *entity.File) error
	DeleteFile(path string) error
	// ListFiles returns every stored file with its relative path.
	ListFiles() ([]FileEntry, error)

	// ClaimFile marks `path` as being uploaded and reports whether this caller
	// got the claim. Atomic, so of several callers racing for the same path
	// exactly one sees true.
	//
	// This exists because a file is only recorded as synced *after* its upload
	// finishes, so for the whole transfer `ExistsFile` still says "no". Every
	// scan tick inside that window used to enqueue the file again, and each
	// upload mints a fresh Iconik asset — one 25 MB frame ended up in the
	// bucket seven times.
	ClaimFile(path string) (bool, error)
	// ReleaseFile drops a claim, so a later pass may retry the path.
	ReleaseFile(path string) error
	// ClearClaims drops every claim. Called at startup: nothing can be in
	// flight in a process that has just begun, so any surviving claim is a
	// leftover from a crash and would otherwise block its file forever.
	ClearClaims() error
}
