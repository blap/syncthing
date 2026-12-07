// Copyright (C) 2019 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package protocol

import (
	"sync"
	"testing"
	"time"

	"github.com/syncthing/syncthing/lib/rand"
)

func TestGetBucketNumbers(t *testing.T) {
	cases := []struct {
		size   int
		bkt    int
		panics bool
	}{
		{size: 1024, bkt: 0},
		{size: MinBlockSize, bkt: 0},
		{size: MinBlockSize + 1, bkt: 1},
		{size: 2*MinBlockSize - 1, bkt: 1},
		{size: 2 * MinBlockSize, bkt: 1},
		{size: 2*MinBlockSize + 1, bkt: 2},
		{size: MaxBlockSize, bkt: len(BlockSizes) - 1},
		{size: MaxBlockSize + 1, panics: true},
	}

	for _, tc := range cases {
		if tc.panics {
			shouldPanic(t, func() { getBucketForLen(tc.size) })
		} else {
			res := getBucketForLen(tc.size)
			if res != tc.bkt {
				t.Errorf("block of size %d should get from bucket %d, not %d", tc.size, tc.bkt, res)
			}
		}
	}
}

func TestPutBucketNumbers(t *testing.T) {
	cases := []struct {
		size   int
		bkt    int
		panics bool
	}{
		{size: 1024, panics: true},
		{size: MinBlockSize, bkt: 0},
		{size: MinBlockSize + 1, panics: true},
		{size: 2 * MinBlockSize, bkt: 1},
		{size: MaxBlockSize, bkt: len(BlockSizes) - 1},
		{size: MaxBlockSize + 1, panics: true},
	}

	for _, tc := range cases {
		if tc.panics {
			shouldPanic(t, func() { putBucketForCap(tc.size) })
		} else {
			res := putBucketForCap(tc.size)
			if res != tc.bkt {
				t.Errorf("block of size %d should put into bucket %d, not %d", tc.size, tc.bkt, res)
			}
		}
	}
}

func TestBufferPoolBoxRecycling(t *testing.T) {
	// sync.Pool.Put randomly drops one in four items when the race
	// detector is enabled (Go source: "Randomly drop x on floor"),
	// so a single Put/Get round-trip is not guaranteed to return
	// the pooled buffer. Each round-trip below is retried until
	// the pool cooperates; a genuine recycling bug fails every
	// attempt. (Disabling GC does not help: the drop is in Put,
	// not in GC.)
	bp := newBufferPool()

	// Round-trip: a Put buffer comes back from Get with the same
	// backing array.
	var bs, bs2 []byte
	for attempt := 0; attempt < 10; attempt++ {
		bs = bp.Get(MinBlockSize)
		for i := range bs {
			bs[i] = 0xAB
		}
		bp.Put(bs)
		bs2 = bp.Get(MinBlockSize)
		if len(bs2) == MinBlockSize && &bs2[0] == &bs[0] {
			break
		}
		// The pool dropped the buffer; hand the fresh one back
		// and try again.
		bp.Put(bs2)
	}
	if len(bs2) != MinBlockSize || &bs2[0] != &bs[0] {
		t.Fatalf("round-tripped buffer differs: len %d, same backing array: %v", len(bs2), &bs2[0] == &bs[0])
	}
	// Get clears a recycled buffer (upstream fix in 604b5e16):
	// the backing array is reused, but the stale contents are not.
	for i := range bs2 {
		if bs2[i] != 0 {
			t.Fatalf("round-tripped buffer was not cleared at %d", i)
		}
	}

	// Hit in a bigger bucket: a buffer Put at 2*MinBlockSize must
	// satisfy a smaller Get, and the recycled box must not alias the
	// live buffer when another Put reuses it.
	var big, small []byte
	for attempt := 0; attempt < 10; attempt++ {
		big = bp.Get(2 * MinBlockSize)
		for i := range big {
			big[i] = 0xCD
		}
		bp.Put(big)
		small = bp.Get(MinBlockSize)
		if len(small) == MinBlockSize && cap(small) == 2*MinBlockSize {
			break
		}
		// Do NOT hand small back to the pool here: it would land
		// in bucket 0 and shadow the bigger bucket on the next
		// attempt's Get, so the loop could never reach it.
	}
	if len(small) != MinBlockSize || cap(small) != 2*MinBlockSize {
		t.Fatalf("expected a %d byte buffer from the bigger bucket, got len %d cap %d", MinBlockSize, len(small), cap(small))
	}
	other := bp.Get(MinBlockSize)
	bp.Put(other)
	// The Put above may have reused the box Get recycled; the live
	// buffer must be untouched by it.
	if len(small) != MinBlockSize || cap(small) != 2*MinBlockSize {
		t.Fatalf("live buffer header changed by another Put: len %d cap %d", len(small), cap(small))
	}
	// small was cleared on Get (upstream fix in 604b5e16); the
	// Put above must not touch the live buffer's contents.
	for i := range small {
		if small[i] != 0 {
			t.Fatalf("live buffer contents changed at %d", i)
		}
	}
	bp.Put(small)
}

func TestStressBufferPool(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}

	const routines = 10
	const runtime = 2 * time.Second

	bp := newBufferPool()
	t0 := time.Now()

	var wg sync.WaitGroup
	fail := make(chan struct{}, routines)
	for range routines {
		wg.Go(func() {
			for time.Since(t0) < runtime {
				blocks := make([][]byte, 10)
				for i := range blocks {
					// Request a block of random size with the range
					// covering smaller-than-min to larger-than-max and
					// everything in between.
					want := rand.Intn(1.5 * MaxBlockSize)
					blocks[i] = bp.Get(want)
					if len(blocks[i]) != want {
						fail <- struct{}{}
						return
					}
				}
				for i := range blocks {
					bp.Put(blocks[i])
				}
			}
		})
	}

	wg.Wait()
	select {
	case <-fail:
		t.Fatal("a block was bad size")
	default:
	}

	t.Log(bp.puts.Load(), bp.skips.Load(), bp.misses.Load(), bp.hits)
	if bp.puts.Load() == 0 || bp.skips.Load() == 0 || bp.misses.Load() == 0 {
		t.Error("didn't exercise some paths")
	}
	var hits int64
	for i := range bp.hits {
		hits += bp.hits[i].Load()
	}
	if hits == 0 {
		t.Error("didn't exercise some paths")
	}
}

func shouldPanic(t *testing.T, fn func()) {
	defer func() {
		if r := recover(); r == nil {
			t.Errorf("did not panic")
		}
	}()

	fn()
}
