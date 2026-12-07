// Copyright (C) 2020 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package model

import (
	"slices"

	"github.com/syncthing/syncthing/lib/config"
	"github.com/syncthing/syncthing/lib/protocol"
	"github.com/syncthing/syncthing/lib/rand"
)

type blockPullReorderer interface {
	Reorder(blocks []protocol.BlockInfo) []protocol.BlockInfo
}

func newBlockPullReorderer(order config.BlockPullOrder, id protocol.DeviceID, otherDevices []protocol.DeviceID) blockPullReorderer {
	switch order {
	case config.BlockPullOrderRandom:
		return randomOrderBlockPullReorderer{}
	case config.BlockPullOrderInOrder:
		return inOrderBlockPullReorderer{}
	case config.BlockPullOrderStandard:
		fallthrough
	default:
		return newStandardBlockPullReorderer(id, otherDevices)
	}
}

type inOrderBlockPullReorderer struct{}

func (inOrderBlockPullReorderer) Reorder(blocks []protocol.BlockInfo) []protocol.BlockInfo {
	return blocks
}

type randomOrderBlockPullReorderer struct{}

func (randomOrderBlockPullReorderer) Reorder(blocks []protocol.BlockInfo) []protocol.BlockInfo {
	// Copy before shuffling: the caller keeps the input in its
	// original order (handleFile passes file.Blocks).
	blocks = append([]protocol.BlockInfo{}, blocks...)
	rand.Shuffle(blocks)
	return blocks
}

type standardBlockPullReorderer struct {
	myIndex int
	count   int
	shuffle func(any) // Used for test
}

func newStandardBlockPullReorderer(id protocol.DeviceID, otherDevices []protocol.DeviceID) *standardBlockPullReorderer {
	allDevices := append(otherDevices, id) //nolint:gocritic
	slices.SortFunc(allDevices, func(a, b protocol.DeviceID) int {
		return a.Compare(b)
	})
	// Find our index
	myIndex := -1
	for i, dev := range allDevices {
		if dev == id {
			myIndex = i
			break
		}
	}
	if myIndex < 0 {
		panic("bug: could not find my own index")
	}
	return &standardBlockPullReorderer{
		myIndex: myIndex,
		count:   len(allDevices),
		shuffle: rand.Shuffle,
	}
}

func (p *standardBlockPullReorderer) Reorder(blocks []protocol.BlockInfo) []protocol.BlockInfo {
	if len(blocks) == 0 {
		return blocks
	}

	// Fast path: when chunking below would yield the identity
	// permutation, return the input unchanged without allocating
	// chunks, indexes or order. With nchunks <= 1 the single chunk
	// is first and order == [0]; with nchunks == 2 and myIndex == 0,
	// indexes == [1] (a shuffle no-op) and order == [0, 1].
	// chunkSize/nchunks mirror chunk() arithmetically.
	nchunks := 1
	if p.count > 0 {
		chunkSize := (len(blocks) + p.count - 1) / p.count
		nchunks = (len(blocks) + chunkSize - 1) / chunkSize
	}
	if nchunks <= 1 || (p.myIndex == 0 && nchunks == 2) {
		return blocks
	}

	chunks := chunk(blocks, p.count)

	// The rest of the chunks we fetch in a random order in whole chunks.
	// Generate chunk index slice and shuffle it
	indexes := make([]int, 0, len(chunks)-1)
	for i := range chunks {
		if i != p.myIndex {
			indexes = append(indexes, i)
		}
	}

	p.shuffle(indexes)

	// Reorder the chunks, with our own chunk first followed by the
	// remaining chunks in the shuffled order.
	order := make([]int, 0, len(chunks))
	if p.myIndex < len(chunks) {
		order = append(order, p.myIndex)
	}
	order = append(order, indexes...)

	// If the permutation is the identity the blocks are already in
	// the desired order: return the input unchanged. Otherwise copy
	// before rotating, as the rotations below mutate the slice in
	// place and the caller keeps the input in its original order
	// (handleFile passes file.Blocks).
	identity := true
	for i, idx := range order {
		if idx != i {
			identity = false
			break
		}
	}
	if identity {
		return blocks
	}
	blocks = append([]protocol.BlockInfo{}, blocks...)
	// Re-slice the chunks onto the copy: chunk boundaries depend only
	// on lengths, which did not change, so no new slice is needed.
	off := 0
	for i := range chunks {
		n := len(chunks[i])
		chunks[i] = blocks[off : off+n]
		off += n
	}

	// Current start offset of each chunk in blocks. Chunk lengths never
	// change, only their positions do.
	starts := make([]int, len(chunks))
	for i := 1; i < len(chunks); i++ {
		starts[i] = starts[i-1] + len(chunks[i-1])
	}

	pos := 0
	for _, idx := range order {
		start := starts[idx]
		if start > pos {
			// Rotate the chunk at [start, start+len) to pos, shifting
			// the chunks in between to the right. Rotation is done in
			// place with the three-reversal trick.
			seg := blocks[pos : start+len(chunks[idx])]
			k := start - pos
			slices.Reverse(seg[:k])
			slices.Reverse(seg[k:])
			slices.Reverse(seg)
			for j := range starts {
				if starts[j] >= pos && starts[j] < start {
					starts[j] += len(chunks[idx])
				}
			}
			starts[idx] = pos
		}
		pos += len(chunks[idx])
	}

	return blocks
}

func chunk(blocks []protocol.BlockInfo, partCount int) [][]protocol.BlockInfo {
	if partCount == 0 {
		return [][]protocol.BlockInfo{blocks}
	}
	count := len(blocks)
	chunkSize := (count + partCount - 1) / partCount
	parts := make([][]protocol.BlockInfo, 0, partCount)
	for i := 0; i < count; i += chunkSize {
		end := min(i+chunkSize, count)
		parts = append(parts, blocks[i:end])
	}
	return parts
}
