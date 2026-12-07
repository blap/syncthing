// Copyright (C) 2025 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package sqlite

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/syncthing/syncthing/lib/protocol"
)

type folderDB struct {
	*baseDB

	folderID string

	localDeviceIdx  int64
	deleteRetention time.Duration

	// Update scratch buffers, reused between calls. Update holds
	// updateLock for the whole call and is the only user of these
	// fields, so no extra synchronization is needed; each
	// container is fully repopulated before it is read. The
	// buffers retain the capacity of the largest batch seen;
	// updPendingFiles retains the FileInfos of the last batch
	// (~30 KB per folderDB) until the next Update.
	updNameIdxs      map[string]int64
	updVersionIdxs   map[string]int64
	updVersionStrs   []string
	updNames         map[string]struct{}
	updVersions      map[string]struct{}
	updBatchArgs     []any
	updSeqNames      map[int64]string
	updSeqs          []int64
	updRemoteSeqJSON []byte
	updPendingFiles  []struct {
		f          protocol.FileInfo
		nameIdx    int64
		versionIdx int64
		numBlocks  int
	}
	updFiRows []struct {
		seq int64
		buf []byte
	}
	updBlRows []struct {
		hash []byte
		buf  []byte
	}
	updBlkRows []struct {
		hash     []byte
		listHash []byte
		idx      int
		offset   int64
		size     int
	}
	updSeen         map[string]struct{}
	updBlkArgs      []any
	updSeqByNameIdx map[int64]int64
	// updInsertFilesArgs, updInsertFileInfoArgs and
	// updInsertBlockListArgs seed the reusable argument buffers in
	// txPreparedStmts for the batched inserts in Update. (The
	// fourth buffer, insertBlocksArgs, is only used by
	// insertBlocksBatch for PopulateBlockIndex, not by Update.)
	updInsertFilesArgs     []any
	updInsertFileInfoArgs  []any
	updInsertBlockListArgs []any

	// deviceIDCache memoizes protocol.DeviceIDFromString, a pure
	// function: the same string always maps to the same DeviceID,
	// so no invalidation is needed. The getters that use it run
	// without updateLock, hence sync.Map.
	deviceIDCache sync.Map
}

func openFolderDB(folder, path string, deleteRetention time.Duration) (*folderDB, error) {
	pragmas := []string{
		"journal_mode = WAL",
		"optimize = 0x10002",
		"auto_vacuum = INCREMENTAL",
		fmt.Sprintf("application_id = %d", applicationIDFolder),
	}
	schemas := []string{
		"sql/schema/common/*",
		"sql/schema/folder/*",
	}
	migrations := []string{
		"sql/migrations/common/*",
		"sql/migrations/folder/*",
	}

	base, err := openBase(path, maxOpenConns, maxIdleConns, pragmas, schemas, migrations)
	if err != nil {
		return nil, err
	}

	fdb := &folderDB{
		folderID:        folder,
		baseDB:          base,
		deleteRetention: deleteRetention,
	}

	_ = fdb.PutKV("folderID", []byte(folder))

	// Touch device IDs that should always exist and have a low index
	// numbers, and will never change
	fdb.localDeviceIdx, _ = fdb.deviceIdxLocked(protocol.LocalDeviceID)
	fdb.tplInput["LocalDeviceIdx"] = fdb.localDeviceIdx

	// Backfill num_blocks for rows written before the v7 migration added
	// the column. The migration leaves the column NULL on pre-existing
	// rows; the count only exists in the blocklist blob for remote-origin
	// files (their blocks never enter the blocks table), so it has to be
	// decoded from the blob here, with the same SkipBlocks counting the
	// remote-need iteration uses. Rows that already have a count are
	// untouched, which makes this idempotent: if the process dies
	// mid-backfill, the next open resumes where it left off. A corrupt
	// blob fails the open rather than silently reporting a wrong count.
	var backfillSeqs []int64
	var backfillCounts []int
	rows, err := fdb.sql.Queryx(`
		SELECT f.sequence, fi.fiprotobuf, bl.blprotobuf FROM files f
		LEFT JOIN fileinfos fi ON fi.sequence = f.sequence
		LEFT JOIN blocklists bl ON bl.blocklist_hash = f.blocklist_hash
		WHERE f.num_blocks IS NULL
	`)
	if err != nil {
		return nil, wrap(err, "backfill num_blocks")
	}
	for rows.Next() {
		var seq int64
		var ind indirectFI
		if err := rows.Scan(&seq, &ind.FiProtobuf, &ind.BlProtobuf); err != nil {
			rows.Close()
			return nil, wrap(err, "backfill num_blocks")
		}
		ind.SkipBlocks = true
		fi, err := ind.FileInfo()
		if err != nil {
			rows.Close()
			return nil, wrap(err, "backfill num_blocks")
		}
		backfillSeqs = append(backfillSeqs, seq)
		backfillCounts = append(backfillCounts, len(fi.Blocks))
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, wrap(err, "backfill num_blocks")
	}
	rows.Close()
	if len(backfillSeqs) > 0 {
		slog.Info("Backfilling num_blocks for pre-migration files", slog.String("db", fdb.baseName), slog.Int("files", len(backfillSeqs)))
		tx, err := fdb.sql.BeginTxx(context.Background(), nil)
		if err != nil {
			return nil, wrap(err, "backfill num_blocks")
		}
		defer tx.Rollback() //nolint:errcheck
		for i, seq := range backfillSeqs {
			if _, err := tx.Exec(`UPDATE files SET num_blocks = ? WHERE sequence = ?`, backfillCounts[i], seq); err != nil {
				return nil, wrap(err, "backfill num_blocks")
			}
		}
		if err := tx.Commit(); err != nil {
			return nil, wrap(err, "backfill num_blocks")
		}
	}

	return fdb, nil
}

// Open the database with options suitable for the migration inserts. This
// is not a safe mode of operation for normal processing, use only for bulk
// inserts with a close afterwards.
func openFolderDBForMigration(folder, path string, deleteRetention time.Duration) (*folderDB, error) {
	pragmas := []string{
		"journal_mode = OFF",
		"foreign_keys = 0",
		"synchronous = 0",
		"locking_mode = EXCLUSIVE",
		fmt.Sprintf("application_id = %d", applicationIDFolder),
	}
	schemas := []string{
		"sql/schema/common/*",
		"sql/schema/folder/*",
	}

	base, err := openBase(path, 1, 1, pragmas, schemas, nil)
	if err != nil {
		return nil, err
	}

	fdb := &folderDB{
		folderID:        folder,
		baseDB:          base,
		deleteRetention: deleteRetention,
	}

	// Touch device IDs that should always exist and have a low index
	// numbers, and will never change
	fdb.localDeviceIdx, _ = fdb.deviceIdxLocked(protocol.LocalDeviceID)
	fdb.tplInput["LocalDeviceIdx"] = fdb.localDeviceIdx

	return fdb, nil
}

func (s *folderDB) deviceIdxLocked(deviceID protocol.DeviceID) (int64, error) {
	devStr := deviceID.String()
	var idx int64
	if err := s.stmt(`
		INSERT INTO devices(device_id)
		VALUES (?)
		ON CONFLICT(device_id) DO UPDATE
			SET device_id = excluded.device_id
		RETURNING idx
	`).Get(&idx, devStr); err != nil {
		return 0, wrap(err)
	}

	return idx, nil
}
