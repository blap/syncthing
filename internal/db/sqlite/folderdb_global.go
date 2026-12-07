// Copyright (C) 2025 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package sqlite

import (
	"database/sql"
	"errors"
	"iter"
	"strings"

	"github.com/syncthing/syncthing/internal/db"
	"github.com/syncthing/syncthing/internal/itererr"
	"github.com/syncthing/syncthing/lib/config"
	"github.com/syncthing/syncthing/lib/osutil"
	"github.com/syncthing/syncthing/lib/protocol"
)

func (s *folderDB) GetGlobalFile(file string) (protocol.FileInfo, bool, error) {
	file = osutil.NormalizedFilename(file)

	// Scan the row manually instead of Get/StructScan: the reflection
	// costs a few bytes per call here. Keep the SELECT and the Scan in
	// sync.
	rows, err := s.stmt(`
		SELECT fi.fiprotobuf, bl.blprotobuf FROM fileinfos fi
		INNER JOIN files f on fi.sequence = f.sequence
		LEFT JOIN blocklists bl ON bl.blocklist_hash = f.blocklist_hash
		WHERE f.name_idx = (SELECT idx FROM file_names WHERE name = ?) AND f.local_flags & {{.FlagLocalGlobal}} != 0
	`).Queryx(file)
	if err != nil {
		return protocol.FileInfo{}, false, wrap(err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return protocol.FileInfo{}, false, wrap(err)
		}
		return protocol.FileInfo{}, false, nil
	}
	var ind indirectFI
	if err := rows.Scan(&ind.FiProtobuf, &ind.BlProtobuf); err != nil {
		return protocol.FileInfo{}, false, wrap(err)
	}
	if err := rows.Err(); err != nil {
		return protocol.FileInfo{}, false, wrap(err)
	}
	fi, err := ind.FileInfo()
	if err != nil {
		return protocol.FileInfo{}, false, wrap(err)
	}
	return fi, true, nil
}

func (s *folderDB) GetGlobalAvailability(file string) ([]protocol.DeviceID, error) {
	file = osutil.NormalizedFilename(file)

	// Scan the rows manually instead of Select: the reflection costs a
	// few bytes per call here. Keep the SELECT and the Scan in sync.
	rows, err := s.stmt(`
		SELECT d.device_id FROM files f
		INNER JOIN devices d ON d.idx = f.device_idx
		INNER JOIN files g ON g.version_idx = f.version_idx AND g.name_idx = f.name_idx
		WHERE f.name_idx = (SELECT idx FROM file_names WHERE name = ?) AND g.local_flags & {{.FlagLocalGlobal}} != 0 AND f.device_idx != {{.LocalDeviceIdx}} AND f.local_flags & {{.LocalInvalidFlags}} = 0
		ORDER BY d.device_id
	`).Queryx(file)
	if err != nil {
		return nil, wrap(err)
	}
	defer rows.Close()
	var devStrs []string
	for rows.Next() {
		var devStr string
		if err := rows.Scan(&devStr); err != nil {
			return nil, wrap(err)
		}
		devStrs = append(devStrs, devStr)
	}
	if err := rows.Err(); err != nil {
		return nil, wrap(err)
	}

	devs := make([]protocol.DeviceID, 0, len(devStrs))
	for _, devStr := range devStrs {
		// DeviceIDFromString is pure, so the parse is memoized
		// in folderDB with no invalidation.
		if cached, ok := s.deviceIDCache.Load(devStr); ok {
			if d, ok := cached.(protocol.DeviceID); ok {
				devs = append(devs, d)
				continue
			}
			// Unreachable in practice: only protocol.DeviceID values
			// are ever stored. Fall through and re-parse below.
		}
		d, err := protocol.DeviceIDFromString(devStr)
		if err != nil {
			return nil, wrap(err)
		}
		s.deviceIDCache.Store(devStr, d)
		devs = append(devs, d)
	}

	return devs, nil
}

func (s *folderDB) AllGlobalFiles() (iter.Seq[db.FileMetadata], func() error) {
	// Scan the rows manually instead of iterStructs/StructScan: the
	// Scan arguments are in exactly the SELECT column order below
	// (sequence, name, type, modnanos, size, deleted, localflags) —
	// keep the SELECT and the Scan in sync. The iterator closes the
	// rows when it exits, as iterStructs did.
	rows, err := s.stmt(`
		SELECT f.sequence, n.name, f.type, f.modified as modnanos, f.size, f.deleted, f.local_flags as localflags FROM files f
		INNER JOIN file_names n ON f.name_idx = n.idx
		WHERE f.local_flags & {{.FlagLocalGlobal}} != 0
		ORDER BY n.name
	`).Queryx()
	if err != nil {
		return func(_ func(db.FileMetadata) bool) {}, func() error { return err }
	}

	var retErr error
	it := func(yield func(db.FileMetadata) bool) {
		defer rows.Close()
		for rows.Next() {
			var m db.FileMetadata
			if err := rows.Scan(&m.Sequence, &m.Name, &m.Type, &m.ModNanos, &m.Size, &m.Deleted, &m.LocalFlags); err != nil {
				retErr = err
				break
			}
			if !yield(m) {
				return
			}
		}
		if err := rows.Err(); err != nil && retErr == nil {
			retErr = err
		}
	}
	return itererr.Map(it, func() error { return retErr }, func(m db.FileMetadata) (db.FileMetadata, error) {
		m.Name = osutil.NativeFilename(m.Name)
		return m, nil
	})
}

