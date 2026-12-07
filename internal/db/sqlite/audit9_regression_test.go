// Copyright (C) 2025 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package sqlite

import (
	"fmt"
	"testing"

	"github.com/syncthing/syncthing/lib/protocol"
)

// Regression tests for audit 9 C2: a remote sequence reused for a
// different file name inside one Update, with the two occurrences
// separated by a flush, used to silently delete the first file's row
// (INSERT OR REPLACE conflicting on the (device, remote_sequence)
// unique index), while Update returned nil. The pre-check in Update
// now rejects the whole batch before any row is inserted.

var audit9RemoteDevice = protocol.DeviceID{43}

func audit9RemoteBatch(names []string, seqs []int64) []protocol.FileInfo {
	fs := make([]protocol.FileInfo, len(names))
	for i, name := range names {
		fs[i] = genFile(name, 1, int(seqs[i]))
	}
	return fs
}

func TestAudit9CrossFlushDuplicateRemoteSequence(t *testing.T) {
	t.Parallel()

	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	})

	// 101 remote files: zzx with sequence 5 at index 0 and zzz with
	// sequence 5 at index 100. The 100-row flush boundary sits
	// between them.
	names := make([]string, 101)
	seqs := make([]int64, 101)
	for i := range names {
		names[i] = fmt.Sprintf("f%03d", i)
		seqs[i] = int64(100 + i)
	}
	names[0], seqs[0] = "zzx", 5
	names[100], seqs[100] = "zzz", 5

	if err := db.Update(folderID, audit9RemoteDevice, audit9RemoteBatch(names, seqs)); err == nil {
		t.Fatal("cross-flush duplicate remote sequence should fail")
	}
	// The whole batch is rejected before any row is inserted, so
	// neither file lands; a clean batch still lands afterwards.
	for _, name := range []string{"zzx", "zzz"} {
		if _, ok, err := db.GetDeviceFile(folderID, audit9RemoteDevice, name); err != nil {
			t.Fatal(err)
		} else if ok {
			t.Fatalf("%s should not be present after rejected batch", name)
		}
	}
	if err := db.Update(folderID, audit9RemoteDevice, audit9RemoteBatch([]string{"zzx"}, []int64{5})); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := db.GetDeviceFile(folderID, audit9RemoteDevice, "zzx"); err != nil || !ok {
		t.Fatalf("zzx should be present after clean re-insert: ok=%v err=%v", ok, err)
	}
}

func TestAudit9RepeatNameFlushDuplicateRemoteSequence(t *testing.T) {
	t.Parallel()

	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	})

	// zzx:5, zza:6, zza:7, zzz:5 — the repeated name forces a flush
	// before zzz, same silent deletion before the fix.
	fs := audit9RemoteBatch(
		[]string{"zzx", "zza", "zza", "zzz"},
		[]int64{5, 6, 7, 5},
	)
	if err := db.Update(folderID, audit9RemoteDevice, fs); err == nil {
		t.Fatal("repeat-name-flush duplicate remote sequence should fail")
	}
	if _, ok, err := db.GetDeviceFile(folderID, audit9RemoteDevice, "zzx"); err != nil {
		t.Fatal(err)
	} else if ok {
		t.Fatal("zzx should not be present after rejected batch")
	}
}

func TestAudit9DuplicateRemoteSequenceControls(t *testing.T) {
	t.Parallel()

	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	})

	// Same name re-announced with the same sequence, in a later
	// Update: allowed.
	if err := db.Update(folderID, audit9RemoteDevice, audit9RemoteBatch([]string{"x"}, []int64{5})); err != nil {
		t.Fatal(err)
	}
	if err := db.Update(folderID, audit9RemoteDevice, audit9RemoteBatch([]string{"x"}, []int64{5})); err != nil {
		t.Fatalf("same-name re-announce should be allowed: %v", err)
	}
	if _, ok, err := db.GetDeviceFile(folderID, audit9RemoteDevice, "x"); err != nil || !ok {
		t.Fatalf("x should be present after re-announce: ok=%v err=%v", ok, err)
	}

	// Duplicate in the same flush: must fail loudly.
	names := make([]string, 101)
	seqs := make([]int64, 101)
	for i := range names {
		names[i] = fmt.Sprintf("g%03d", i)
		seqs[i] = int64(1000 + i)
	}
	names[0], seqs[0] = "a", 1500
	names[50], seqs[50] = "b", 1500
	if err := db.Update(folderID, audit9RemoteDevice, audit9RemoteBatch(names, seqs)); err == nil {
		t.Fatal("same-flush duplicate should fail")
	}

	// Small batch duplicate: must fail loudly.
	if err := db.Update(folderID, audit9RemoteDevice, audit9RemoteBatch([]string{"p", "q", "r"}, []int64{11, 12, 11})); err == nil {
		t.Fatal("small-batch duplicate should fail")
	}

	// Cross-batch duplicate: rejected by the pre-check, victim survives.
	if err := db.Update(folderID, audit9RemoteDevice, audit9RemoteBatch([]string{"m"}, []int64{9})); err != nil {
		t.Fatal(err)
	}
	if err := db.Update(folderID, audit9RemoteDevice, audit9RemoteBatch([]string{"n"}, []int64{9})); err == nil {
		t.Fatal("cross-batch duplicate should fail")
	}
	if _, ok, err := db.GetDeviceFile(folderID, audit9RemoteDevice, "m"); err != nil || !ok {
		t.Fatalf("victim m should survive: ok=%v err=%v", ok, err)
	}
}
