-- Copyright (C) 2026 The Syncthing Authors.
--
-- This Source Code Form is subject to the terms of the Mozilla Public
-- License, v. 2.0. If a copy of the MPL was not distributed with this file,
-- You can obtain one at https://mozilla.org/MPL/2.0/.

-- Partial indexes for the global files needed by a remote device,
-- ordered by size or modification time (neededGlobalFilesRemote).
-- The predicate matches the query: only global rows (FlagLocalGlobal
-- = 16) that are not invalid (LocalInvalidFlags = 79). Only the
-- size/modified orders benefit; the default random order and the
-- alphabetical order do not use these indexes.
CREATE INDEX IF NOT EXISTS idx_a6_global_size ON files (size)
    WHERE local_flags & 16 != 0 AND local_flags & 79 = 0
;
CREATE INDEX IF NOT EXISTS idx_a6_global_modified ON files (modified)
    WHERE local_flags & 16 != 0 AND local_flags & 79 = 0
;
