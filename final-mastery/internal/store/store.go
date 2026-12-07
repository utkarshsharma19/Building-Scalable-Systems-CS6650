// Package store holds album and photo metadata.
// Two implementations: DynamoDB (production) and memory (local tests).
package store

import (
	"context"
	"errors"
)

// Photo status values. Checked literally by ChaosArena.
const (
	StatusProcessing = "processing"
	StatusCompleted  = "completed"
	StatusFailed     = "failed"
)

// ErrGone means the photo record no longer exists (it was deleted).
var ErrGone = errors.New("photo record gone")

type Album struct {
	AlbumID     string `json:"album_id"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Owner       string `json:"owner"`
}

type Photo struct {
	AlbumID string
	PhotoID string
	Seq     int64
	Status  string
	Key     string // object key in blob storage, set when completed
}

type Store interface {
	// PutAlbum creates or replaces an album. created is true if it did not exist before.
	PutAlbum(ctx context.Context, a Album) (created bool, err error)
	// GetAlbum returns nil, nil when the album does not exist.
	GetAlbum(ctx context.Context, albumID string) (*Album, error)
	// ListAlbums returns every album (all storage pages).
	ListAlbums(ctx context.Context) ([]Album, error)

	// NextSeq atomically increments and returns the per-album photo counter.
	NextSeq(ctx context.Context, albumID string) (int64, error)
	PutPhoto(ctx context.Context, p Photo) error
	// GetPhoto returns nil, nil when the photo does not exist.
	GetPhoto(ctx context.Context, albumID, photoID string) (*Photo, error)
	// FinishPhoto moves a photo from processing to completed/failed.
	// Returns ErrGone if the photo was deleted meanwhile.
	FinishPhoto(ctx context.Context, albumID, photoID, status, key string) error
	// DeletePhoto removes the record and returns what was there (nil if nothing).
	DeletePhoto(ctx context.Context, albumID, photoID string) (*Photo, error)
}
