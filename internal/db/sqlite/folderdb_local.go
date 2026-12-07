// Copyright (C) 2025 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package sqlite

import (
	"encoding/base64"
	"fmt"
	"io"
	"iter"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/syncthing/syncthing/internal/db"
	"github.com/syncthing/syncthing/internal/itererr"
	"github.com/syncthing/syncthing/lib/osutil"
	"github.com/syncthing/syncthing/lib/protocol"
)

func (s *folderDB) GetDeviceFile(device protocol.DeviceID, file string) (protocol.FileInfo, bool, error) {
	file = osutil.NormalizedFilename(file)

	// Scan the row manually instead of Get/StructScan: the reflection
	// costs a few bytes per call here. Keep the SELECT and the Scan in
	// sync.
	var rows *sqlx.Rows
	var err error
	if device == protocol.LocalDeviceID {
		// Fast path for the local device: probe by the cached
		// localDeviceIdx instead of joining devices and formatting
		// the device ID string per call. All production callers
		// use LocalDeviceID here.
		rows, err = s.stmt(`
			SELECT fi.fiprotobuf, bl.blprotobuf FROM fileinfos fi
			INNER JOIN files f on fi.sequence = f.sequence
			LEFT JOIN blocklists bl ON bl.blocklist_hash = f.blocklist_hash
			WHERE f.device_idx = {{.LocalDeviceIdx}} AND f.name_idx = (SELECT idx FROM file_names WHERE name = ?)
		`).Queryx(file)
	} else {
		rows, err = s.stmt(`
			SELECT fi.fiprotobuf, bl.blprotobuf FROM fileinfos fi
			INNER JOIN files f on fi.sequence = f.sequence
			LEFT JOIN blocklists bl ON bl.blocklist_hash = f.blocklist_hash
			INNER JOIN devices d ON f.device_idx = d.idx
			INNER JOIN file_names n ON f.name_idx = n.idx
			WHERE d.device_id = ? AND n.name = ?
		`).Queryx(device.String(), file)
	}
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
		return protocol.FileInfo{}, false, wrap(err, "indirect")
	}
	return fi, true, nil
}