func (s *folderDB) AllGlobalFilesPrefix(prefix string) (iter.Seq[db.FileMetadata], func() error) {
	if prefix == "" {
		return s.AllGlobalFiles()
	}

	prefix = osutil.NormalizedFilename(prefix)
	end := prefixEnd(prefix)

	// Scan the rows manually instead of iterStructs/StructScan: the
	// Scan arguments are in exactly the SELECT column order below
	// (sequence, name, type, modnanos, size, deleted, localflags) —
	// keep the SELECT and the Scan in sync. The iterator closes the
	// rows when it exits, as iterStructs did.
	rows, err := s.stmt(`
		SELECT f.sequence, n.name, f.type, f.modified as modnanos, f.size, f.deleted, f.local_flags as localflags FROM files f
		INNER JOIN file_names n ON f.name_idx = n.idx
		WHERE n.name >= ? AND n.name < ? AND f.local_flags & {{.FlagLocalGlobal}} != 0
		ORDER BY n.name
	`).Queryx(prefix, end)
	if err != nil {
		return func(_ func(db.FileMetadata) bool) {}, func() error { return err }
	}

	var retErr error
	it := func(yield func(db.FileMetadata) bool) {
		defer rows.Close()
		for rows.Next() {
			var m db.FileMetadata
			if err := rows.Scan(&m.Sequence, &m.Name, &m.Type, &m.ModNanos, &m.Size, &m.Deleted, &m.LocalFlags); err != nil {
				retErr = err
				break
			}
			if !yield(m) {
				return
			}
		}
		if err := rows.Err(); err != nil && retErr == nil {
			retErr = err
		}
	}
	return itererr.Map(it, func() error { return retErr }, func(m db.FileMetadata) (db.FileMetadata, error) {
		m.Name = osutil.NativeFilename(m.Name)
		return m, nil
	})
}

func (s *folderDB) AllNeededGlobalFiles(device protocol.DeviceID, order config.PullOrder, limit, offset int) (iter.Seq[protocol.FileInfo], func() error) {
	var selectOpts string
	switch order {
	case config.PullOrderRandom:
		selectOpts = "ORDER BY RANDOM()"
	case config.PullOrderAlphabetic:
		selectOpts = "ORDER BY n.name ASC"
	case config.PullOrderSmallestFirst:
		selectOpts = "ORDER BY g.size ASC"
	case config.PullOrderLargestFirst:
		selectOpts = "ORDER BY g.size DESC"
	case config.PullOrderOldestFirst:
		selectOpts = "ORDER BY g.modified ASC"
	case config.PullOrderNewestFirst:
		selectOpts = "ORDER BY g.modified DESC"
	}

	if limit <= 0 {
		limit = -1
	}
	offset = max(0, offset)
	selectOpts += " LIMIT ? OFFSET ?"

	if device == protocol.LocalDeviceID {
		return s.neededGlobalFilesLocal(selectOpts, limit, offset)
	}

	return s.neededGlobalFilesRemote(device, selectOpts, limit, offset)
}

func (s *folderDB) neededGlobalFilesLocal(selectOpts string, limit, offset int) (iter.Seq[protocol.FileInfo], func() error) {
	// Select all the non-ignored files with the need bit set. file_names
	// leads the join, pinned with CROSS JOIN: starting from files scans
	// every global row and sorts by name, while starting from the names
	// walks them in order and probes the file per name.
	//
	// For the size/modified orders the join must be a plain JOIN instead:
	// only then is the planner free to drive the query from the partial
	// idx_files_need_size / idx_files_need_modified indexes in ORDER BY
	// order, with no temp B-tree sort. With CROSS JOIN the planner is
	// forced to scan the names first and the indexes are never used.
	// Alphabetic and random keep the CROSS JOIN: without sqlite_stat1
	// the planner picks a worse plan for ORDER BY n.name (a scan via
	// idx_files_need_modified plus a sort) instead of walking the names
	// in order.
	join := "CROSS JOIN"
	if strings.Contains(selectOpts, "g.size") || strings.Contains(selectOpts, "g.modified") {
		join = "JOIN"
	}
	// Scan the rows manually instead of iterStructs[indirectFI]:
	// the reflection in StructScan costs a few bytes per row here. The
	// Scan arguments below are in exactly the SELECT column order
	// above (fiprotobuf, blprotobuf, name, size, modified) — keep
	// the SELECT and the Scan in sync. The iterator closes the
	// rows when it exits, as iterStructs did.
	rows, err := s.stmt(`
		SELECT fi.fiprotobuf, bl.blprotobuf, n.name, g.size, g.modified FROM file_names n
		`+join+` files g ON g.name_idx = n.idx
		INNER JOIN fileinfos fi ON fi.sequence = g.sequence
		LEFT JOIN blocklists bl ON bl.blocklist_hash = g.blocklist_hash
		WHERE g.local_flags & {{.FlagLocalIgnored}} = 0 AND g.local_flags & {{.FlagLocalNeeded}} != 0
	`+selectOpts).Queryx(limit, offset)
	var retErr error
	if err != nil {
		return func(_ func(protocol.FileInfo) bool) {}, func() error { return err }
	}
	it := func(yield func(indirectFI) bool) {
		defer rows.Close()
		for rows.Next() {
			var ind indirectFI
			if err := rows.Scan(&ind.FiProtobuf, &ind.BlProtobuf, &ind.Name, &ind.Size, &ind.Modified); err != nil {
				retErr = err
				break
			}
			if !yield(ind) {
				return
			}
		}
		if err := rows.Err(); err != nil && retErr == nil {
			retErr = err
		}
	}
	return itererr.Map(it, func() error { return retErr }, indirectFI.FileInfo)
}

