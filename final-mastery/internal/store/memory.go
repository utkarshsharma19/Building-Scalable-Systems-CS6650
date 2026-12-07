package store

import (
	"context"
	"sort"
	"sync"
)

// Memory is an in-process Store for local runs and tests.
type Memory struct {
	mu       sync.Mutex
	albums   map[string]Album
	photos   map[string]Photo // key: album/photo
	counters map[string]int64
}

func NewMemory() *Memory {
	return &Memory{albums: map[string]Album{}, photos: map[string]Photo{}, counters: map[string]int64{}}
}

func pk(albumID, photoID string) string { return albumID + "/" + photoID }

func (m *Memory) PutAlbum(_ context.Context, a Album) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, existed := m.albums[a.AlbumID]
	m.albums[a.AlbumID] = a
	return !existed, nil
}

func (m *Memory) GetAlbum(_ context.Context, id string) (*Album, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.albums[id]
	if !ok {
		return nil, nil
	}
	return &a, nil
}

func (m *Memory) ListAlbums(_ context.Context) ([]Album, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Album, 0, len(m.albums))
	for _, a := range m.albums {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AlbumID < out[j].AlbumID })
	return out, nil
}

func (m *Memory) NextSeq(_ context.Context, albumID string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.counters[albumID]++
	return m.counters[albumID], nil
}

func (m *Memory) PutPhoto(_ context.Context, p Photo) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.photos[pk(p.AlbumID, p.PhotoID)] = p
	return nil
}

func (m *Memory) GetPhoto(_ context.Context, albumID, photoID string) (*Photo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.photos[pk(albumID, photoID)]
	if !ok {
		return nil, nil
	}
	return &p, nil
}

func (m *Memory) FinishPhoto(_ context.Context, albumID, photoID, status, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.photos[pk(albumID, photoID)]
	if !ok || p.Status != StatusProcessing {
		return ErrGone
	}
	p.Status, p.Key = status, key
	m.photos[pk(albumID, photoID)] = p
	return nil
}

func (m *Memory) DeletePhoto(_ context.Context, albumID, photoID string) (*Photo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.photos[pk(albumID, photoID)]
	if !ok {
		return nil, nil
	}
	delete(m.photos, pk(albumID, photoID))
	return &p, nil
}