func (s *folderDB) AllLocalFiles(device protocol.DeviceID) (iter.Seq[protocol.FileInfo], func() error) {
	// Scan the rows manually instead of iterStructs/StructScan: the
	// Scan arguments are in exactly the SELECT column order below
	// (fiprotobuf, blprotobuf) — keep the SELECT and the Scan in sync.
	// The iterator closes the rows when it exits, as iterStructs did.
	rows, err := s.stmt(`
		SELECT fi.fiprotobuf, bl.blprotobuf FROM fileinfos fi
		INNER JOIN files f on fi.sequence = f.sequence
		LEFT JOIN blocklists bl ON bl.blocklist_hash = f.blocklist_hash
		INNER JOIN devices d ON d.idx = f.device_idx
		WHERE d.device_id = ?
	`).Queryx(device.String())
	if err != nil {
		return func(_ func(protocol.FileInfo) bool) {}, func() error { return err }
	}

	var retErr error
	it := func(yield func(indirectFI) bool) {
		defer rows.Close()
		for rows.Next() {
			var ind indirectFI
			if err := rows.Scan(&ind.FiProtobuf, &ind.BlProtobuf); err != nil {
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

func (s *folderDB) AllLocalFilesBySequence(device protocol.DeviceID, startSeq int64, limit int) (iter.Seq[protocol.FileInfo], func() error) {
	if limit <= 0 {
		limit = -1
	}
	// Scan the rows manually instead of iterStructs/StructScan: the
	// Scan arguments are in exactly the SELECT column order below
	// (fiprotobuf, blprotobuf) — keep the SELECT and the Scan in sync.
	// The iterator closes the rows when it exits, as iterStructs did.
	//
	// For the local device, probe by the cached localDeviceIdx instead
	// of joining devices and formatting the device ID string per call:
	// the only production caller is the delta index send, always
	// local. Remote devices keep the join.
	var rows *sqlx.Rows
	var err error
	if device == protocol.LocalDeviceID {
		rows, err = s.stmt(`
			SELECT fi.fiprotobuf, bl.blprotobuf FROM fileinfos fi
			INNER JOIN files f on fi.sequence = f.sequence
			LEFT JOIN blocklists bl ON bl.blocklist_hash = f.blocklist_hash
			WHERE f.device_idx = {{.LocalDeviceIdx}} AND f.sequence >= ?
			ORDER BY f.sequence LIMIT ?
		`).Queryx(startSeq, limit)
	} else {
		rows, err = s.stmt(`
			SELECT fi.fiprotobuf, bl.blprotobuf FROM fileinfos fi
			INNER JOIN files f on fi.sequence = f.sequence
			LEFT JOIN blocklists bl ON bl.blocklist_hash = f.blocklist_hash
			INNER JOIN devices d ON d.idx = f.device_idx
			WHERE d.device_id = ? AND f.sequence >= ?
			ORDER BY f.sequence LIMIT ?
		`).Queryx(device.String(), startSeq, limit)
	}
	if err != nil {
		return func(_ func(protocol.FileInfo) bool) {}, func() error { return err }
	}

	var retErr error
	it := func(yield func(indirectFI) bool) {
		defer rows.Close()
		for rows.Next() {
			var ind indirectFI
			if err := rows.Scan(&ind.FiProtobuf, &ind.BlProtobuf); err != nil {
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

func (s *folderDB) AllLocalFilesWithPrefix(device protocol.DeviceID, prefix string) (iter.Seq[protocol.FileInfo], func() error) {
	if prefix == "" {
		return s.AllLocalFiles(device)
	}

	prefix = osutil.NormalizedFilename(prefix)
	end := prefixEnd(prefix)

	// Scan the rows manually instead of iterStructs/StructScan: the
	// Scan arguments are in exactly the SELECT column order below
	// (fiprotobuf, blprotobuf) — keep the SELECT and the Scan in sync.
	// The iterator closes the rows when it exits, as iterStructs did.
	rows, err := s.stmt(`
		SELECT fi.fiprotobuf, bl.blprotobuf FROM file_names n
		CROSS JOIN files f ON f.name_idx = n.idx
		INNER JOIN fileinfos fi ON fi.sequence = f.sequence
		LEFT JOIN blocklists bl ON bl.blocklist_hash = f.blocklist_hash
		INNER JOIN devices d ON d.idx = f.device_idx
		WHERE d.device_id = ? AND n.name >= ? AND n.name < ?
	`).Queryx(device.String(), prefix, end)
	if err != nil {
		return func(_ func(protocol.FileInfo) bool) {}, func() error { return err }
	}

	var retErr error
	it := func(yield func(indirectFI) bool) {
		defer rows.Close()
		for rows.Next() {
			var ind indirectFI
			if err := rows.Scan(&ind.FiProtobuf, &ind.BlProtobuf); err != nil {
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

func (s *folderDB) AllLocalFilesWithBlocksHash(h []byte) (iter.Seq[db.FileMetadata], func() error) {
	// Scan the rows manually instead of iterStructs/StructScan: the
	// Scan arguments are in exactly the SELECT column order below
	// (sequence, name, type, modnanos, size, deleted, localflags) —
	// keep the SELECT and the Scan in sync.
	rows, err := s.stmt(`
		SELECT f.sequence, n.name, f.type, f.modified as modnanos, f.size, f.deleted, f.local_flags as localflags FROM files f
		INNER JOIN file_names n ON f.name_idx = n.idx
		WHERE f.device_idx = {{.LocalDeviceIdx}} AND f.blocklist_hash = ?
	`).Queryx(h)
	if err != nil {
		return func(_ func(db.FileMetadata) bool) {}, func() error { return err }
	}

	var retErr error
	return func(yield func(db.FileMetadata) bool) {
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
	}, func() error { return retErr }
}

func (s *folderDB) AllLocalBlocksWithHash(hash []byte) (iter.Seq[db.BlockMapEntry], func() error) {
	// We involve the files table in this select because deletion of blocks
	// & blocklists is deferred (garbage collected) while the files list is
	// not. This filters out blocks that are in fact deleted.
	//
	// The blocks table leads the join, pinned with CROSS JOIN: starting
	// from files probes the blocks primary key once per local file even
	// when the hash matches a single file. The LEFT JOIN of the old query
	// was already dead (WHERE b.hash = ? nulls it), so the result rows
	// are identical.
	//
	// Scan the rows manually instead of iterStructs/StructScan: the
	// Scan arguments are in exactly the SELECT column order below
	// (blocklisthash, blockindex, offset, size, filename) — keep the
	// SELECT and the Scan in sync.
	rows, err := s.stmt(`
		SELECT f.blocklist_hash as blocklisthash, b.idx as blockindex, b.offset, b.size, n.name as filename FROM blocks b
		CROSS JOIN files f ON f.blocklist_hash = b.blocklist_hash
		INNER JOIN file_names n ON f.name_idx = n.idx
		WHERE f.device_idx = {{.LocalDeviceIdx}} AND b.hash = ?
	`).Queryx(hash)
	if err != nil {
		return func(_ func(db.BlockMapEntry) bool) {}, func() error { return err }
	}

	var retErr error
	return func(yield func(db.BlockMapEntry) bool) {
		defer rows.Close()
		for rows.Next() {
			var e db.BlockMapEntry
			if err := rows.Scan(&e.BlocklistHash, &e.BlockIndex, &e.Offset, &e.Size, &e.FileName); err != nil {
				retErr = err
				break
			}
			if !yield(e) {
				return
			}
		}
		if err := rows.Err(); err != nil && retErr == nil {
			retErr = err
		}
	}, func() error { return retErr }
}

func (s *folderDB) ListDevicesForFolder() ([]protocol.DeviceID, error) {
	// Scan the rows manually instead of Select: the reflection costs a
	// few bytes per call here. Keep the SELECT and the Scan in sync.
	rows, err := s.stmt(`
		SELECT DISTINCT d.device_id FROM counts s
		INNER JOIN devices d ON d.idx = s.device_idx
		WHERE s.count > 0 AND s.device_idx != {{.LocalDeviceIdx}}
		ORDER BY d.device_id
	`).Queryx()
	if err != nil {
		return nil, wrap(err)
	}
	defer rows.Close()
	var res []string
	for rows.Next() {
		var devStr string
		if err := rows.Scan(&devStr); err != nil {
			return nil, wrap(err)
		}
		res = append(res, devStr)
	}
	if err := rows.Err(); err != nil {
		return nil, wrap(err)
	}

	devs := make([]protocol.DeviceID, len(res))
	for i, devStr := range res {
		// DeviceIDFromString is pure, so the parse is memoized
		// in folderDB with no invalidation.
		if cached, ok := s.deviceIDCache.Load(devStr); ok {
			if d, ok := cached.(protocol.DeviceID); ok {
				devs[i] = d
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
		devs[i] = d
	}
	return devs, nil
}

func (s *folderDB) DebugCounts(out io.Writer) error {
	type deviceCountsRow struct {
		countsRow

		DeviceID string
	}

	delMap := map[bool]string{
		true:  "del",
		false: "---",
	}

	var res []deviceCountsRow
	if err := s.stmt(`
		SELECT d.device_id as deviceid, s.type, s.count, s.size, s.local_flags, s.deleted FROM counts s
		INNER JOIN devices d ON d.idx = s.device_idx
	`).Select(&res); err != nil {
		return wrap(err)
	}

	tw := tabwriter.NewWriter(out, 2, 2, 2, ' ', 0)
	fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", "DEVICE", "TYPE", "FLAGS", "DELETED", "COUNT", "SIZE")
	for _, row := range res {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%d\n", shortDevice(row.DeviceID), shortType(row.Type), row.LocalFlags.HumanString(), delMap[row.Deleted], row.Count, row.Size)
	}
	return tw.Flush()
}

func (s *folderDB) DebugFilePattern(out io.Writer, name string) error {
	type hashFileMetadata struct {
		db.FileMetadata

		Version       dbVector
		BlocklistHash []byte
		DeviceID      string
	}
	name = "%" + name + "%"
	res := itererr.Zip(iterStructs[hashFileMetadata](s.stmt(`
		SELECT f.sequence, n.name, f.type, f.modified as modnanos, f.size, f.deleted, f.local_flags as localflags, v.version, f.blocklist_hash as blocklisthash, d.device_id as deviceid FROM files f
		INNER JOIN devices d ON d.idx = f.device_idx
		INNER JOIN file_names n ON n.idx = f.name_idx
		INNER JOIN file_versions v ON v.idx = f.version_idx
		WHERE n.name LIKE ?
		ORDER BY n.name, f.device_idx
	`).Queryx(name)))

	delMap := map[bool]string{
		true:  "del",
		false: "---",
	}

	tw := tabwriter.NewWriter(out, 2, 2, 2, ' ', 0)
	fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", "DEVICE", "TYPE", "NAME", "SEQUENCE", "DELETED", "MODIFIED", "SIZE", "FLAGS", "VERSION", "BLOCKLIST")
	for row, err := range res {
		if err != nil {
			return err
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\t%d\t%s\t%s\t%s\n", shortDevice(row.DeviceID), shortType(row.Type), row.Name, row.Sequence, delMap[row.Deleted], row.ModTime().UTC().Format(time.RFC3339Nano), row.Size, row.LocalFlags.HumanString(), row.Version.HumanString(), shortHash(row.BlocklistHash))
	}
	return tw.Flush()
}

func shortDevice(s string) string {
	if dev, err := protocol.DeviceIDFromString(s); err == nil && dev == protocol.LocalDeviceID {
		return "-local-"
	}
	short, _, _ := strings.Cut(s, "-")
	return short
}

func shortType(t protocol.FileInfoType) string {
	return strings.TrimPrefix(t.String(), "FILE_INFO_TYPE_")
}

func shortHash(bs []byte) string {
	if len(bs) == 0 {
		return "-nil-"
	}
	return base64.RawStdEncoding.EncodeToString(bs)[:8]
}
