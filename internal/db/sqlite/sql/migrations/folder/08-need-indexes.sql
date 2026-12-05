-- Copyright (C) 2026 The Syncthing Authors.
--
-- This Source Code Form is subject to the terms of the Mozilla Public
-- License, v. 2.0. If a copy of the MPL was not distributed with this file,
-- You can obtain one at https://mozilla.org/MPL/2.0/.

-- Partial indexes for the local-need iteration ordered by size or
-- modification time (neededGlobalFilesLocal). The predicate matches the
-- query's WHERE clause exactly (32 = FlagLocalNeeded, 2 =
-- FlagLocalIgnored), so the SQLite partial-index implication prover
-- accepts it and the planner can drive the query from the index in
-- ORDER BY order with no temp B-tree sort. The query must use a plain
-- JOIN (not CROSS JOIN) for the planner to reorder the join; see
-- neededGlobalFilesLocal.
CREATE INDEX IF NOT EXISTS idx_files_need_size ON files (size)
    WHERE local_flags & 32 != 0 AND local_flags & 2 = 0
;
CREATE INDEX IF NOT EXISTS idx_files_need_modified ON files (modified)
    WHERE local_flags & 32 != 0 AND local_flags & 2 = 0
;
