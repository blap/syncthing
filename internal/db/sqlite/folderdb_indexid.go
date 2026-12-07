// Copyright (C) 2025 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package sqlite

import (
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/syncthing/syncthing/lib/protocol"
)

func (s *folderDB) GetIndexID(device protocol.DeviceID) (protocol.IndexID, error) {
	// Try a fast read-only query to begin with. If it does not find the ID
	// we'll do the full thing under a lock. The local device is probed
	// by the cached localDeviceIdx instead of joining devices and
	// formatting the device ID string per call.
	var indexID string
	var err error
	if device == protocol.LocalDeviceID {
		err = s.stmt(`
			SELECT index_id FROM indexids WHERE device_idx = {{.LocalDeviceIdx}}
		`).Get(&indexID)
	} else {
		err = s.stmt(`
			SELECT i.index_id FROM indexids i
			INNER JOIN devices d ON d.idx  = i.device_idx
			WHERE d.device_id = ?
		`).Get(&indexID, device.String())
	}
	if err == nil && indexID != "" {
		idx, err := indexIDFromHex(indexID)
		return idx, wrap(err, "select")
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, wrap(err, "select")
	}
	if device != protocol.LocalDeviceID {
		// For non-local devices we do not create the index ID, so return
		// zero anyway if we don't have one.
		return 0, nil
	}

	s.updateLock.Lock()
	defer s.updateLock.Unlock()

	// We are now operating only for the local device ID

	if err := s.stmt(`
		SELECT index_id FROM indexids WHERE device_idx = {{.LocalDeviceIdx}}
	`).Get(&indexID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, wrap(err, "select local")
	}

	if indexID == "" {
		// Generate a new index ID. Some trickiness in the query as we need
		// to find the max sequence of local files if there already exist
		// any.
		id := protocol.NewIndexID()
		if _, err := s.stmt(`
			INSERT INTO indexids (device_idx, index_id, sequence)
				SELECT {{.LocalDeviceIdx}}, ?, COALESCE(MAX(sequence), 0) FROM files
				WHERE device_idx = {{.LocalDeviceIdx}}
			ON CONFLICT DO UPDATE SET index_id = ?
		`).Exec(indexIDToHex(id), indexIDToHex(id)); err != nil {
			return 0, wrap(err, "insert")
		}
		return id, nil
	}

	return indexIDFromHex(indexID)
}

func (s *folderDB) SetIndexID(device protocol.DeviceID, id protocol.IndexID) error {
	s.updateLock.Lock()
	defer s.updateLock.Unlock()

	deviceIdx, err := s.deviceIdxLocked(device)
	if err != nil {
		return wrap(err, "device idx")
	}

	if _, err := s.stmt(`
		INSERT OR REPLACE INTO indexids (device_idx, index_id, sequence) values (?, ?, 0)
	`).Exec(deviceIdx, indexIDToHex(id)); err != nil {
		return wrap(err, "insert")
	}
	return nil
}

func (s *folderDB) DropAllIndexIDs() error {
	s.updateLock.Lock()
	defer s.updateLock.Unlock()
	_, err := s.stmt(`DELETE FROM indexids`).Exec()
	return wrap(err)
}

func (s *folderDB) GetDeviceSequence(device protocol.DeviceID) (int64, error) {
	var res sql.NullInt64
	var err error
	if device == protocol.LocalDeviceID {
		// Fast path for the local device: probe by the cached
		// localDeviceIdx instead of joining devices and formatting
		// the device ID string per call.
		err = s.stmt(`
			SELECT sequence FROM indexids WHERE device_idx = {{.LocalDeviceIdx}}
		`).Get(&res)
	} else {
		err = s.stmt(`
			SELECT sequence FROM indexids i
			INNER JOIN devices d ON d.idx = i.device_idx
			WHERE d.device_id = ?
		`).Get(&res, device.String())
	}
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, wrap(err)
	}
	if !res.Valid {
		return 0, nil
	}
	return res.Int64, nil
}

func (s *folderDB) RemoteSequences() (map[protocol.DeviceID]int64, error) {
	// Scan the rows manually instead of iterStructs/StructScan: the
	// reflection costs a few bytes per call here. Keep the SELECT and
	// the Scan in sync.
	rows, err := s.stmt(`
		SELECT d.device_id AS device, i.sequence AS seq FROM indexids i
		INNER JOIN devices d ON d.idx = i.device_idx
		WHERE i.device_idx != {{.LocalDeviceIdx}}
	`).Queryx()
	if err != nil {
		return nil, wrap(err)
	}
	defer rows.Close()

	res := make(map[protocol.DeviceID]int64)
	for rows.Next() {
		var device string
		var seq int64
		if err := rows.Scan(&device, &seq); err != nil {
			return nil, wrap(err)
		}
		// DeviceIDFromString is pure, so the parse is memoized
		// in folderDB with no invalidation.
		var dev protocol.DeviceID
		cached, ok := s.deviceIDCache.Load(device)
		if ok {
			dev, ok = cached.(protocol.DeviceID)
		}
		if !ok {
			d, err := protocol.DeviceIDFromString(device)
			if err != nil {
				return nil, wrap(err, "device ID")
			}
			s.deviceIDCache.Store(device, d)
			dev = d
		}
		res[dev] = seq
	}
	if err := rows.Err(); err != nil {
		return nil, wrap(err)
	}
	return res, nil
}

func indexIDFromHex(s string) (protocol.IndexID, error) {
	bs, err := hex.DecodeString(s)
	if err != nil {
		return 0, fmt.Errorf("indexIDFromHex: %q: %w", s, err)
	}
	var id protocol.IndexID
	if err := id.Unmarshal(bs); err != nil {
		return 0, fmt.Errorf("indexIDFromHex: %q: %w", s, err)
	}
	return id, nil
}

func indexIDToHex(i protocol.IndexID) string {
	bs, _ := i.Marshal()
	return hex.EncodeToString(bs)
}
