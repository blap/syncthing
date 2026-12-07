// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package scanner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"testing"

	"github.com/syncthing/syncthing/lib/protocol"
)

// TestBlocksSizeHint pins the size hint behaviour of Blocks: the returned
// blocks must cover exactly the first sizehint bytes of the input (or all
// of it when the hint is -1 or larger than the input), with hashes computed
// independently here. This guards the manual remaining-byte tracking that
// replaced io.LimitReader.
func TestBlocksSizeHint(t *testing.T) {
	data := bytes.Repeat([]byte("abcdefgh"), (1<<20+123)/8)
	blocksize := 128 << 10
	for _, sizehint := range []int64{
		0,
		1,
		128<<10 - 1,
		128 << 10,
		128<<10 + 1,
		1 << 20,
		1<<20 + 123,
		int64(len(data)),
		int64(len(data)) + 1000,
		-1,
	} {
		limit := sizehint
		if limit < 0 || limit > int64(len(data)) {
			limit = int64(len(data))
		}
		want := blocksFor(t, data[:limit], blocksize)
		got, err := Blocks(context.TODO(), bytes.NewReader(data), blocksize, sizehint, nil)
		if err != nil {
			t.Fatalf("sizehint %d: %v", sizehint, err)
		}
		compareBlocks(t, sizehint, want, got)
	}
}

func blocksFor(t *testing.T, data []byte, blocksize int) []protocol.BlockInfo {
	t.Helper()
	if len(data) == 0 {
		return []protocol.BlockInfo{{
			Offset: 0,
			Size:   0,
			Hash:   SHA256OfNothing,
		}}
	}
	var blocks []protocol.BlockInfo
	for off := 0; off < len(data); off += blocksize {
		end := off + blocksize
		if end > len(data) {
			end = len(data)
		}
		sum := sha256.Sum256(data[off:end])
		blocks = append(blocks, protocol.BlockInfo{
			Offset: int64(off),
			Size:   end - off,
			Hash:   sum[:],
		})
	}
	return blocks
}

func compareBlocks(t *testing.T, sizehint int64, want, got []protocol.BlockInfo) {
	t.Helper()
	if len(want) != len(got) {
		t.Fatalf("sizehint %d: block count want %d, got %d", sizehint, len(want), len(got))
	}
	for i := range want {
		if want[i].Size != got[i].Size || want[i].Offset != got[i].Offset || !bytes.Equal(want[i].Hash, got[i].Hash) {
			t.Fatalf("sizehint %d block %d: want %+v, got %+v", sizehint, i, want[i], got[i])
		}
	}
}
