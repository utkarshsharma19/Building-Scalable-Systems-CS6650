package store

import (
	"context"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 500 concurrent callers on 3 "instances" (3 batchers sharing one counter)
// must get exactly 1..500 with no duplicates, using far fewer counter calls.
func TestSeqBatcherDenseUnique(t *testing.T) {
	var mu sync.Mutex
	counter := map[string]int64{}
	var calls atomic.Int64
	add := func(_ context.Context, album string, k int64) (int64, error) {
		calls.Add(1)
		time.Sleep(5 * time.Millisecond) // like a DynamoDB round trip
		mu.Lock()
		defer mu.Unlock()
		counter[album] += k
		return counter[album], nil
	}
	batchers := []*SeqBatcher{NewSeqBatcher(add), NewSeqBatcher(add), NewSeqBatcher(add)}
	var got []int64
	var gmu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < 500; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			v, err := batchers[i%3].Next(context.Background(), "A")
			if err != nil {
				t.Error(err)
			}
			gmu.Lock()
			got = append(got, v)
			gmu.Unlock()
		}(i)
	}
	wg.Wait()
	sort.Slice(got, func(i, j int) bool { return got[i] < got[j] })
	for i, v := range got {
		if v != int64(i+1) {
			t.Fatalf("position %d has %d", i, v)
		}
	}
	if calls.Load() >= 500 {
		t.Fatalf("expected batching, got %d counter calls", calls.Load())
	}
	t.Logf("500 seqs with %d counter calls", calls.Load())
}
