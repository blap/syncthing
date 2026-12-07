// Copyright (C) 2025 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package sqlite

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/jmoiron/sqlx"
	"github.com/syncthing/syncthing/internal/db"
	"github.com/syncthing/syncthing/internal/gen/bep"
	"github.com/syncthing/syncthing/internal/gen/dbproto"
	"github.com/syncthing/syncthing/internal/slogutil"
	"github.com/syncthing/syncthing/lib/osutil"
	"github.com/syncthing/syncthing/lib/protocol"
	"google.golang.org/protobuf/proto"
)

const (
	// Arbitrarily chosen values for checkpoint frequency....
	updatePointsPerFile   = 100
	updatePointsPerBlock  = 1
	updatePointsThreshold = 250_000
)

// wireBlockListPool reuses the []*bep.BlockInfo slices (and the
// *bep.BlockInfo elements in them) used to marshal blocklists in Update,
// avoiding one allocation per block. proto.Marshal copies the bytes out,
// so a slice and its elements may be reused once Marshal has returned;
// every element is fully overwritten before the next use. The pool is
// package level so it persists across Update calls; a pool created
// inside Update would be discarded on every call and reuse nothing.
var wireBlockListPool = sync.Pool{
	New: func() any { return make([]*bep.BlockInfo, 0, 512) },
}

