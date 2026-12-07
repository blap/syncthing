// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package sqlite

// Benchmarks and regression tests for the audit-10 database items
// (#1 Update scratch reuse, #2 json_each remote precheck, #4
// DeviceIDFromString cache, #5 manual Scan in needSizeRemote).
// The benchmarks measure B/op and allocs/op only; ns/op is not used
// for ranking on this VM.

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/syncthing/syncthing/internal/timeutil"
	"github.com/syncthing/syncthing/lib/protocol"
)

var remoteDevice43 = protocol.DeviceID{43}

func a10ImplName(i int) string {
	return fmt.Sprintf("file%05d", i)
}

// a10ImplSetupUpdateDB opens a fresh DB with numLocal local files
// (1 block each) and the first 100 of them also announced by remote
// device 43. It returns the DB and the 100-file slices for the local
// and remote RepSame benches.
func a10ImplSetupUpdateDB(b *testing.B, numLocal int) (*DB, []protocol.FileInfo, []protocol.FileInfo) {
	b.Helper()
	db, err := Open(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := db.Close(); err != nil {
			b.Fatal(err)
		}
	})

	for start := 0; start < numLocal; start += 1000 {
		end := min(start+1000, numLocal)
		fs := make([]protocol.FileInfo, 0, end-start)
		for i := start; i < end; i++ {
			fs = append(fs, genFile(a10ImplName(i), 1, 0))
		}
		if err := db.Update(folderID, protocol.LocalDeviceID, fs); err != nil {
			b.Fatal(err)
		}
	}
	// Remote announces the first 100 files, with real sequences.
	fs := make([]protocol.FileInfo, 100)
	for i := range fs {
		fs[i] = genFile(a10ImplName(i), 1, i+1)
	}
	if err := db.Update(folderID, remoteDevice43, fs); err != nil {
		b.Fatal(err)
	}

	local := make([]protocol.FileInfo, 100)
	for i := range local {
		local[i] = genFile(a10ImplName(i), 1, 0)
	}
	remote := make([]protocol.FileInfo, 100)
	for i := range remote {
		remote[i] = genFile(a10ImplName(i), 1, i+1)
	}
	return db, local, remote
}

