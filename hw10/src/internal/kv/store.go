// Package kv is an in-memory, replicated key-value store. One binary runs as a Leader, a Follower,
// or a Leaderless node; see node.go for the HTTP API and replication logic.
package kv

import "sync"

// Version is a logical version number for one key.
//
// C is a counter. N is the ID of the node that wrote the version (the Write Coordinator).
// In Leader-Follower only the Leader writes, so N is always the Leader's ID and C alone orders versions.
// In Leaderless any node can coordinate a write, so two nodes can pick the same C for the same key at
// the same time. N breaks that tie so every node picks the same winner (last-writer-wins on (C, N)).
type Version struct {
	C int64 `json:"c"`
	N int   `json:"n"`
}

// Less reports whether v is older than o.
func (v Version) Less(o Version) bool {
	if v.C != o.C {
		return v.C < o.C
	}
	return v.N < o.N
}

// IsZero reports whether v is the "no value" version.
func (v Version) IsZero() bool { return v.C == 0 && v.N == 0 }

// Entry is one stored value and its version.
type Entry struct {
	Value   string  `json:"value"`
	Version Version `json:"version"`
}

// Store is a thread-safe map from key to the newest Entry this node has seen.
type Store struct {
	mu    sync.Mutex
	data  map[string]Entry
	clock int64 // largest counter seen on this node (a Lamport clock for Leaderless)
}

func NewStore() *Store { return &Store{data: map[string]Entry{}} }

// Get returns the local entry for key.
func (s *Store) Get(key string) (Entry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.data[key]
	return e, ok
}

// NextVersion picks the version for a new write coordinated by node id and stores the value locally,
// in one critical section, so two concurrent writes on the same coordinator never get the same version.
//
// The counter is max(local clock, key's counter) + 1. On the Leader the clock is always >= every key's
// counter, so this is just "one more than anything I've handed out". On a Leaderless node the clock also
// moves forward when replicated writes arrive (Apply), so a new write is newer than anything this node has
// already seen for that key.
func (s *Store) NextVersion(key, value string, id int) Version {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.clock
	if e, ok := s.data[key]; ok && e.Version.C > c {
		c = e.Version.C
	}
	v := Version{C: c + 1, N: id}
	s.clock = v.C
	s.data[key] = Entry{Value: value, Version: v}
	return v
}

// Apply stores a replicated write if it is newer than what we have. Replication messages can arrive out
// of order (two writes replicate in parallel goroutines), so an older version must never overwrite a newer one.
// It returns true if the value was stored.
func (s *Store) Apply(key string, e Entry) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.Version.C > s.clock {
		s.clock = e.Version.C
	}
	if cur, ok := s.data[key]; ok && !cur.Version.Less(e.Version) {
		return false
	}
	s.data[key] = e
	return true
}

// Len returns the number of keys.
func (s *Store) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.data)
}