func (s *folderDB) Update(device protocol.DeviceID, fs []protocol.FileInfo, options db.UpdateOptions) error {
	s.updateLock.Lock()
	defer s.updateLock.Unlock()

	// For the local device the idx is already cached in folderDB
	// (localDeviceIdx, the same one GetDeviceFile/GetIndexID already
	// use): deviceIdxLocked would do an upsert per call even with the
	// row already there. Remote devices still go through the lookup.
	var deviceIdx int64
	var err error
	if device == protocol.LocalDeviceID {
		deviceIdx = s.localDeviceIdx
	} else {
		deviceIdx, err = s.deviceIdxLocked(device)
		if err != nil {
			return wrap(err)
		}
	}

	tx, err := s.sql.BeginTxx(context.Background(), nil)
	if err != nil {
		return wrap(err)
	}
	defer tx.Rollback() //nolint:errcheck
	txp := &txPreparedStmts{Tx: tx}

	// Seed the reusable argument buffers for the batched inserts
	// from the previous call; they are returned to folderDB at
	// the end of Update.
	txp.insertFilesArgs = s.updInsertFilesArgs
	txp.insertFileInfoArgs = s.updInsertFileInfoArgs
	txp.insertBlockListArgs = s.updInsertBlockListArgs

	// Resolve all file names and versions with two batched upserts, instead
	// of one Get per file per table. Names and versions repeat heavily
	// across files, so only the distinct values are inserted and the
	// resulting indexes are mapped back by string. This runs in the same
	// transaction as the rest of the update, so a later failure rolls the
	// inserts back too. Duplicate names or versions in one batch map to
	// the same index.
	//
	// The dedup maps and the version-strings slice are reused from
	// the previous call; each is fully repopulated below before it
	// is read.
	nameIdxs := s.updNameIdxs
	if nameIdxs == nil {
		nameIdxs = make(map[string]int64, len(fs))
	}
	clear(nameIdxs)
	versionIdxs := s.updVersionIdxs
	if versionIdxs == nil {
		versionIdxs = make(map[string]int64, len(fs))
	}
	clear(versionIdxs)
	// versionStrs holds each file's Version.String(), computed once in
	// the dedup loop below and reused for the lookup in the main loop,
	// instead of formatting the vector twice per file. The index i is
	// the same fs in both loops, so the alignment holds.
	versionStrs := s.updVersionStrs
	if cap(versionStrs) < len(fs) {
		versionStrs = make([]string, len(fs))
	} else {
		versionStrs = versionStrs[:len(fs)]
	}
	if len(fs) > 0 {
		names := s.updNames
		if names == nil {
			names = make(map[string]struct{}, len(fs))
		}
		clear(names)
		versions := s.updVersions
		if versions == nil {
			versions = make(map[string]struct{}, len(fs))
		}
		clear(versions)
		for i, f := range fs {
			names[osutil.NormalizedFilename(f.Name)] = struct{}{}
			versionStrs[i] = f.Version.String()
			versions[versionStrs[i]] = struct{}{}
		}
		batchArgs := s.updBatchArgs
		for _, batch := range []struct {
			table  string
			column string
			values map[string]struct{}
			idxs   map[string]int64
		}{
			{"file_names", "name", names, nameIdxs},
			{"file_versions", "version", versions, versionIdxs},
		} {
			var sb strings.Builder
			sb.WriteString("INSERT INTO " + batch.table + "(" + batch.column + ") VALUES ")
			args := batchArgs[:0]
			if cap(args) < len(batch.values) {
				args = make([]any, 0, len(batch.values))
			}
			first := true
			for v := range batch.values {
				if !first {
					sb.WriteString(", ")
				}
				first = false
				sb.WriteString("(?)")
				args = append(args, v)
			}
			batchArgs = args
			sb.WriteString(" ON CONFLICT(" + batch.column + ") DO UPDATE SET " + batch.column + " = excluded." + batch.column + " RETURNING " + batch.column + ", idx")
			//nolint:sqlclosecheck
			stmt, err := txp.Preparex(sb.String())
			if err != nil {
				return wrap(err, "prepare insert "+batch.table)
			}
			rows, err := stmt.Queryx(args...)
			if err != nil {
				return wrap(err, "insert "+batch.table)
			}
			for rows.Next() {
				var value string
				var idx int64
				if err := rows.Scan(&value, &idx); err != nil {
					rows.Close()
					return wrap(err, "insert "+batch.table)
				}
				batch.idxs[value] = idx
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return wrap(err, "insert "+batch.table)
			}
			rows.Close()
		}
		// Return the dedup containers for the next call.
		s.updNames = names
		s.updVersions = versions
		s.updBatchArgs = batchArgs
	}

	// Reject a remote sequence that the database already attributes to
	// a different file name: without this, the INSERT OR REPLACE below
	// conflicts on the (device, remote_sequence) unique index and
	// silently deletes the other file's row (with its fileinfo),
	// while the recalc only runs for the names in this batch. The
	// same name re-announced with the same sequence is fine. This
	// runs before the loop, so no row of this batch is inserted yet.
	// (Do NOT fix this by changing OR REPLACE to ON CONFLICT: that
	// would keep the old local sequence and the indexids_seq trigger,
	// which only fires AFTER INSERT, would not advance the sequence.)
	//
	// The seqNames map below is also built over the whole batch, so
	// it rejects a sequence reused for a different name inside this
	// batch too: without that, a duplicate whose two occurrences
	// fall in different 100-row flushes would silently delete the
	// first file's row, as the flushes run INSERT OR REPLACE
	// independently and the loop guard only sees consecutive files.
	if device != protocol.LocalDeviceID && len(fs) > 0 {
		seqNames := s.updSeqNames
		if seqNames == nil {
			seqNames = make(map[int64]string, len(fs))
		}
		clear(seqNames)
		for _, f := range fs {
			name := osutil.NormalizedFilename(f.Name)
			if prev, ok := seqNames[f.Sequence]; ok && prev != name {
				return fmt.Errorf("duplicate remote sequence number %d for %q", f.Sequence, name)
			}
			seqNames[f.Sequence] = name
		}
		seqs := s.updSeqs[:0]
		if cap(seqs) < len(seqNames) {
			seqs = make([]int64, 0, len(seqNames))
		}
		for seq := range seqNames {
			seqs = append(seqs, seq)
		}
		// The check query is constant, so txp.Preparex prepares it
		// once per transaction and reuses it for every chunk; the
		// sequences go in as a JSON array via json_each instead of
		// one "?" per sequence, which avoids rebuilding the query
		// string and the argument list per chunk. The JSON buffer
		// is reused from the previous call.
		const remoteSeqCheckChunk = 900
		//nolint:sqlclosecheck
		chkStmt, err := txp.Preparex(`SELECT remote_sequence, name_idx FROM files WHERE device_idx = ? AND remote_sequence IN (SELECT value FROM json_each(?))`)
		if err != nil {
			return wrap(err, "prepare check remote sequences")
		}
		for start := 0; start < len(seqs); start += remoteSeqCheckChunk {
			end := min(start+remoteSeqCheckChunk, len(seqs))
			js := s.updRemoteSeqJSON[:0]
			js = append(js, '[')
			for i := start; i < end; i++ {
				if i > start {
					js = append(js, ',')
				}
				js = strconv.AppendInt(js, seqs[i], 10)
			}
			js = append(js, ']')
			s.updRemoteSeqJSON = js
			rows, err := chkStmt.Queryx(deviceIdx, js)
			if err != nil {
				return wrap(err, "check remote sequences")
			}
			for rows.Next() {
				var seq, nameIdx int64
				if err := rows.Scan(&seq, &nameIdx); err != nil {
					rows.Close()
					return wrap(err, "check remote sequences")
				}
				if want, ok := nameIdxs[seqNames[seq]]; !ok || want != nameIdx {
					rows.Close()
					return fmt.Errorf("duplicate remote sequence number %d for %q", seq, seqNames[seq])
				}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return wrap(err, "check remote sequences")
			}
			rows.Close()
		}
		// Return the precheck containers for the next call.
		s.updSeqNames = seqNames
		s.updSeqs = seqs
	}

	// Fileinfo, blocklist and block rows are inserted in multi-row
	// batches instead of one Exec per file: the statement text is
	// cached per row count in txp (same pattern as
	// insertBlocksBatch) and the argument buffers are reused across
	// flushes. A batch holds at most updateBatchRows rows; blocks
	// are chunked again inside flush because a single file may
	// contribute more than a batch of blocks on its own.
	//
	// The fileinfo INSERT has a deferred foreign key to
	// files(sequence), and the files INSERT OR REPLACE deletes the
	// previous row for the same name (cascading to its fileinfo).
	// So a name that repeats inside one pending batch must flush
	// the batch first: otherwise the fileinfo of the first version
	// (sequence S1) would be inserted only after the REPLACE of
	// the second version already removed S1, and the deferred FK
	// check would fail at commit. The seen map tracks the names
	// with a files row still pending; names whose files row was
	// already flushed need no guard. Blocklists (INSERT OR IGNORE,
	// no FK) and blocks (no FK on blocklist_hash) have no such
	// hazard, but they flush together with the fileinfos.
	//
	// The files rows themselves are inserted in a multi-row batch
	// in flush, instead of one Get per file: the local sequence of
	// each file is only known after the RETURNING, so the fileinfo
	// marshal and the recalc (which reads the files table) also
	// happen in flush, after the files insert. A pending row holds
	// the FileInfo (with Blocks already cleared, as the fileinfo
	// marshal expects) plus the files columns that cannot be
	// derived from it at flush time; the remote sequence is
	// f.Sequence for remote files, nil for local ones.
	// The batch rows, the seen set and the blocks argument buffer
	// are reused from the previous call; each is fully repopulated
	// (or cleared) before it is read.
	const updateBatchRows = 100
	pendingFiles := s.updPendingFiles
	if cap(pendingFiles) < updateBatchRows {
		pendingFiles = make([]struct {
			f          protocol.FileInfo
			nameIdx    int64
			versionIdx int64
			numBlocks  int
		}, 0, updateBatchRows)
	}
	pendingFiles = pendingFiles[:0]
	fiRows := s.updFiRows
	if cap(fiRows) < updateBatchRows {
		fiRows = make([]struct {
			seq int64
			buf []byte
		}, 0, updateBatchRows)
	}
	fiRows = fiRows[:0]
	blRows := s.updBlRows
	if cap(blRows) < updateBatchRows {
		blRows = make([]struct {
			hash []byte
			buf  []byte
		}, 0, updateBatchRows)
	}
	blRows = blRows[:0]
	blkRows := s.updBlkRows
	if cap(blkRows) < updateBatchRows {
		blkRows = make([]struct {
			hash     []byte
			listHash []byte
			idx      int
			offset   int64
			size     int
		}, 0, updateBatchRows)
	}
	blkRows = blkRows[:0]
	seen := s.updSeen
	if seen == nil {
		seen = make(map[string]struct{}, len(fs))
	}
	clear(seen)
	blkArgs := s.updBlkArgs
	if cap(blkArgs) < updateBatchRows*5 {
		blkArgs = make([]any, 0, updateBatchRows*5)
	}
	blkArgs = blkArgs[:0]
	flush := func() error {
		if len(pendingFiles) > 0 {
			n := len(pendingFiles)
			sqlStr, ok := txp.insertFilesSQL[n]
			if !ok {
				var sb strings.Builder
				sb.WriteString("INSERT OR REPLACE INTO files (device_idx, remote_sequence, type, modified, size, deleted, local_flags, blocklist_hash, name_idx, version_idx, num_blocks) VALUES ")
				for i := range n {
					if i > 0 {
						sb.WriteString(", ")
					}
					sb.WriteString("(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)")
				}
				sb.WriteString(" RETURNING sequence, name_idx")
				sqlStr = sb.String()
				if txp.insertFilesSQL == nil {
					txp.insertFilesSQL = make(map[int]string)
				}
				txp.insertFilesSQL[n] = sqlStr
			}
			args := txp.insertFilesArgs[:0]
			if cap(args) < n*11 {
				// Pre-size the buffer: growing it by append would
				// allocate ~2x the final size in transient garbage
				// on every Update call.
				args = make([]any, 0, n*11)
			}
			for _, p := range pendingFiles {
				var remoteSeq any
				if device != protocol.LocalDeviceID {
					remoteSeq = p.f.Sequence
				}
				args = append(args, deviceIdx, remoteSeq, p.f.Type, p.f.ModTime().UnixNano(), p.f.Size, p.f.IsDeleted(), p.f.LocalFlags, p.f.BlocksHash, p.nameIdx, p.versionIdx, p.numBlocks)
			}
			txp.insertFilesArgs = args
			//nolint:sqlclosecheck
			stmt, err := txp.Preparex(sqlStr)
			if err != nil {
				return wrap(err, "prepare insert files")
			}
			rows, err := stmt.Queryx(args...)
			if err != nil {
				return wrap(err, "insert files")
			}
			// The RETURNING order is not relied on: name_idx
			// values are distinct within a pending batch (the
			// seen guard flushes on a repeated name), so the map
			// below is unambiguous. The map is reused from the
			// previous flush; it is fully repopulated below
			// before it is read.
			seqByNameIdx := s.updSeqByNameIdx
			if seqByNameIdx == nil {
				seqByNameIdx = make(map[int64]int64, n)
				s.updSeqByNameIdx = seqByNameIdx
			}
			clear(seqByNameIdx)
			for rows.Next() {
				var seq, nameIdx int64
				if err := rows.Scan(&seq, &nameIdx); err != nil {
					rows.Close()
					return wrap(err, "insert files")
				}
				seqByNameIdx[nameIdx] = seq
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return wrap(err, "insert files")
			}
			rows.Close()
			// The local fileinfo embeds f.Sequence = localSeq,
			// only known after the RETURNING above, and the
			// recalc reads the files table, so both happen here,
			// after the files insert. The fileinfo rows are
			// still inserted in batch below, together with the
			// blocklists and blocks.
			for _, p := range pendingFiles {
				localSeq, ok := seqByNameIdx[p.nameIdx]
				if !ok {
					return fmt.Errorf("missing sequence for name index %d", p.nameIdx)
				}
				if device == protocol.LocalDeviceID {
					p.f.Sequence = localSeq
				}
				bs, err := proto.Marshal(p.f.ToWire(true))
				if err != nil {
					return wrap(err, "marshal fileinfo")
				}
				fiRows = append(fiRows, struct {
					seq int64
					buf []byte
				}{localSeq, bs})
			}
			for _, p := range pendingFiles {
				if err := s.recalcGlobalForFile(txp, p.f.Name); err != nil {
					return wrap(err)
				}
			}
			pendingFiles = pendingFiles[:0]
		}
		if len(fiRows) > 0 {
			n := len(fiRows)
			sqlStr, ok := txp.insertFileInfoSQL[n]
			if !ok {
				var sb strings.Builder
				sb.WriteString("INSERT INTO fileinfos (sequence, fiprotobuf) VALUES ")
				for i := range n {
					if i > 0 {
						sb.WriteString(", ")
					}
					sb.WriteString("(?, ?)")
				}
				sqlStr = sb.String()
				if txp.insertFileInfoSQL == nil {
					txp.insertFileInfoSQL = make(map[int]string)
				}
				txp.insertFileInfoSQL[n] = sqlStr
			}
			args := txp.insertFileInfoArgs[:0]
			for _, r := range fiRows {
				args = append(args, r.seq, r.buf)
			}
			txp.insertFileInfoArgs = args
			//nolint:sqlclosecheck
			stmt, err := txp.Preparex(sqlStr)
			if err != nil {
				return wrap(err, "prepare insert fileinfo")
			}
			if _, err := stmt.Exec(args...); err != nil {
				return wrap(err, "insert fileinfo")
			}
			fiRows = fiRows[:0]
		}
		if len(blRows) > 0 {
			n := len(blRows)
			sqlStr, ok := txp.insertBlockListSQL[n]
			if !ok {
				var sb strings.Builder
				sb.WriteString("INSERT OR IGNORE INTO blocklists (blocklist_hash, blprotobuf) VALUES ")
				for i := range n {
					if i > 0 {
						sb.WriteString(", ")
					}
					sb.WriteString("(?, ?)")
				}
				sqlStr = sb.String()
				if txp.insertBlockListSQL == nil {
					txp.insertBlockListSQL = make(map[int]string)
				}
				txp.insertBlockListSQL[n] = sqlStr
			}
			args := txp.insertBlockListArgs[:0]
			for _, r := range blRows {
				args = append(args, r.hash, r.buf)
			}
			txp.insertBlockListArgs = args
			//nolint:sqlclosecheck
			stmt, err := txp.Preparex(sqlStr)
			if err != nil {
				return wrap(err, "prepare insert blocklist")
			}
			if _, err := stmt.Exec(args...); err != nil {
				return wrap(err, "insert blocklist")
			}
			blRows = blRows[:0]
		}
		if len(blkRows) > 0 {
			for start := 0; start < len(blkRows); start += updateBatchRows {
				end := min(start+updateBatchRows, len(blkRows))
				n := end - start
				sqlStr, ok := txp.insertBlocksSQL[n]
				if !ok {
					var sb strings.Builder
					sb.WriteString("INSERT OR IGNORE INTO blocks (hash, blocklist_hash, idx, offset, size) VALUES ")
					for i := range n {
						if i > 0 {
							sb.WriteString(", ")
						}
						sb.WriteString("(?, ?, ?, ?, ?)")
					}
					sqlStr = sb.String()
					if txp.insertBlocksSQL == nil {
						txp.insertBlocksSQL = make(map[int]string)
					}
					txp.insertBlocksSQL[n] = sqlStr
				}
				args := blkArgs[:0]
				for _, r := range blkRows[start:end] {
					args = append(args, r.hash, r.listHash, r.idx, r.offset, r.size)
				}
				blkArgs = args
				//nolint:sqlclosecheck
				stmt, err := txp.Preparex(sqlStr)
				if err != nil {
					return wrap(err, "prepare insert blocks")
				}
				if _, err := stmt.Exec(args...); err != nil {
					return wrap(err, "insert blocks")
				}
			}
			blkRows = blkRows[:0]
		}
		clear(seen)
		return nil
	}

	var prevRemoteSeq int64
	for i, f := range fs {
		f.Name = osutil.NormalizedFilename(f.Name)

		// Guard against the deferred-FK hazard above: a repeated
		// name in the pending batch flushes it before the REPLACE
		// for the new version removes the old sequence.
		if _, dup := seen[f.Name]; dup {
			if err := flush(); err != nil {
				return err
			}
		}
		if len(f.Blocks) > 0 {
			f.BlocksHash = protocol.BlocksHash(f.Blocks)
		} else {
			f.BlocksHash = nil
		}

		// Reject a repeated remote sequence inside this batch
		// (consecutive files; the pre-check above now also covers
		// non-consecutive duplicates in the batch, this guard is
		// kept as a backstop). The files row itself is only
		// inserted in flush, below.
		if device != protocol.LocalDeviceID {
			if i > 0 && f.Sequence == prevRemoteSeq {
				return fmt.Errorf("duplicate remote sequence number %d", prevRemoteSeq)
			}
			prevRemoteSeq = f.Sequence
		}

		nameIdx, ok := nameIdxs[f.Name]
		if !ok {
			return fmt.Errorf("missing name index for %q", f.Name)
		}

		versionIdx, ok := versionIdxs[versionStrs[i]]
		if !ok {
			return fmt.Errorf("missing version index for %q", versionStrs[i])
		}

		// num_blocks is len(f.Blocks) for local and remote files alike:
		// the FileInfo is complete here, so this is also correct for
		// remote-origin files, whose blocks never enter the blocks
		// table. f.Blocks is still intact at this point; it is cleared
		// below, after the blocklist has been marshalled.
		numBlocks := len(f.Blocks)

		if len(f.Blocks) > 0 {
			// Indirect the block list, reusing a pooled wire slice (and
			// its elements) instead of allocating one *bep.BlockInfo per
			// block. proto.Marshal copies the bytes out, so the slice is
			// returned to the pool right after marshaling.
			blocks := wireBlockListPool.Get().([]*bep.BlockInfo)
			for len(blocks) < len(f.Blocks) {
				blocks = append(blocks, &bep.BlockInfo{})
			}
			blocks = blocks[:len(f.Blocks)]
			for i := range f.Blocks {
				blocks[i].Hash = f.Blocks[i].Hash
				blocks[i].Offset = f.Blocks[i].Offset
				blocks[i].Size = int32(f.Blocks[i].Size)
			}
			bs, err := proto.Marshal(&dbproto.BlockList{Blocks: blocks})
			wireBlockListPool.Put(blocks)
			if err != nil {
				return wrap(err, "marshal blocklist")
			}
			blRows = append(blRows, struct {
				hash []byte
				buf  []byte
			}{f.BlocksHash, bs})
			if device == protocol.LocalDeviceID && !options.SkipBlockIndex {
				// Accumulate the blocks for the batched insert;
				// idx restarts at 0 per file. The slices are
				// retained only until the next flush, and f.Blocks
				// is cleared below without invalidating them (it
				// only zeroes the local range variable).
				for i := range f.Blocks {
					blkRows = append(blkRows, struct {
						hash     []byte
						listHash []byte
						idx      int
						offset   int64
						size     int
					}{f.Blocks[i].Hash, f.BlocksHash, i, f.Blocks[i].Offset, f.Blocks[i].Size})
				}
			}

			f.Blocks = nil
		}

		// Buffer the files row for the batched insert in flush:
		// the local sequence is only known after the RETURNING
		// there, so the fileinfo marshal and the recalc move to
		// flush as well.
		pendingFiles = append(pendingFiles, struct {
			f          protocol.FileInfo
			nameIdx    int64
			versionIdx int64
			numBlocks  int
		}{f, nameIdx, versionIdx, numBlocks})
		seen[f.Name] = struct{}{}

		if len(pendingFiles) >= updateBatchRows || len(blRows) >= updateBatchRows || len(blkRows) >= updateBatchRows {
			if err := flush(); err != nil {
				return err
			}
		}
	}

	// Flush any remaining batched rows before committing.
	if err := flush(); err != nil {
		return err
	}

	// Return the scratch buffers to folderDB for the next call.
	// (On an error return above the fields keep the previous
	// call's buffers, which are still valid.)
	s.updNameIdxs = nameIdxs
	s.updVersionIdxs = versionIdxs
	s.updVersionStrs = versionStrs
	s.updPendingFiles = pendingFiles
	s.updFiRows = fiRows
	s.updBlRows = blRows
	s.updBlkRows = blkRows
	s.updSeen = seen
	s.updBlkArgs = blkArgs
	s.updInsertFilesArgs = txp.insertFilesArgs
	s.updInsertFileInfoArgs = txp.insertFileInfoArgs
	s.updInsertBlockListArgs = txp.insertBlockListArgs

	if err := tx.Commit(); err != nil {
		return wrap(err)
	}

	s.periodicCheckpointLocked(fs)
	return nil
}