func BenchmarkA10ImplUpdateLocal100(b *testing.B) {
	db, fs, _ := a10ImplSetupUpdateDB(b, 1000)
	// Warmup: prepares statements and fills the caches the steady
	// state uses.
	for range 3 {
		for i := range fs {
			fs[i].Version = fs[i].Version.Update(42)
		}
		if err := db.Update(folderID, protocol.LocalDeviceID, fs); err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	b.ReportAllocs()
	for range b.N {
		for i := range fs {
			fs[i].Version = fs[i].Version.Update(42)
		}
		if err := db.Update(folderID, protocol.LocalDeviceID, fs); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkA10ImplUpdateRemote100(b *testing.B) {
	db, _, fs := a10ImplSetupUpdateDB(b, 1000)
	for range 3 {
		for i := range fs {
			fs[i].Version = fs[i].Version.Update(42)
			fs[i].Sequence = timeutil.StrictlyMonotonicNanos()
		}
		if err := db.Update(folderID, remoteDevice43, fs); err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	b.ReportAllocs()
	for range b.N {
		for i := range fs {
			fs[i].Version = fs[i].Version.Update(42)
			fs[i].Sequence = timeutil.StrictlyMonotonicNanos()
		}
		if err := db.Update(folderID, remoteDevice43, fs); err != nil {
			b.Fatal(err)
		}
	}
}

// a10ImplSetupGettersDB opens a fresh DB in dir with two local files
// and a remote device 42 announcing two of them, so that
// GetGlobalAvailability sees exactly one remote device.
func a10ImplSetupGettersDB(dir string) (*DB, error) {
	db, err := Open(dir)
	if err != nil {
		return nil, err
	}
	if err := db.Update(folderID, protocol.LocalDeviceID, []protocol.FileInfo{
		genFile("test1", 1, 0),
		genFile("test2", 2, 0),
	}); err != nil {
		return nil, err
	}
	if err := db.Update(folderID, protocol.DeviceID{42}, []protocol.FileInfo{
		genFile("test2", 2, 1),
		genFile("test3", 3, 2),
	}); err != nil {
		return nil, err
	}
	if err := db.SetIndexID(folderID, protocol.DeviceID{42}, protocol.NewIndexID()); err != nil {
		return nil, err
	}
	return db, nil
}

// a10ImplSetupGetters opens a fresh DB with two local files and a
// remote device 42 announcing two of them, so that
// GetGlobalAvailability sees exactly one remote device.
func a10ImplSetupGetters(b *testing.B) *DB {
	b.Helper()
	db, err := a10ImplSetupGettersDB(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := db.Close(); err != nil {
			b.Fatal(err)
		}
	})
	return db
}

func BenchmarkA10ImplGetGlobalAvailability1(b *testing.B) {
	db := a10ImplSetupGetters(b)
	if _, err := db.GetGlobalAvailability(folderID, "test2"); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	b.ReportAllocs()
	for range b.N {
		devs, err := db.GetGlobalAvailability(folderID, "test2")
		if err != nil {
			b.Fatal(err)
		}
		if len(devs) != 1 {
			b.Fatalf("expected 1 device, got %d", len(devs))
		}
	}
}

func BenchmarkA10ImplRemoteSequences1(b *testing.B) {
	db := a10ImplSetupGetters(b)
	if _, err := db.RemoteSequences(folderID); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	b.ReportAllocs()
	for range b.N {
		seqs, err := db.RemoteSequences(folderID)
		if err != nil {
			b.Fatal(err)
		}
		if len(seqs) != 1 {
			b.Fatalf("expected 1 device, got %d", len(seqs))
		}
	}
}

func BenchmarkA10ImplListDevicesForFolder1(b *testing.B) {
	db := a10ImplSetupGetters(b)
	if _, err := db.ListDevicesForFolder(folderID); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	b.ReportAllocs()
	for range b.N {
		devs, err := db.ListDevicesForFolder(folderID)
		if err != nil {
			b.Fatal(err)
		}
		if len(devs) != 1 {
			b.Fatalf("expected 1 device, got %d", len(devs))
		}
	}
}

// a10ImplSetupCountNeedMulti opens a fresh DB where remote device 43
// needs 10 files + 2 dirs + 1 symlink + 1 deleted file: the local
// device announces newer versions of each, and the remote device
// announces older (live) versions.
func a10ImplSetupCountNeedMulti(b *testing.B) *DB {
	b.Helper()
	db, err := Open(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := db.Close(); err != nil {
			b.Fatal(err)
		}
	})

	v1 := protocol.Vector{}.Update(1)
	v2 := protocol.Vector{}.Update(1).Update(1)

	mkLocal := func(name string, typ protocol.FileInfoType, deleted bool) protocol.FileInfo {
		f := genFile(name, 0, 0)
		f.Type = typ
		f.Version = v2
		f.Deleted = deleted
		f.Blocks = nil
		f.Size = 0
		if typ == protocol.FileInfoTypeFile && !deleted {
			f.Blocks = genBlocks(name, 0, 1)
			f.Size = int64(len(f.Blocks)) * blockSize
		}
		return f
	}
	mkRemote := func(name string, typ protocol.FileInfoType, seq int) protocol.FileInfo {
		f := genFile(name, 0, seq)
		f.Type = typ
		f.Version = v1
		f.Blocks = nil
		f.Size = 0
		if typ == protocol.FileInfoTypeFile {
			f.Blocks = genBlocks(name, 0, 1)
			f.Size = int64(len(f.Blocks)) * blockSize
		}
		return f
	}

	var local, remote []protocol.FileInfo
	seq := 0
	for i := range 10 {
		seq++
		name := fmt.Sprintf("needfile%02d", i)
		local = append(local, mkLocal(name, protocol.FileInfoTypeFile, false))
		remote = append(remote, mkRemote(name, protocol.FileInfoTypeFile, seq))
	}
	for i := range 2 {
		seq++
		name := fmt.Sprintf("needdir%02d", i)
		local = append(local, mkLocal(name, protocol.FileInfoTypeDirectory, false))
		remote = append(remote, mkRemote(name, protocol.FileInfoTypeDirectory, seq))
	}
	seq++
	local = append(local, mkLocal("needlink", protocol.FileInfoTypeSymlink, false))
	remote = append(remote, mkRemote("needlink", protocol.FileInfoTypeSymlink, seq))
	seq++
	// Deleted locally (newer version), live remotely: the remote
	// device needs the delete.
	local = append(local, mkLocal("needdel", protocol.FileInfoTypeFile, true))
	remote = append(remote, mkRemote("needdel", protocol.FileInfoTypeFile, seq))

	if err := db.Update(folderID, remoteDevice43, remote); err != nil {
		b.Fatal(err)
	}
	if err := db.Update(folderID, protocol.LocalDeviceID, local); err != nil {
		b.Fatal(err)
	}
	c, err := db.CountNeed(folderID, remoteDevice43)
	if err != nil {
		b.Fatal(err)
	}
	if c.Files != 10 || c.Directories != 2 || c.Symlinks != 1 || c.Deleted != 1 {
		b.Fatalf("unexpected need counts: %+v", c)
	}
	return db
}

func BenchmarkA10ImplCountNeedRemoteMulti(b *testing.B) {
	db := a10ImplSetupCountNeedMulti(b)
	b.ResetTimer()
	b.ReportAllocs()
	for range b.N {
		c, err := db.CountNeed(folderID, remoteDevice43)
		if err != nil {
			b.Fatal(err)
		}
		if c.Files != 10 || c.Directories != 2 || c.Symlinks != 1 || c.Deleted != 1 {
			b.Fatalf("unexpected need counts: %+v", c)
		}
	}
}

// TestA10ImplPrecheckJSONEachCorrect verifies that the json_each form
// of the remote-sequence precheck returns exactly the same
// (sequence, name_idx) set as the old IN-list form, for real
// sequences from the database plus sequences that are absent or
// belong to another device.
func TestA10ImplPrecheckJSONEachCorrect(t *testing.T) {
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	})

	fs := make([]protocol.FileInfo, 100)
	for i := range fs {
		fs[i] = genFile(a10ImplName(i), 1, 1000+i)
	}
	if err := db.Update(folderID, remoteDevice43, fs); err != nil {
		t.Fatal(err)
	}
	// A second device with its own sequences: the precheck must not
	// match these for device 43.
	other := []protocol.FileInfo{genFile("otherfile", 1, 5000)}
	if err := db.Update(folderID, protocol.DeviceID{44}, other); err != nil {
		t.Fatal(err)
	}

	fdb, err := db.getFolderDB(folderID, true)
	if err != nil {
		t.Fatal(err)
	}
	var deviceIdx int64
	if err := fdb.sql.QueryRowx(`SELECT idx FROM devices WHERE device_id = ?`, remoteDevice43.String()).Scan(&deviceIdx); err != nil {
		t.Fatal(err)
	}
	seqs := make([]int64, 0, 102)
	for i := range 100 {
		seqs = append(seqs, int64(1000+i))
	}
	seqs = append(seqs, 999999) // absent from the DB
	seqs = append(seqs, 5000)   // belongs to device 44, not 43

	inList := func(seqs []int64) map[int64]int64 {
		var sb strings.Builder
		sb.WriteString("SELECT remote_sequence, name_idx FROM files WHERE device_idx = ? AND remote_sequence IN (")
		args := make([]any, 0, len(seqs)+1)
		args = append(args, deviceIdx)
		for i, seq := range seqs {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString("?")
			args = append(args, seq)
		}
		sb.WriteString(")")
		rows, err := fdb.sql.Queryx(sb.String(), args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		res := make(map[int64]int64)
		for rows.Next() {
			var seq, nameIdx int64
			if err := rows.Scan(&seq, &nameIdx); err != nil {
				t.Fatal(err)
			}
			res[seq] = nameIdx
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return res
	}
	jsonEach := func(seqs []int64) map[int64]int64 {
		var js []byte
		js = append(js, '[')
		for i, seq := range seqs {
			if i > 0 {
				js = append(js, ',')
			}
			js = strconv.AppendInt(js, seq, 10)
		}
		js = append(js, ']')
		rows, err := fdb.sql.Queryx(`SELECT remote_sequence, name_idx FROM files WHERE device_idx = ? AND remote_sequence IN (SELECT value FROM json_each(?))`, deviceIdx, js)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		res := make(map[int64]int64)
		for rows.Next() {
			var seq, nameIdx int64
			if err := rows.Scan(&seq, &nameIdx); err != nil {
				t.Fatal(err)
			}
			res[seq] = nameIdx
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return res
	}

	want := inList(seqs)
	got := jsonEach(seqs)
	if len(want) != 100 {
		t.Fatalf("IN-list form returned %d rows, expected 100", len(want))
	}
	if len(got) != len(want) {
		t.Fatalf("json_each returned %d rows, IN-list %d", len(got), len(want))
	}
	for seq, nameIdx := range want {
		if got[seq] != nameIdx {
			t.Fatalf("sequence %d: json_each name_idx %d, IN-list %d", seq, got[seq], nameIdx)
		}
	}
}

// TestA10ImplPrecheckChunkBoundary exercises the remote-sequence
// precheck through Update with a 950-file batch (two 900-sequence
// chunks): a sequence already attributed to another name must be
// rejected, while a clean batch and a re-announce of the same name
// with the same sequence must succeed.
func TestA10ImplPrecheckChunkBoundary(t *testing.T) {
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	})

	const victimSeq = 123456789012345678
	if err := db.Update(folderID, remoteDevice43, []protocol.FileInfo{
		genFile("victim", 1, victimSeq),
	}); err != nil {
		t.Fatal(err)
	}

	batch := func(attackerSeq int64, attackerName string) []protocol.FileInfo {
		fs := make([]protocol.FileInfo, 950)
		for i := range fs {
			fs[i] = genFile(fmt.Sprintf("dup%04d", i), 1, 2000+i)
		}
		attacker := genFile(attackerName, 1, 0)
		attacker.Sequence = attackerSeq
		fs[949] = attacker
		return fs
	}

	// Duplicate sequence for a different name: must be rejected.
	if err := db.Update(folderID, remoteDevice43, batch(victimSeq, "attacker")); err == nil {
		t.Error("expected duplicate remote sequence to be rejected")
	}
	// Clean batch of 950 files (two chunks): must succeed.
	if err := db.Update(folderID, remoteDevice43, batch(777777, "clean949")); err != nil {
		t.Fatal("clean 950-file batch:", err)
	}
	// Same name re-announced with the same sequence: must succeed.
	if err := db.Update(folderID, remoteDevice43, batch(victimSeq, "victim")); err != nil {
		t.Fatal("re-announce of victim with same sequence:", err)
	}
}

// TestA10ImplUpdateScratchReuse checks that reusing the Update
// scratch buffers between calls does not corrupt data: batches of
// varying sizes (across the 100-row flush boundary), repeated names
// in one batch, and remote re-announces must all keep the database
// consistent.
func TestA10ImplUpdateScratchReuse(t *testing.T) {
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	})

	// 150 local files: more than one flush, with a repeated name in
	// the same batch (forces the seen-guard flush).
	fs := make([]protocol.FileInfo, 150)
	for i := range fs {
		fs[i] = genFile(a10ImplName(i), 1, 0)
	}
	fs[149] = genFile(a10ImplName(0), 1, 0)
	fs[149].Version = fs[149].Version.Update(42)
	if err := db.Update(folderID, protocol.LocalDeviceID, fs); err != nil {
		t.Fatal(err)
	}
	// A single-file batch, then a 50-file batch, then the same 150
	// again with bumped versions: the reused buffers must cope with
	// shrinking and growing batches.
	if err := db.Update(folderID, protocol.LocalDeviceID, []protocol.FileInfo{genFile("single", 1, 0)}); err != nil {
		t.Fatal(err)
	}
	small := make([]protocol.FileInfo, 50)
	for i := range small {
		small[i] = genFile(a10ImplName(i), 1, 0)
		small[i].Version = small[i].Version.Update(7)
	}
	if err := db.Update(folderID, protocol.LocalDeviceID, small); err != nil {
		t.Fatal(err)
	}
	for i := range fs {
		fs[i].Version = fs[i].Version.Update(9)
	}
	if err := db.Update(folderID, protocol.LocalDeviceID, fs); err != nil {
		t.Fatal(err)
	}

	c, err := db.CountLocal(folderID, protocol.LocalDeviceID)
	if err != nil {
		t.Fatal(err)
	}
	if c.Files != 150 { // 149 distinct names in fs (index 149 repeats file00000) + "single"
		t.Fatalf("expected 150 local files, got %+v", c)
	}
	f, ok, err := db.GetDeviceFile(folderID, protocol.LocalDeviceID, a10ImplName(0))
	if err != nil || !ok {
		t.Fatal("file00000 missing:", err, ok)
	}
	if f.Version.String() != fs[149].Version.String() {
		t.Fatalf("file00000 version %v, expected %v (the repeated-name version)", f.Version, fs[149].Version)
	}

	// Remote side: 150 files with real sequences, then re-announced
	// with fresh sequences.
	rem := make([]protocol.FileInfo, 150)
	for i := range rem {
		rem[i] = genFile(a10ImplName(i), 1, 3000+i)
	}
	if err := db.Update(folderID, remoteDevice43, rem); err != nil {
		t.Fatal(err)
	}
	for i := range rem {
		rem[i].Version = rem[i].Version.Update(11)
		rem[i].Sequence = timeutil.StrictlyMonotonicNanos()
	}
	if err := db.Update(folderID, remoteDevice43, rem); err != nil {
		t.Fatal(err)
	}
	// Empty update must not fail or corrupt the reused buffers.
	if err := db.Update(folderID, protocol.LocalDeviceID, nil); err != nil {
		t.Fatal("empty update:", err)
	}
	if err := db.Update(folderID, protocol.LocalDeviceID, small); err != nil {
		t.Fatal("update after empty update:", err)
	}
}

