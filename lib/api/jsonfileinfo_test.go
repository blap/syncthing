// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package api

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/syncthing/syncthing/lib/protocol"
)

// TestJsonFileInfoGolden verifies that the hand-built JSON in
// jsonFileInfo.MarshalJSON stays byte-identical to marshaling the
// fileIntfJSON struct (the old implementation) across all 18 fields,
// including the two traps: the file name must go through encoding/json
// escaping (<, >, &, U+2028/29, controls as \u00xx) and a Modified
// time outside [0, 9999] must preserve the time.Time.MarshalJSON error.
func TestJsonFileInfoGolden(t *testing.T) {
	blocks500 := make([]protocol.BlockInfo, 500)
	for i := range blocks500 {
		h := make([]byte, 32)
		h[0] = byte(i)
		h[1] = byte(i >> 8)
		blocks500[i] = protocol.BlockInfo{Hash: h, Size: 131072, Offset: int64(i) * 131072}
	}
	hash32 := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31, 32}

	cases := []struct {
		name string
		fi   protocol.FileInfo
	}{
		{
			name: "typical 500 blocks",
			fi: protocol.FileInfo{
				Name:         "some/path/file.dat",
				Type:         protocol.FileInfoTypeFile,
				Size:         500 * 131072,
				ModifiedS:    time.Date(2026, 12, 5, 10, 30, 0, 123456789, time.UTC).Unix(),
				ModifiedNs:   123456789,
				ModifiedBy:   12345,
				Version:      protocol.Vector{Counters: []protocol.Counter{{ID: 12345, Value: 3}, {ID: 67890, Value: 7}}},
				Sequence:     42,
				Blocks:       blocks500,
				BlocksHash:   hash32,
				Permissions:  0o644,
				RawBlockSize: 131072,
				Platform:     protocol.PlatformData{Unix: &protocol.UnixData{OwnerName: "bruno", GroupName: "bruno", UID: 1000, GID: 1000}},
			},
		},
		{
			name: "name with HTML, control and unicode",
			fi: protocol.FileInfo{
				Name:        "a<b>&\"q\"\u2028\x01ü.txt",
				Type:        protocol.FileInfoTypeFile,
				Size:        123,
				ModifiedS:   time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).Unix(),
				ModifiedBy:  999,
				Version:     protocol.Vector{Counters: []protocol.Counter{{ID: 1, Value: 1}}},
				Sequence:    7,
				Blocks:      []protocol.BlockInfo{{Hash: hash32, Size: 123, Offset: 0}},
				BlocksHash:  hash32,
				Permissions: 0o600,
			},
		},
		{
			name: "deleted, no permissions, nil hash",
			fi: protocol.FileInfo{
				Name:               "gone.txt",
				Type:               protocol.FileInfoTypeFile,
				Size:               0,
				ModifiedS:          time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC).Unix(),
				ModifiedBy:         42,
				Version:            protocol.Vector{Counters: []protocol.Counter{{ID: 42, Value: 2}}},
				Sequence:           99,
				BlocksHash:         nil,
				PreviousBlocksHash: []byte{},
				Deleted:            true,
				NoPermissions:      true,
			},
		},
		{
			name: "directory, empty version, no modified-by",
			fi: protocol.FileInfo{
				Name:        "somedir",
				Type:        protocol.FileInfoTypeDirectory,
				ModifiedS:   time.Date(2024, 3, 4, 5, 6, 7, 0, time.UTC).Unix(),
				Version:     protocol.Vector{},
				Sequence:    3,
				Permissions: 0o755,
			},
		},
		{
			name: "permissions zero still rendered",
			fi: protocol.FileInfo{
				Name:        "noperm",
				Type:        protocol.FileInfoTypeFile,
				Size:        10,
				ModifiedS:   time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC).Unix(),
				Version:     protocol.Vector{Counters: []protocol.Counter{{ID: 7, Value: 1}}},
				Sequence:    5,
				Permissions: 0,
			},
		},
		{
			name: "year 10000 preserves the error",
			fi: protocol.FileInfo{
				Name:      "future",
				Type:      protocol.FileInfoTypeFile,
				ModifiedS: time.Date(10000, 1, 2, 3, 4, 5, 0, time.UTC).Unix(),
				Version:   protocol.Vector{Counters: []protocol.Counter{{ID: 1, Value: 1}}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wantStruct := fileIntfJSONMap(tc.fi)
			wantStruct.NumBlocks = len(tc.fi.Blocks)
			want, wantErr := json.Marshal(wantStruct)
			got, gotErr := json.Marshal(jsonFileInfo(tc.fi))
			if (wantErr == nil) != (gotErr == nil) {
				t.Fatalf("error mismatch: old=%v new=%v", wantErr, gotErr)
			}
			if wantErr != nil {
				// The error itself is preserved (same underlying
				// time.Time error), but encoding/json wraps it with
				// the name of the type whose MarshalJSON failed, so
				// the wrapped text differs: "time.Time" for the
				// struct path, "api.jsonFileInfo" for the manual
				// path. Compare only the stable core of the
				// underlying error text: Go 1.27's encoding/json
				// wraps the nested time.Time error without the
				// "Time.MarshalJSON: " prefix (the manual path
				// still carries it), so the full prefix is not a
				// stable comparison across Go versions.
				const yearErr = "year outside of range [0,9999]"
				if !strings.Contains(wantErr.Error(), yearErr) || !strings.Contains(gotErr.Error(), yearErr) {
					t.Fatalf("error text mismatch: old=%v new=%v", wantErr, gotErr)
				}
				if got != nil {
					t.Fatalf("expected nil output on error, got %q", got)
				}
				return
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("JSON differs:\n got: %s\nwant: %s", got, want)
			}
			// All 18 fields present: decode both and compare field by field.
			var gotMap, wantMap map[string]any
			if err := json.Unmarshal(got, &gotMap); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(want, &wantMap); err != nil {
				t.Fatal(err)
			}
			if len(gotMap) != 18 && !(tc.fi.NoPermissions && len(gotMap) == 17) {
				// 18 fields, minus permissions when NoPermissions.
				t.Fatalf("expected 18 fields (17 without permissions), got %d: %v", len(gotMap), gotMap)
			}
			for k, wv := range wantMap {
				gv, ok := gotMap[k]
				if !ok {
					t.Fatalf("missing field %q", k)
				}
				if !jsonEqual(gv, wv) {
					t.Fatalf("field %q differs: got %v want %v", k, gv, wv)
				}
			}
		})
	}
}

func jsonEqual(a, b any) bool {
	ab, _ := json.Marshal(a)
	bb, _ := json.Marshal(b)
	return bytes.Equal(ab, bb)
}
