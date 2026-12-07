package store

import (
	"context"
	"sync"
	"time"
)

// SeqBatcher coalesces concurrent seq requests for the same album on this
// instance into one atomic "ADD k" call on the shared counter.
//
// Without it, a burst of 500 uploads to one album means 500 updates of one
// DynamoDB item, which DynamoDB applies one by one (a hot key). With it, the
// first caller sends ADD 1; callers that arrive while that call is in flight
// wait, and the next call does ADD <number waiting>. The counter returns the
// new value hi, so the batch owns hi-k+1 .. hi and hands them out in arrival
// order. Numbers stay unique and dense across all instances, because every
// range still comes from the same atomic counter.
type SeqBatcher struct {
	add func(ctx context.Context, albumID string, k int64) (hi int64, err error)

	mu     sync.Mutex
	albums map[string]*seqQueue
}

type seqQueue struct {
	waiting  []chan seqResult
	inflight bool
}

type seqResult struct {
	seq int64
	err error
}

func NewSeqBatcher(add func(ctx context.Context, albumID string, k int64) (int64, error)) *SeqBatcher {
	return &SeqBatcher{add: add, albums: map[string]*seqQueue{}}
}

func (b *SeqBatcher) Next(ctx context.Context, albumID string) (int64, error) {
	ch := make(chan seqResult, 1)
	b.mu.Lock()
	q := b.albums[albumID]
	if q == nil {
		q = &seqQueue{}
		b.albums[albumID] = q
	}
	q.waiting = append(q.waiting, ch)
	if !q.inflight {
		q.inflight = true
		go b.flush(albumID, q)
	}
	b.mu.Unlock()

	select {
	case r := <-ch:
		return r.seq, r.err
	case <-ctx.Done():
		// The number may still be assigned; that only leaves a gap,
		// never a duplicate.
		return 0, ctx.Err()
	}
}

func (b *SeqBatcher) flush(albumID string, q *seqQueue) {
	for {
		b.mu.Lock()
		batch := q.waiting
		q.waiting = nil
		if len(batch) == 0 {
			q.inflight = false
			delete(b.albums, albumID)
			b.mu.Unlock()
			return
		}
		b.mu.Unlock()

		k := int64(len(batch))
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		hi, err := b.add(ctx, albumID, k)
		cancel()
		for i, ch := range batch {
			if err != nil {
				ch <- seqResult{err: err}
			} else {
				ch <- seqResult{seq: hi - k + 1 + int64(i)}
			}
		}
	}
}