// TestA10ImplDeviceIDCache checks that the three getters return the
// same results on repeated calls (the second call hits the
// DeviceIDFromString cache) and that an unknown device yields empty
// results.
func TestA10ImplDeviceIDCache(t *testing.T) {
	db, err := a10ImplSetupGettersDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	})

	a1, err := db.GetGlobalAvailability(folderID, "test2")
	if err != nil {
		t.Fatal(err)
	}
	a2, err := db.GetGlobalAvailability(folderID, "test2")
	if err != nil {
		t.Fatal(err)
	}
	if len(a1) != 1 || len(a2) != 1 || a1[0] != a2[0] || a1[0] != (protocol.DeviceID{42}) {
		t.Fatalf("availability mismatch: %v vs %v", a1, a2)
	}
	// No availability for a file only the local device has.
	a0, err := db.GetGlobalAvailability(folderID, "test1")
	if err != nil {
		t.Fatal(err)
	}
	if len(a0) != 0 {
		t.Fatalf("expected no availability, got %v", a0)
	}

	s1, err := db.RemoteSequences(folderID)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := db.RemoteSequences(folderID)
	if err != nil {
		t.Fatal(err)
	}
	if len(s1) != 1 || len(s2) != 1 || s1[protocol.DeviceID{42}] != s2[protocol.DeviceID{42}] {
		t.Fatalf("remote sequences mismatch: %v vs %v", s1, s2)
	}

	d1, err := db.ListDevicesForFolder(folderID)
	if err != nil {
		t.Fatal(err)
	}
	d2, err := db.ListDevicesForFolder(folderID)
	if err != nil {
		t.Fatal(err)
	}
	if len(d1) != 1 || len(d2) != 1 || d1[0] != d2[0] || d1[0] != (protocol.DeviceID{42}) {
		t.Fatalf("devices mismatch: %v vs %v", d1, d2)
	}
}
