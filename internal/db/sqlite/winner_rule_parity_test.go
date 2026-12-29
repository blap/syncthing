// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package sqlite

import (
	"testing"
	"time"

	"github.com/syncthing/syncthing/lib/protocol"
)

// winnerSide is one of the two competing files, expressed once so that the file
// info and the index row can be built from the same facts.
type winnerSide struct {
	version protocol.Vector
	when    time.Time
	invalid bool
	idx     int64
}

// TestConflictWinnerRuleParity pins the two implementations of "which file wins
// a conflict" against each other. fileRow.Compare is the ordering the index
// actually uses; protocol.FileInfo.WinsConflict has no production callers and
// reads like the specification. Six of these cases agree, which is the
// interesting half: it says the dead function still describes the live rule.
// The remaining four record where the two deliberately differ, so that a change
// to either implementation turns this red instead of quietly leaving two
// different answers in the tree.
func TestConflictWinnerRuleParity(t *testing.T) {
	// Two devices that moved independently, and the same device at two heights.
	vecDev1 := protocol.Vector{Counters: []protocol.Counter{{ID: 1, Value: 2}}}
	vecDev2 := protocol.Vector{Counters: []protocol.Counter{{ID: 2, Value: 2}}}
	vecDev1Low := protocol.Vector{Counters: []protocol.Counter{{ID: 1, Value: 1}}}

	tOld := time.Unix(1000, 0)
	tNew := time.Unix(2000, 0)

	cases := []struct {
		desc            string
		a, b            winnerSide
		db, protoWinner string
	}{
		{
			desc: "concurrent, A has the newer mod time",
			a:    winnerSide{vecDev1, tNew, false, 1},
			b:    winnerSide{vecDev2, tOld, false, 2},
			db:   "A", protoWinner: "A",
		},
		{
			desc: "concurrent, B has the newer mod time",
			a:    winnerSide{vecDev1, tOld, false, 1},
			b:    winnerSide{vecDev2, tNew, false, 2},
			db:   "B", protoWinner: "B",
		},
		{
			desc: "concurrent, equal mod time, device order decides",
			a:    winnerSide{vecDev1, tNew, false, 1},
			b:    winnerSide{vecDev2, tNew, false, 2},
			db:   "A", protoWinner: "A",
		},
		{
			desc: "concurrent, equal mod time, A invalid",
			a:    winnerSide{vecDev1, tNew, true, 1},
			b:    winnerSide{vecDev2, tNew, false, 2},
			db:   "B", protoWinner: "B",
		},
		{
			desc: "concurrent, equal mod time, both invalid",
			a:    winnerSide{vecDev1, tNew, true, 1},
			b:    winnerSide{vecDev2, tNew, true, 2},
			db:   "A", protoWinner: "A",
		},
		{
			// Both rules let invalidity outrank a newer mod time, so this is
			// agreement rather than a second winner rule.
			desc: "concurrent, A invalid although its mod time is newer",
			a:    winnerSide{vecDev1, tNew, true, 1},
			b:    winnerSide{vecDev2, tOld, false, 2},
			db:   "B", protoWinner: "B",
		},
		{
			// The first real divergence: the index returns on the version
			// vector alone in the strictly ordered case and never looks at
			// the local flags, while WinsConflict puts invalidity first.
			desc: "A wins on vector order while being invalid",
			a:    winnerSide{vecDev1, tOld, true, 1},
			b:    winnerSide{vecDev1Low, tNew, false, 2},
			db:   "A", protoWinner: "B",
		},
		{
			desc: "B wins on vector order while being invalid",
			a:    winnerSide{vecDev1Low, tOld, false, 1},
			b:    winnerSide{vecDev1, tNew, true, 2},
			db:   "B", protoWinner: "A",
		},
		{
			// Equal vectors are not a conflict, so the index breaks the tie by
			// device and ignores the mod time that decides WinsConflict.
			desc: "equal vectors, B has the newer mod time and higher device index",
			a:    winnerSide{vecDev1, tOld, false, 1},
			b:    winnerSide{vecDev1, tNew, false, 2},
			db:   "A", protoWinner: "B",
		},
		{
			// The degenerate half of the same branch: with nothing to order on,
			// the dead tie-break requires ConcurrentGreater and therefore
			// refuses to pick either side, while the index always picks one.
			desc: "equal vectors, equal mod time",
			a:    winnerSide{vecDev1, tNew, false, 1},
			b:    winnerSide{vecDev1, tNew, false, 2},
			db:   "A", protoWinner: "none",
		},
	}

	for _, tc := range cases {
		fileA, rowA := winnerPair(tc.a)
		fileB, rowB := winnerPair(tc.b)

		// The comparison is only meaningful if both rules were handed the
		// same facts about the same two files.
		if fileA.ModTime().UnixNano() != rowA.Modified || fileB.ModTime().UnixNano() != rowB.Modified {
			t.Errorf("%s: mod time reached the row at a different resolution than the file info", tc.desc)
			continue
		}
		if fileA.IsInvalid() != rowA.IsInvalid() || fileB.IsInvalid() != rowB.IsInvalid() {
			t.Errorf("%s: invalidity reached the row differently than the file info", tc.desc)
			continue
		}

		dbWinner := "tie"
		switch c := rowA.Compare(rowB); {
		case c < 0:
			dbWinner = "A"
		case c > 0:
			dbWinner = "B"
		}

		aWins, bWins := fileA.WinsConflict(fileB), fileB.WinsConflict(fileA)
		protoWinner := "none"
		switch {
		case aWins && bWins:
			protoWinner = "both"
		case aWins:
			protoWinner = "A"
		case bWins:
			protoWinner = "B"
		}

		if dbWinner != tc.db || protoWinner != tc.protoWinner {
			t.Errorf("%s: got db=%v protocol=%v, expected db=%v protocol=%v",
				tc.desc, dbWinner, protoWinner, tc.db, tc.protoWinner)
		}
	}
}

func winnerPair(s winnerSide) (protocol.FileInfo, fileRow) {
	var flags protocol.FlagLocal
	if s.invalid {
		flags = protocol.FlagLocalUnsupported
	}
	file := protocol.FileInfo{
		Type:       protocol.FileInfoTypeFile,
		Version:    s.version,
		ModifiedS:  s.when.Unix(),
		ModifiedNs: int32(s.when.Nanosecond()),
		Size:       10,
		LocalFlags: flags,
	}
	row := fileRow{
		Version:    dbVector{Vector: s.version},
		DeviceIdx:  s.idx,
		Modified:   s.when.UnixNano(),
		Size:       10,
		LocalFlags: flags,
	}
	return file, row
}
