// Copyright (C) 2025 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package sqlite

import (
	"database/sql"
	"errors"

	"github.com/syncthing/syncthing/internal/db"
	"github.com/syncthing/syncthing/lib/protocol"
)

type countsRow struct {
	Type       protocol.FileInfoType
	Count      int
	Size       int64
	Deleted    bool
	LocalFlags protocol.FlagLocal `db:"local_flags"`
}

func (s *folderDB) CountLocal(device protocol.DeviceID) (db.Counts, error) {
	// Scan the rows manually instead of Select: reflection per row
	// costs more than the few rows in this table. The Scan arguments
	// are in exactly the SELECT column order below (type, count, size,
	// local_flags, deleted) — keep the SELECT and the Scan in sync.
	// Fast path for the local device: probe by the cached
	// localDeviceIdx instead of joining devices and formatting the
	// device ID string per call. The remote path keeps the join.
	var query string
	var args []any
	if device == protocol.LocalDeviceID {
		query = `
			SELECT s.type, s.count, s.size, s.local_flags, s.deleted FROM counts s
			WHERE s.device_idx = {{.LocalDeviceIdx}} AND s.local_flags & {{.FlagLocalIgnored}} = 0
		`
	} else {
		query = `
			SELECT s.type, s.count, s.size, s.local_flags, s.deleted FROM counts s
			INNER JOIN devices d ON d.idx = s.device_idx
			WHERE d.device_id = ? AND s.local_flags & {{.FlagLocalIgnored}} = 0
		`
		args = []any{device.String()}
	}
	rows, err := s.stmt(query).Queryx(args...)
	if err != nil {
		return db.Counts{}, wrap(err)
	}
	defer rows.Close()
	var res []countsRow
	for rows.Next() {
		var r countsRow
		if err := rows.Scan(&r.Type, &r.Count, &r.Size, &r.LocalFlags, &r.Deleted); err != nil {
			return db.Counts{}, wrap(err)
		}
		res = append(res, r)
	}
	if err := rows.Err(); err != nil {
		return db.Counts{}, wrap(err)
	}
	return summarizeCounts(res), nil
}

func (s *folderDB) CountNeed(device protocol.DeviceID) (db.Counts, error) {
	if device == protocol.LocalDeviceID {
		return s.needSizeLocal()
	}
	return s.needSizeRemote(device)
}

func (s *folderDB) CountGlobal() (db.Counts, error) {
	// Manual Scan instead of Select, same as CountLocal.
	rows, err := s.stmt(`
		SELECT s.type, s.count, s.size, s.local_flags, s.deleted FROM counts s
		WHERE s.local_flags & {{.FlagLocalGlobal}} != 0 AND s.local_flags & {{.LocalInvalidFlags}} = 0
	`).Queryx()
	if err != nil {
		return db.Counts{}, wrap(err)
	}
	defer rows.Close()
	var res []countsRow
	for rows.Next() {
		var r countsRow
		if err := rows.Scan(&r.Type, &r.Count, &r.Size, &r.LocalFlags, &r.Deleted); err != nil {
			return db.Counts{}, wrap(err)
		}
		res = append(res, r)
	}
	if err := rows.Err(); err != nil {
		return db.Counts{}, wrap(err)
	}
	return summarizeCounts(res), nil
}

func (s *folderDB) CountReceiveOnlyChanged() (db.Counts, error) {
	// Manual Scan instead of Select, same as CountLocal.
	rows, err := s.stmt(`
		SELECT s.type, s.count, s.size, s.local_flags, s.deleted FROM counts s
		WHERE local_flags & {{.FlagLocalReceiveOnly}} != 0
	`).Queryx()
	if err != nil {
		return db.Counts{}, wrap(err)
	}
	defer rows.Close()
	var res []countsRow
	for rows.Next() {
		var r countsRow
		if err := rows.Scan(&r.Type, &r.Count, &r.Size, &r.LocalFlags, &r.Deleted); err != nil {
			return db.Counts{}, wrap(err)
		}
		res = append(res, r)
	}
	if err := rows.Err(); err != nil {
		return db.Counts{}, wrap(err)
	}
	return summarizeCounts(res), nil
}

func (s *folderDB) needSizeLocal() (db.Counts, error) {
	// The need size for the local device is the sum of entries with the
	// need bit set. Manual Scan instead of Select, same as CountLocal.
	rows, err := s.stmt(`
		SELECT s.type, s.count, s.size, s.local_flags, s.deleted FROM counts s
		WHERE s.local_flags & {{.FlagLocalNeeded}} != 0
	`).Queryx()
	if err != nil {
		return db.Counts{}, wrap(err)
	}
	defer rows.Close()
	var res []countsRow
	for rows.Next() {
		var r countsRow
		if err := rows.Scan(&r.Type, &r.Count, &r.Size, &r.LocalFlags, &r.Deleted); err != nil {
			return db.Counts{}, wrap(err)
		}
		res = append(res, r)
	}
	if err := rows.Err(); err != nil {
		return db.Counts{}, wrap(err)
	}
	return summarizeCounts(res), nil
}

func (s *folderDB) needSizeRemote(device protocol.DeviceID) (db.Counts, error) {
	// See neededGlobalFilesRemote for commentary as that is the same query without summing.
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
		return db.Counts{}, wrap(err)
	}
	// Scan the rows manually instead of Select: the reflection
	// costs a few bytes per call here. Keep the SELECT and the
	// Scan in sync: the Scan arguments are in exactly the SELECT
	// column order below (type, count, size, local_flags, deleted).
	rows, err := s.stmt(`
		SELECT g.type, count(*) as count, sum(g.size) as size, g.local_flags, g.deleted FROM files g
		WHERE g.local_flags & {{.FlagLocalGlobal}} != 0 AND g.local_flags & {{.LocalInvalidFlags}} = 0 AND (
			(NOT g.deleted AND NOT EXISTS (
				SELECT 1 FROM FILES f
				WHERE f.name_idx = g.name_idx AND f.version_idx = g.version_idx AND f.device_idx = ?
			)) OR (g.deleted AND EXISTS (
				SELECT 1 FROM FILES f
				WHERE f.name_idx = g.name_idx AND f.device_idx = ? AND NOT f.deleted AND f.local_flags & {{.LocalInvalidFlags}} = 0
			))
		)
		GROUP BY g.type, g.local_flags, g.deleted
	`).Queryx(deviceIdx, deviceIdx)
	if err != nil {
		return db.Counts{}, wrap(err)
	}
	defer rows.Close()
	var res []countsRow
	for rows.Next() {
		var r countsRow
		if err := rows.Scan(&r.Type, &r.Count, &r.Size, &r.LocalFlags, &r.Deleted); err != nil {
			return db.Counts{}, wrap(err)
		}
		res = append(res, r)
	}
	if err := rows.Err(); err != nil {
		return db.Counts{}, wrap(err)
	}

	return summarizeCounts(res), nil
}

func summarizeCounts(res []countsRow) db.Counts {
	c := db.Counts{
		DeviceID: protocol.LocalDeviceID,
	}
	for _, r := range res {
		switch {
		case r.Deleted:
			c.Deleted += r.Count
		case r.Type == protocol.FileInfoTypeFile:
			c.Files += r.Count
			c.Bytes += r.Size
		case r.Type == protocol.FileInfoTypeDirectory:
			c.Directories += r.Count
			c.Bytes += r.Size
		case r.Type == protocol.FileInfoTypeSymlink:
			c.Symlinks += r.Count
			c.Bytes += r.Size
		}
	}
	return c
}