func (s *folderDB) DropDevice(device protocol.DeviceID) error {
	if device == protocol.LocalDeviceID {
		panic("bug: cannot drop local device")
	}

	s.updateLock.Lock()
	defer s.updateLock.Unlock()

	tx, err := s.sql.BeginTxx(context.Background(), nil)
	if err != nil {
		return wrap(err)
	}
	defer tx.Rollback() //nolint:errcheck
	txp := &txPreparedStmts{Tx: tx}

	// Drop the device, which cascades to delete all files etc for it
	if _, err := tx.Exec(`DELETE FROM devices WHERE device_id = ?`, device.String()); err != nil {
		return wrap(err)
	}

	// Recalc the globals for all affected folders
	if err := s.recalcGlobalForFolder(txp); err != nil {
		return wrap(err)
	}

	return wrap(tx.Commit())
}

func (s *folderDB) DropAllFiles(device protocol.DeviceID) error {
	s.updateLock.Lock()
	defer s.updateLock.Unlock()

	// This is a two part operation, first dropping all the files and then
	// recalculating the global state for the entire folder.

	deviceIdx, err := s.deviceIdxLocked(device)
	if err != nil {
		return wrap(err)
	}

	tx, err := s.sql.BeginTxx(context.Background(), nil)
	if err != nil {
		return wrap(err)
	}
	defer tx.Rollback() //nolint:errcheck
	txp := &txPreparedStmts{Tx: tx}

	if _, err := tx.Exec(`
		UPDATE indexids SET sequence = 0
		WHERE device_idx = ?
	`, deviceIdx); err != nil {
		return wrap(err)
	}

	// Drop all the file entries

	result, err := tx.Exec(`
		DELETE FROM files
		WHERE device_idx = ?
	`, deviceIdx)
	if err != nil {
		return wrap(err)
	}
	if n, err := result.RowsAffected(); err == nil && n == 0 {
		// The delete affected no rows, so we don't need to redo the entire
		// global/need calculation.
		return wrap(tx.Commit())
	}

	// Recalc global for the entire folder

	if err := s.recalcGlobalForFolder(txp); err != nil {
		return wrap(err)
	}
	return wrap(tx.Commit())
}

