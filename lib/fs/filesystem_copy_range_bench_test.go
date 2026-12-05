// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package fs

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// BenchmarkCopyRangeStandard copies size bytes between two files on the
// basic filesystem using the standard (portable fallback) method. It exists
// to quantify the pooled buffer change in copyRangeStandard: throughput
// should stay the same while allocations per call drop to near zero.
func BenchmarkCopyRangeStandard(b *testing.B) {
	for _, size := range []int64{128 << 10, 1 << 20, 16 << 20} {
		b.Run(formatSize(size), func(b *testing.B) {
			benchmarkCopyRange(b, CopyRangeMethodStandard, size)
		})
	}
}

// BenchmarkCopyRangeCopyFileRange is the kernel accelerated reference point
// for BenchmarkCopyRangeStandard on Linux.
func BenchmarkCopyRangeCopyFileRange(b *testing.B) {
	for _, size := range []int64{128 << 10, 1 << 20, 16 << 20} {
		b.Run(formatSize(size), func(b *testing.B) {
			benchmarkCopyRange(b, CopyRangeMethodCopyFileRange, size)
		})
	}
}

func benchmarkCopyRange(b *testing.B, method CopyRangeMethod, size int64) {
	b.Helper()
	dir := b.TempDir()
	fsys := NewFilesystem(FilesystemTypeBasic, dir)

	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i)
	}
	if err := os.WriteFile(filepath.Join(dir, "src"), data, 0o644); err != nil {
		b.Fatal(err)
	}

	src, err := fsys.OpenFile("src", os.O_RDONLY, 0)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = src.Close() }()

	dst, err := fsys.OpenFile("dst", os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = dst.Close() }()

	// Warm up once so the first timed iteration is not measuring setup.
	if err := CopyRange(method, src, dst, 0, 0, size); err != nil {
		b.Skipf("copy method %v not supported here: %v", method, err)
	}

	b.SetBytes(size)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := CopyRange(method, src, dst, 0, 0, size); err != nil {
			b.Fatal(err)
		}
	}
}

func formatSize(n int64) string {
	if n >= 1<<20 {
		return fmt.Sprintf("%dMiB", n/(1<<20))
	}
	return fmt.Sprintf("%dKiB", n/(1<<10))
}
