-- Copyright (C) 2026 The Syncthing Authors.
--
-- This Source Code Form is subject to the terms of the Mozilla Public
-- License, v. 2.0. If a copy of the MPL was not distributed with this file,
-- You can obtain one at https://mozilla.org/MPL/2.0/.

-- Track the number of blocks per file, so the remote-need iteration can
-- report the block count without transferring the blocklist blob.
-- The column is nullable on purpose: pre-existing rows get NULL here and
-- are filled in by the Go backfill in openFolderDB, which decodes the
-- blocklist blob (the only place the count exists for remote-origin
-- files, whose blocks never enter the blocks table). A SQL backfill from
-- the blocks table would wrongly report 0 for those files. New rows get
-- the count from Update, and new databases get the column NOT NULL from
-- the schema.
ALTER TABLE files
    ADD COLUMN num_blocks INTEGER
;
-- Look up local files by (device, sequence) for delta index / cluster
-- config, without scanning all local files and sorting.
CREATE INDEX IF NOT EXISTS files_device_sequence ON files (device_idx, sequence)
;
