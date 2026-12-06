// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

// Regression test for audit 6 item C2: sentFolderDownloadState.update must
// not panic when the available block list shrinks between updates.
package model

import (
	"testing"
	"time"

	"github.com/syncthing/syncthing/lib/fs"
	"github.com/syncthing/syncthing/lib/protocol"
)

func TestSentFolderDownloadStateUpdateShrinkingAvailable(t *testing.T) {
	fsys := fs.NewFilesystem(fs.FilesystemTypeBasic, t.TempDir())
	file := protocol.FileInfo{
		Name:    "file.dat",
		Version: protocol.Vector{Counters: []protocol.Counter{{ID: 0, Value: 1}}},
	}

	// First puller: 10 blocks available.
	s1 := newSharedPullerState(file, fsys, "folder", "temp", nil, []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}, false, false, protocol.FileInfo{}, false, false)
	// Second puller, same file/version, same Created, but only 2 blocks
	// available (e.g. reconstructed puller with fewer blocks).
	s2 := newSharedPullerState(file, fsys, "folder", "temp", nil, []int{0, 1}, false, false, protocol.FileInfo{}, false, false)
	s2.created = s1.created
	s1.availableUpdated = time.Unix(1000, 0)
	s2.availableUpdated = time.Unix(2000, 0)

	state := &sentFolderDownloadState{files: make(map[string]*sentFolderFileDownloadState)}

	updates := state.update([]*sharedPullerState{s1})
	if len(updates) != 1 || updates[0].UpdateType != protocol.FileDownloadProgressUpdateTypeAppend || len(updates[0].BlockIndexes) != 10 {
		t.Fatalf("first update unexpected: %+v", updates)
	}

	// Before the fix this panics: slice bounds out of range [10:2].
	updates = state.update([]*sharedPullerState{s2})
	if len(updates) != 2 {
		t.Fatalf("second update: expected Forget+Append, got %+v", updates)
	}
	if updates[0].UpdateType != protocol.FileDownloadProgressUpdateTypeForget {
		t.Fatalf("second update[0]: expected Forget, got %v", updates[0].UpdateType)
	}
	if updates[1].UpdateType != protocol.FileDownloadProgressUpdateTypeAppend || len(updates[1].BlockIndexes) != 2 {
		t.Fatalf("second update[1]: expected Append with 2 blocks, got %+v", updates[1])
	}
	if got := state.files["file.dat"].blockIndexes; len(got) != 2 {
		t.Fatalf("tracked blockIndexes after shrink: %v", got)
	}

	// A repeat update with the same state is a no-op.
	updates = state.update([]*sharedPullerState{s2})
	if len(updates) != 0 {
		t.Fatalf("third update: expected no updates, got %+v", updates)
	}
}