func (s *folderDB) DropFilesNamed(device protocol.DeviceID, names []string) error {
	for i := range names {
		names[i] = osutil.NormalizedFilename(names[i])
	}

	s.updateLock.Lock()
	defer s.updateLock.Unlock()

	deviceIdx, err := s.deviceIdxLocked(device)
	if err != nil {
		return wrap(err)
	}

	tx, err := s.sql.BeginTxx(context.Background(), nil)
	if err != nil {
		return wrap(err)
	}
	defer tx.Rollback() //nolint:errcheck
	txp := &txPreparedStmts{Tx: tx}

	// Drop the named files

	query, args, err := sqlx.In(`
		DELETE FROM files
		WHERE device_idx = ? AND name_idx IN (
			SELECT idx FROM file_names WHERE name IN (?)
		)
	`, deviceIdx, names)
	if err != nil {
		return wrap(err)
	}
	if _, err := tx.Exec(query, args...); err != nil {
		return wrap(err)
	}

	// Recalc globals for the named files

	for _, name := range names {
		if err := s.recalcGlobalForFile(txp, name); err != nil {
			return wrap(err)
		}
	}

	return wrap(tx.Commit())
}

func (s *folderDB) blockIndexEmpty() (bool, error) {
	var exists bool
	err := s.sql.Get(&exists, `SELECT EXISTS (SELECT 1 FROM blocks LIMIT 1)`)
	if err != nil {
		return false, wrap(err)
	}
	return !exists, nil
}

