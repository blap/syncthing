// Copyright (C) 2016 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package protocol

import (
	"fmt"
	"sync"
	"sync/atomic"
)

// Global pool to get buffers from. Initialized in init().
var BufferPool *bufferPool

type bufferPool struct {
	puts   atomic.Int64
	skips  atomic.Int64
	misses atomic.Int64
	pools  []sync.Pool
	boxes  sync.Pool // recycled *[]byte boxes for the bucket pools
	// Small buffers (cap 2048) live in boxes of their own, in a pool
	// separate from boxes: a []byte stored directly in a sync.Pool
	// costs one 24 B allocation per Put (boxing the slice header
	// into the interface), so the 0/0 target needs the same box
	// discipline as the bucket pools. smallBoxes only ever holds
	// empty boxes; small only ever holds boxes filled with a
	// 2048-byte buffer, so a box can never be checked out twice.
	small      sync.Pool // recycled *[]byte boxes holding 2048-byte buffers
	smallBoxes sync.Pool // recycled empty *[]byte boxes for the small pool
	hits       []atomic.Int64
}

func newBufferPool() *bufferPool {
	return &bufferPool{
		pools: make([]sync.Pool, len(BlockSizes)),
		hits:  make([]atomic.Int64, len(BlockSizes)),
	}
}

func (p *bufferPool) Get(size int) []byte {
	// Too big, isn't pooled
	if size > MaxBlockSize {
		p.skips.Add(1)
		return make([]byte, size)
	}

	// Small slices come from the dedicated small pool of 2048-byte
	// buffers, never from the block buckets: handing out a 128 KiB
	// block buffer for a few dozen bytes would waste it, and the
	// small buffers are kept in a separate pool from the bucket
	// carriers (boxes) so a buffer can never be checked out twice.
	if size < MinBlockSize/64 {
		if intf := p.small.Get(); intf != nil {
			box := intf.(*[]byte)
			// Copy the header out of the box before recycling it:
			// the box must never alias a live buffer.
			bs := *box
			p.smallBoxes.Put(box)
			// Clear only the returned [:size]: the caller sees a
			// zeroed slice, and clearing the whole 2048-byte buffer
			// for a few dozen bytes would be pure waste. Contract:
			// only [:len] is zeroed — bytes beyond len may hold
			// stale data, so no caller may read past len (none does;
			// there is no append or reslice to [:cap] on a pooled
			// buffer anywhere in the repo).
			clear(bs[:size])
			return bs[:size]
		}
		p.misses.Add(1)
		// No small buffer available: allocate a 2048-byte buffer
		// (not just size) so it can be reused via the small pool.
		return make([]byte, MinBlockSize/64)[:size]
	}

	// Try the fitting and all bigger pools
	bkt := getBucketForLen(size)
	for j := bkt; j < len(BlockSizes); j++ {
		if intf := p.pools[j].Get(); intf != nil {
			p.hits[j].Add(1)
			box := intf.(*[]byte)
			// Copy the header out of the box before recycling it:
			// the box must never alias a live buffer.
			bs := *box
			p.boxes.Put(box)
			// Clear only the returned [:size]: a reused buffer must
			// not leak stale bytes to the caller (upstream fix in
			// 604b5e16), but clearing the whole bucket capacity for
			// a smaller request is pure waste — e.g. a 4 KiB Get
			// from the 128 KiB bucket. Contract: only [:len] is
			// zeroed — bytes beyond len may hold stale data, so no
			// caller may read past len (none does; there is no
			// append or reslice to [:cap] on a pooled buffer
			// anywhere in the repo).
			clear(bs[:size])
			return bs[:size]
		}
	}

	p.misses.Add(1)

	return make([]byte, BlockSizes[bkt])[:size]
}

// Put makes the given byte slice available again in the global pool.
// You must only Put() slices that were returned by Get().
func (p *bufferPool) Put(bs []byte) {
	// Small buffers (cap 2048) go to the dedicated small pool, before
	// the range check below would discard them for being smaller than
	// MinBlockSize. The buffer travels in a box taken from the
	// small-box pool (never the bucket boxes pool), same discipline
	// as the bucket Put below.
	if cap(bs) == MinBlockSize/64 {
		p.puts.Add(1)
		var box *[]byte
		if intf := p.smallBoxes.Get(); intf != nil {
			box = intf.(*[]byte)
		} else {
			box = new([]byte)
		}
		*box = bs
		p.small.Put(box)
		return
	}

	// Don't buffer slices outside of our pool range
	if cap(bs) > MaxBlockSize || cap(bs) < MinBlockSize {
		p.skips.Add(1)
		return
	}

	p.puts.Add(1)
	bkt := putBucketForCap(cap(bs))
	// Reuse a box instead of taking the address of the parameter: &bs
	// makes the slice header escape to the heap on every Put call,
	// including the early-return path above. A box taken from the pool
	// is freshly filled in here, so it never aliases a live buffer.
	var box *[]byte
	if intf := p.boxes.Get(); intf != nil {
		box = intf.(*[]byte)
	} else {
		box = new([]byte)
	}
	*box = bs
	p.pools[bkt].Put(box)
}

// getBucketForLen returns the bucket where we should get a slice of a
// certain length. Each bucket is guaranteed to hold slices that are
// precisely the block size for that bucket, so if the block size is larger
// than our size we are good.
func getBucketForLen(len int) int {
	for i, blockSize := range BlockSizes {
		if len <= blockSize {
			return i
		}
	}

	panic(fmt.Sprintf("bug: tried to get impossible block len %d", len))
}

// putBucketForCap returns the bucket where we should put a slice of a
// certain capacity. Each bucket is guaranteed to hold slices that are
// precisely the block size for that bucket, so we just find the matching
// one.
func putBucketForCap(cap int) int {
	for i, blockSize := range BlockSizes {
		if cap == blockSize {
			return i
		}
	}

	panic(fmt.Sprintf("bug: tried to put impossible block cap %d", cap))
}
