// Copyright (C) 2019 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package fs

import (
	"errors"
	"io"
	"sync"
)

func init() {
	registerCopyRangeImplementation(CopyRangeMethodStandard, copyRangeStandard)
}

// copyRangeBufferSize is the chunk size used by the standard copy method.
// Large enough for efficient sequential I/O, small enough that keeping a
// few of them around in the pool below is cheap.
const copyRangeBufferSize = 1 << 20

// copyRangeBuffers holds reusable buffers for the standard copy method, so
// copying does not allocate a fresh multi-megabyte buffer on every call.
// The buffers are only used with ReadAt/WriteAt, which do not move the
// file offsets, so a buffer can safely be reused across calls.
// The buffers are boxed in a pointer: a bare []byte stored in a sync.Pool
// costs an allocation per Get/Put cycle to box the slice header.
var copyRangeBuffers = sync.Pool{
	New: func() any {
		buf := make([]byte, copyRangeBufferSize)
		return &buf
	},
}

func copyRangeStandard(src, dst File, srcOffset, dstOffset, size int64) error {
	if size <= 0 {
		return nil
	}

	// This is the portable fallback, used where no kernel accelerated
	// method is available and as the last resort of AllWithFallback. The
	// accelerated methods (copy_file_range, sendfile, ioctl, duplicate
	// extents) are registered separately and tried before this one.
	//
	// Using os.File.ReadFrom here would require moving the file offsets
	// with Seek, which CopyRange promises not to do, and which would race
	// with concurrent ReadAt users of the same file. So this stays a
	// position independent ReadAt/WriteAt loop; its cost used to be a
	// fresh 4 MiB allocation per call, which the pooled buffer removes.
	buf := copyRangeBuffers.Get().(*[]byte) //nolint:forcetypeassert
	defer copyRangeBuffers.Put(buf)

	// ReadAt and WriteAt do not modify the position of the file.
	for size > 0 {
		chunk := *buf
		if size < int64(len(chunk)) {
			chunk = chunk[:size]
		}
		n, err := src.ReadAt(chunk, srcOffset)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return io.ErrUnexpectedEOF
			}
			return err
		}
		if _, err = dst.WriteAt(chunk[:n], dstOffset); err != nil {
			return err
		}
		srcOffset += int64(n)
		dstOffset += int64(n)
		size -= int64(n)
	}

	return nil
}