func (s *folderDB) DropBlockIndex() error {
	s.updateLock.Lock()
	defer s.updateLock.Unlock()

	empty, err := s.blockIndexEmpty()
	if err != nil || empty {
		return err
	}

	if _, err := s.sql.Exec(`DELETE FROM blocks`); err != nil {
		return wrap(err)
	}

	return s.vacuumAndOptimize()
}

func (s *folderDB) PopulateBlockIndex() error {
	s.updateLock.Lock()
	defer s.updateLock.Unlock()

	empty, err := s.blockIndexEmpty()
	if err != nil || !empty {
		return err
	}

	tx, err := s.sql.BeginTxx(context.Background(), nil)
	if err != nil {
		return wrap(err)
	}
	defer tx.Rollback()
	txp := &txPreparedStmts{Tx: tx}

	// Iterate all local files that have a blocklist
	rows, err := tx.Queryx(`
		SELECT f.blocklist_hash, bl.blprotobuf FROM files f
		INNER JOIN blocklists bl ON bl.blocklist_hash = f.blocklist_hash
		WHERE f.device_idx = ? AND f.blocklist_hash IS NOT NULL
	`, s.localDeviceIdx)
	if err != nil {
		return wrap(err)
	}
	defer rows.Close()

	for rows.Next() {
		var blocklistHash []byte
		var blProtobuf []byte
		if err := rows.Scan(&blocklistHash, &blProtobuf); err != nil {
			return wrap(err)
		}

		var bl dbproto.BlockList
		if err := proto.Unmarshal(blProtobuf, &bl); err != nil {
			return wrap(err, "unmarshal blocklist")
		}

		blocks := make([]protocol.BlockInfo, len(bl.Blocks))
		for i, b := range bl.Blocks {
			blocks[i] = protocol.BlockInfoFromWire(b)
		}

		if err := s.insertBlocksLocked(txp, blocklistHash, blocks); err != nil {
			return wrap(err, "insert blocks")
		}
	}
	if err := rows.Err(); err != nil {
		return wrap(err)
	}

	return wrap(tx.Commit())
}

