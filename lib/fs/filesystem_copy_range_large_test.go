// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

//go:build linux

package fs

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

// TestCopyRangeLargeSize pins the audit-9 C4 fix: the per-iteration
// request in copy_file_range and sendfile is capped at math.MaxInt32.
// Without the cap, int(size) truncates on 32-bit builds, and a size
// that is a multiple of 2^32 requests a length of 0, so the copy
// fails at once with ErrUnexpectedEOF having copied nothing. With
// the cap, the available bytes are copied first and the copy only
// fails at the end, once the source is exhausted. The error is
// ErrUnexpectedEOF either way — the destination content is what
// distinguishes the two, so the test copies a 1 MiB source with a
// requested size of 1<<32 and checks that the 1 MiB landed. On
// 64-bit builds int(size) never truncates, so the test passes with
// or without the fix there; it only fails on a 32-bit build without
// the cap. The source is small on purpose: exercising the chunking
// with a real > 2 GiB file would take seconds and gigabytes per run.
func TestCopyRangeLargeSize(t *testing.T) {
	const srcSize = 1 << 20
	srcData := make([]byte, srcSize)
	for i := range srcData {
		srcData[i] = byte(i*7 + 1)
	}

	for _, method := range []struct {
		name string
		fn   func(src, dst basicFile, srcOffset, dstOffset, size int64) error
	}{
		{"copy_file_range", copyRangeCopyFileRange},
		{"sendfile", copyRangeSendFile},
	} {
		t.Run(method.name, func(t *testing.T) {
			td := t.TempDir()
			fsys := NewFilesystem(FilesystemTypeBasic, td)

			src, err := fsys.Create("src")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = src.Close() }()
			if _, err := src.Write(srcData); err != nil {
				t.Fatal(err)
			}
			if _, err := src.Seek(0, io.SeekStart); err != nil {
				t.Fatal(err)
			}

			dst, err := fsys.Create("dst")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = dst.Close() }()

			srcBasic, ok := unwrap(src).(basicFile)
			if !ok {
				t.Fatal("src file is not a basic file")
			}
			dstBasic, ok := unwrap(dst).(basicFile)
			if !ok {
				t.Fatal("dst file is not a basic file")
			}

			err = method.fn(srcBasic, dstBasic, 0, 0, 1<<32)
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("copy: err = %v, want %v", err, io.ErrUnexpectedEOF)
			}

			if _, err := dst.Seek(0, io.SeekStart); err != nil {
				t.Fatal(err)
			}
			got := make([]byte, srcSize)
			if _, err := io.ReadFull(dst, got); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, srcData) {
				t.Fatal("destination does not hold the full 1 MiB source: copy stopped before the source was exhausted")
			}
		})
	}
}
