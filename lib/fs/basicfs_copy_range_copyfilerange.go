// Copyright (C) 2019 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

//go:build linux

package fs

import (
	"io"
	"math"
	"syscall"

	"golang.org/x/sys/unix"
)

func init() {
	registerCopyRangeImplementation(CopyRangeMethodCopyFileRange, copyRangeImplementationForBasicFile(copyRangeCopyFileRange))
}

func copyRangeCopyFileRange(src, dst basicFile, srcOffset, dstOffset, size int64) error {
	for size > 0 {
		// Cap the per-iteration request at math.MaxInt32: on 32-bit
		// platforms int is 32 bits wide, so converting a larger
		// remaining size would truncate (a remaining size that is a
		// multiple of 4 GiB would request a length of 0, which the
		// syscall reports as (0, nil) and the loop below turns into
		// io.ErrUnexpectedEOF).
		chunk := size
		if chunk > math.MaxInt32 {
			chunk = math.MaxInt32
		}

		// From MAN page:
		//
		// If off_in is not NULL, then off_in must point to a buffer that
		// specifies the starting offset where bytes from fd_in will be read.
		// 	The file offset of fd_in is not changed, but off_in is adjusted
		// appropriately.
		//
		// Also, even if explicitly not stated, the same is true for dstOffset
		n, err := withFileDescriptors(src, dst, func(srcFd, dstFd uintptr) (int, error) {
			return unix.CopyFileRange(int(srcFd), &srcOffset, int(dstFd), &dstOffset, int(chunk), 0)
		})
		if n == 0 && err == nil {
			return io.ErrUnexpectedEOF
		}
		if err != nil && err != syscall.EAGAIN {
			return err
		}
		if err == syscall.EAGAIN && n <= 0 {
			// EAGAIN with no progress (the syscall returns n == -1
			// on error): retrying here would spin forever if the
			// condition persists, as size never decreases. Return
			// the error instead, so AllWithFallback tries the next
			// method (eventually the standard one, which re-copies
			// from the original offsets over any partial copy).
			return err
		}
		if n > 0 {
			size -= int64(n)
		}
	}
	return nil
}