func (*folderDB) insertBlocksLocked(tx *txPreparedStmts, blocklistHash []byte, blocks []protocol.BlockInfo) error {
	if len(blocks) == 0 {
		return nil
	}
	// Insert blocks in multi-row batches, one statement per batch instead
	// of one per block. Each row binds 5 variables, so a batch of
	// insertBlocksBatchRows binds 500 variables, comfortably below
	// SQLite's variable limit (very large block lists used to hit "too
	// many variables" errors). Chunking also bounds the size of the
	// generated statement and argument list.
	for start := 0; start < len(blocks); start += insertBlocksBatchRows {
		end := min(start+insertBlocksBatchRows, len(blocks))
		if err := insertBlocksBatch(tx, blocklistHash, blocks[start:end], start); err != nil {
			return err
		}
	}
	return nil
}

// insertBlocksBatchRows is the number of block rows inserted per statement
// in insertBlocksLocked.
const insertBlocksBatchRows = 100

// insertBlocksBatch inserts a chunk of blocks with a single multi-row
// INSERT statement. startIdx is the global index of blocks[0] within the
// block list, used for the idx column.
func insertBlocksBatch(tx *txPreparedStmts, blocklistHash []byte, blocks []protocol.BlockInfo, startIdx int) error {
	// Reuse the statement text and the argument buffer across batches
	// with the same row count: every batch otherwise rebuilds the SQL
	// string and a fresh args slice. The statement itself is cached by
	// Preparex, keyed by the (now stable) query string.
	n := len(blocks)
	sqlStr, ok := tx.insertBlocksSQL[n]
	if !ok {
		var sb strings.Builder
		sb.WriteString("INSERT OR IGNORE INTO blocks (hash, blocklist_hash, idx, offset, size) VALUES ")
		for i := range n {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString("(?, ?, ?, ?, ?)")
		}
		sqlStr = sb.String()
		if tx.insertBlocksSQL == nil {
			tx.insertBlocksSQL = make(map[int]string)
		}
		tx.insertBlocksSQL[n] = sqlStr
	}
	args := tx.insertBlocksArgs[:0]
	for i, b := range blocks {
		args = append(args, b.Hash, blocklistHash, startIdx+i, b.Offset, b.Size)
	}
	tx.insertBlocksArgs = args
	//nolint:sqlclosecheck
	stmt, err := tx.Preparex(sqlStr)
	if err != nil {
		return wrap(err, "prepare insert blocks")
	}
	if _, err := stmt.Exec(args...); err != nil {
		return wrap(err)
	}
	return nil
}