func (s *folderDB) neededGlobalFilesRemote(device protocol.DeviceID, selectOpts string, limit, offset int) (iter.Seq[protocol.FileInfo], func() error) {
	// Select:
	//
	// - all the valid, non-deleted global files that don't have a
	//   corresponding remote file with the same version.
	//
	// - all the valid, deleted global files that have a corresponding
	//   non-deleted and valid remote file (of any version)
	//
	// The two cases are disjoint in g.deleted, so instead of a UNION
	// ALL they are a single SELECT with an OR. A compound SELECT
	// would also reject ORDER BY RANDOM() (appended by
	// AllNeededGlobalFiles), which a single SELECT accepts.
	//
	// The remote file is probed by device_idx directly (an int),
	// looked up once here from the devices table, instead of joining
	// devices per probe to compare the device_id string. The lookup
	// is a plain read through the cached statement: deviceIdxLocked
	// would write (INSERT ... ON CONFLICT) on a read path. An
	// unknown device yields no rows, which maps to deviceIdx -1;
	// no idx is ever -1, so the probes simply never match.
	var deviceIdx int64 = -1
	if err := s.stmt(`
		SELECT idx FROM devices WHERE device_id = ?
	`).Get(&deviceIdx, device.String()); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return func(_ func(protocol.FileInfo) bool) {}, func() error { return err }
	}

	// file_names leads the join, pinned with CROSS JOIN: starting
	// from files scans every global row and sorts by name, while
	// starting from the names walks them in order and probes the
	// file per name.
	//
	// For the size/modified orders the join must be a plain JOIN
	// instead: only then is the planner free to drive the query
	// from files directly (a scan of g is cheaper than walking the
	// 50k names when ~half of them pass the filter). Alphabetic
	// and random keep the CROSS JOIN, as in
	// neededGlobalFilesLocal.
	join := "CROSS JOIN"
	if strings.Contains(selectOpts, "g.size") || strings.Contains(selectOpts, "g.modified") {
		join = "JOIN"
	}
	// Scan the rows manually instead of iterStructs[indirectFI]:
	// the reflection in StructScan costs a few bytes per row here. The
	// Scan arguments below are in exactly the SELECT column order
	// above (fiprotobuf, num_blocks, name, size, modified) — keep
	// the SELECT and the Scan in sync. The iterator closes the
	// rows when it exits, as iterStructs did.
	rows, err := s.stmt(`
		SELECT fi.fiprotobuf, g.num_blocks, n.name, g.size, g.modified FROM file_names n
		`+join+` files g ON g.name_idx = n.idx
		INNER JOIN fileinfos fi ON fi.sequence = g.sequence
		WHERE g.local_flags & {{.FlagLocalGlobal}} != 0 AND g.local_flags & {{.LocalInvalidFlags}} = 0 AND (
			(NOT g.deleted AND NOT EXISTS (
				SELECT 1 FROM FILES f
				WHERE f.name_idx = g.name_idx AND f.version_idx = g.version_idx AND f.device_idx = ?
			)) OR (g.deleted AND EXISTS (
				SELECT 1 FROM FILES f
				WHERE f.name_idx = g.name_idx AND f.device_idx = ? AND NOT f.deleted AND f.local_flags & {{.LocalInvalidFlags}} = 0
			))
		)
	`+selectOpts).Queryx(
		deviceIdx,
		deviceIdx,
		limit,
		offset,
	)
	var retErr error
	if err != nil {
		return func(_ func(protocol.FileInfo) bool) {}, func() error { return err }
	}
	it := func(yield func(indirectFI) bool) {
		defer rows.Close()
		for rows.Next() {
			var ind indirectFI
			if err := rows.Scan(&ind.FiProtobuf, &ind.NumBlocks, &ind.Name, &ind.Size, &ind.Modified); err != nil {
				retErr = err
				break
			}
			if !yield(ind) {
				return
			}
		}
		if err := rows.Err(); err != nil && retErr == nil {
			retErr = err
		}
	}
	return itererr.Map(it, func() error { return retErr }, func(ind indirectFI) (protocol.FileInfo, error) {
		ind.SkipBlocks = true
		return ind.FileInfo()
	})
}
