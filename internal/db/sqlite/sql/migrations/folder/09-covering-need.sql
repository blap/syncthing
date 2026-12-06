-- Copyright (C) 2026 The Syncthing Authors.
--
-- This Source Code Form is subject to the terms of the Mozilla Public
-- License, v. 2.0. If a copy of the MPL was not distributed with this file,
-- You can obtain one at https://mozilla.org/MPL/2.0/.

-- Covering index for the correlated probe in neededGlobalFilesRemote /
-- needSizeRemote: the subquery looks up the remote file by (device, name)
-- and compares its version, so (device_idx, name_idx, version_idx) lets
-- the probe read version_idx from the index without touching the table
-- row. It must be a separate index: extending the UNIQUE files_device_name
-- index would break its uniqueness.
CREATE INDEX IF NOT EXISTS idx_files_dev_name_ver ON files (device_idx, name_idx, version_idx)
;