func (s *folderDB) recalcGlobalForFolder(txp *txPreparedStmts) error {
	// Select files where there is no global, those are the ones we need to
	// recalculate.
	//nolint:sqlclosecheck
	namesStmt, err := txp.Preparex(`
		SELECT n.name FROM files f
		INNER JOIN file_names n ON n.idx = f.name_idx
		WHERE NOT EXISTS (
			SELECT 1 FROM files g
			WHERE g.name_idx = f.name_idx AND g.local_flags & ? != 0
		)
		GROUP BY n.name
	`)
	if err != nil {
		return wrap(err)
	}
	rows, err := namesStmt.Queryx(protocol.FlagLocalGlobal)
	if err != nil {
		return wrap(err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return wrap(err)
		}
		if err := s.recalcGlobalForFile(txp, name); err != nil {
			return wrap(err)
		}
	}
	return wrap(rows.Err())
}

func (s *folderDB) recalcGlobalForFile(txp *txPreparedStmts, file string) error {
	//nolint:sqlclosecheck
	selStmt, err := txp.Preparex(`
		SELECT f.device_idx, f.sequence, f.modified, v.version, f.deleted, f.local_flags, f.name_idx FROM files f
		INNER JOIN file_versions v ON v.idx = f.version_idx
		WHERE f.name_idx = (SELECT idx FROM file_names WHERE name = ?)
	`)
	if err != nil {
		return wrap(err, "prepare select")
	}
	// Scan the rows manually instead of iterStructs[fileRow]: the
	// dbVector field makes StructScan comparatively expensive here.
	// The Scan arguments below are in exactly the SELECT column order
	// above (device_idx, sequence, modified, version, deleted,
	// local_flags, name_idx) — keep the SELECT and the Scan in sync.
	// The file name itself is not selected: it is never used after
	// the Scan (only NameIdx enters the UPDATE below), so the join
	// against file_names is replaced by the scalar subquery in the
	// WHERE clause.
	//nolint:sqlclosecheck
	rows, err := selStmt.Queryx(file)
	if err != nil {
		return wrap(err)
	}
	defer rows.Close()
	var es []fileRow
	for rows.Next() {
		var e fileRow
		if err := rows.Scan(&e.DeviceIdx, &e.Sequence, &e.Modified, &e.Version, &e.Deleted, &e.LocalFlags, &e.NameIdx); err != nil {
			return wrap(err)
		}
		es = append(es, e)
	}
	if err := rows.Err(); err != nil {
		return wrap(err)
	}
	if len(es) == 0 {
		// shouldn't happen
		return nil
	}

	// Sort the entries; the global entry is at the head of the list
	slices.SortFunc(es, fileRow.Compare)

	// The global version is the first one in the list that is not invalid,
	// or just the first one in the list if all are invalid.
	var global fileRow
	globIdx := max(slices.IndexFunc(es, func(e fileRow) bool { return !e.IsInvalid() }), 0)
	global = es[globIdx]

	// We "have" the file if the position in the list of versions is at the
	// global version or better, or if the version is the same as the global
	// file (we might be further down the list due to invalid flags), or if
	// the global is deleted and we don't have it at all...
	localIdx := slices.IndexFunc(es, func(e fileRow) bool { return e.DeviceIdx == s.localDeviceIdx })
	hasLocal := localIdx >= 0 && localIdx <= globIdx || // have a better or equal version
		localIdx >= 0 && es[localIdx].Version.Equal(global.Version.Vector) || // have an equal version but invalid/ignored
		localIdx < 0 && global.Deleted // missing it, but the global is also deleted

	// Set the global flag on the global entry. Set the need flag if the
	// local device needs this file, unless it's invalid.
	global.LocalFlags |= protocol.FlagLocalGlobal
	if hasLocal || global.IsInvalid() {
		global.LocalFlags &= ^protocol.FlagLocalNeeded
	} else {
		global.LocalFlags |= protocol.FlagLocalNeeded
	}

	// Write the global entry's flags and clear the need and global flags
	// on all other entries, in a single UPDATE: the global row gets its
	// computed flags, every other row with the need or global flag set
	// has those bits cleared. This is the same set of rows and the same
	// resulting values as the two UPDATEs it replaces, with one statement
	// execution less per file. name_idx is passed directly from the
	// SELECT above (global.NameIdx) instead of a scalar subquery on
	// file_names.
	//nolint:sqlclosecheck
	upStmt, err := txp.Preparex(`
		UPDATE files SET local_flags = CASE WHEN device_idx = ? AND sequence = ? THEN ? ELSE local_flags & ? END
		WHERE name_idx = ? AND ((device_idx = ? AND sequence = ?) OR local_flags & ? != 0)
	`)
	if err != nil {
		return wrap(err)
	}
	if _, err := upStmt.Exec(global.DeviceIdx, global.Sequence, global.LocalFlags, ^(protocol.FlagLocalNeeded | protocol.FlagLocalGlobal), global.NameIdx, global.DeviceIdx, global.Sequence, protocol.FlagLocalNeeded|protocol.FlagLocalGlobal); err != nil {
		return wrap(err)
	}

	return nil
}

func (s *DB) folderIdxLocked(folderID string) (int64, error) {
	if _, err := s.stmt(`
		INSERT OR IGNORE INTO folders(folder_id)
		VALUES (?)
	`).Exec(folderID); err != nil {
		return 0, wrap(err)
	}
	var idx int64
	if err := s.stmt(`
		SELECT idx FROM folders
		WHERE folder_id = ?
	`).Get(&idx, folderID); err != nil {
		return 0, wrap(err)
	}

	return idx, nil
}

type fileRow struct {
	Name       string
	Version    dbVector
	DeviceIdx  int64 `db:"device_idx"`
	Sequence   int64
	Modified   int64
	Size       int64
	LocalFlags protocol.FlagLocal `db:"local_flags"`
	Deleted    bool
	// NameIdx is the file_names idx for Name, selected alongside the
	// other columns so the recalc UPDATE can use it directly instead
	// of a scalar subquery.
	NameIdx int64 `db:"name_idx"`
}

func (e fileRow) Compare(other fileRow) int {
	// From FileInfo.WinsConflict
	vc := e.Version.Compare(other.Version.Vector)
	switch vc {
	case protocol.Equal:
		if e.IsInvalid() != other.IsInvalid() {
			if e.IsInvalid() {
				return 1
			}
			return -1
		}

		// Compare the device ID index, lower is better. This is only
		// deterministic to the extent that LocalDeviceID will always be the
		// lowest one, order between remote devices is random (and
		// irrelevant).
		return cmp.Compare(e.DeviceIdx, other.DeviceIdx)
	case protocol.Greater: // we are newer
		return -1
	case protocol.Lesser: // we are older
		return 1
	case protocol.ConcurrentGreater, protocol.ConcurrentLesser: // there is a conflict
		if e.IsInvalid() != other.IsInvalid() {
			if e.IsInvalid() { // we are invalid, we lose
				return 1
			}
			return -1 // they are invalid, we win
		}
		if d := cmp.Compare(e.Modified, other.Modified); d != 0 {
			return -d // positive d means we were newer, so we win (negative return)
		}
		if vc == protocol.ConcurrentGreater {
			return -1 // we have a better device ID, we win
		}
		return 1 // they win
	default:
		return 0
	}
}

func (e fileRow) IsInvalid() bool {
	return e.LocalFlags.IsInvalid()
}

func (s *folderDB) periodicCheckpointLocked(fs []protocol.FileInfo) {
	// Induce periodic checkpoints. We add points for each file and block,
	// and checkpoint when we've written more than a threshold of points.
	// This ensures we do not go too long without a checkpoint, while also
	// not doing it incessantly for every update.
	s.updatePoints += updatePointsPerFile * len(fs)
	for _, f := range fs {
		s.updatePoints += len(f.Blocks) * updatePointsPerBlock
	}
	if s.updatePoints > updatePointsThreshold {
		conn, err := s.sql.Conn(context.Background())
		if err != nil {
			slog.Debug("Connection error", slog.String("db", s.baseName), slogutil.Error(err))
			return
		}
		defer conn.Close()
		if _, err := conn.ExecContext(context.Background(), `PRAGMA journal_size_limit = 8388608`); err != nil {
			slog.Debug("PRAGMA journal_size_limit error", slog.String("db", s.baseName), slogutil.Error(err))
		}

		// Every 50th checkpoint becomes a truncate, in an effort to bring
		// down the size now and then.
		checkpointType := "RESTART"
		if s.checkpointsCount > 50 {
			checkpointType = "TRUNCATE"
		}
		cmd := fmt.Sprintf(`PRAGMA wal_checkpoint(%s)`, checkpointType)
		row := conn.QueryRowContext(context.Background(), cmd)

		var res, modified, moved int
		if row.Err() != nil {
			slog.Debug("Command error", slog.String("db", s.baseName), slog.String("cmd", cmd), slogutil.Error(row.Err()))
		} else if err := row.Scan(&res, &modified, &moved); err != nil {
			slog.Debug("Command scan error", slog.String("db", s.baseName), slog.String("cmd", cmd), slogutil.Error(err))
		} else {
			slog.Debug("Checkpoint result", "db", s.baseName, "checkpointscount", s.checkpointsCount, "updatepoints", s.updatePoints, "res", res, "modified", modified, "moved", moved)
		}

		// Reset the truncate counter when a truncate succeeded. If it
		// failed, we'll keep trying it until we succeed. Increase it faster
		// when we fail to checkpoint, as it's more likely the WAL is
		// growing and will need truncation when we get out of this state.
		switch {
		case res == 1:
			s.checkpointsCount += 10
		case res == 0 && checkpointType == "TRUNCATE":
			s.checkpointsCount = 0
		default:
			s.checkpointsCount++
		}
		s.updatePoints = 0
	}
}
