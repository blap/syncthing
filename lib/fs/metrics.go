// Copyright (C) 2023 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package fs

import (
	"context"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/syncthing/syncthing/lib/protocol"
)

var (
	metricTotalOperationSeconds = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "syncthing",
		Subsystem: "fs",
		Name:      "operation_seconds_total",
		Help:      "Total time spent in filesystem operations, per filesystem root and operation",
	}, []string{"root", "operation"})
	metricTotalOperationsCount = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "syncthing",
		Subsystem: "fs",
		Name:      "operations_total",
		Help:      "Total number of filesystem operations, per filesystem root and operation",
	}, []string{"root", "operation"})
	metricTotalBytesCount = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "syncthing",
		Subsystem: "fs",
		Name:      "operation_bytes_total",
		Help:      "Total number of filesystem bytes transferred, per filesystem root and operation",
	}, []string{"root", "operation"})
)

const (
	// fs operations
	metricOpChmod         = "chmod"
	metricOpLchmod        = "lchmod"
	metricOpChtimes       = "chtimes"
	metricOpCreate        = "create"
	metricOpCreateSymlink = "createsymlink"
	metricOpDirNames      = "dirnames"
	metricOpLstat         = "lstat"
	metricOpMkdir         = "mdkir"
	metricOpMkdirAll      = "mkdirall"
	metricOpOpen          = "open"
	metricOpOpenFile      = "openfile"
	metricOpReadSymlink   = "readsymlink"
	metricOpRemove        = "remove"
	metricOpRemoveAll     = "removeall"
	metricOpRename        = "rename"
	metricOpStat          = "stat"
	metricOpWalk          = "walk"
	metricOpWatch         = "watch"
	metricOpHide          = "hide"
	metricOpUnhide        = "unhide"
	metricOpGlob          = "glob"
	metricOpRoots         = "roots"
	metricOpUsage         = "usage"
	metricOpType          = "type"
	metricOpURI           = "uri"
	metricOpOptions       = "options"
	metricOpSameFile      = "samefile"
	metricOpPlatformData  = "platformdata"
	metricOpGetXattr      = "getxattr"
	metricOpSetXattr      = "setxattr"

	// file operations
	metricOpRead     = "read"
	metricOpReadAt   = "readat"
	metricOpWrite    = "write"
	metricOpWriteAt  = "writeat"
	metricOpTruncate = "truncate"
	metricOpSeek     = "seek"
	metricOpSync     = "sync"
	metricOpClose    = "close"
	metricOpName     = "name"
)

type metricsFS struct {
	next Filesystem

	// mu guards root and counters. The cached counters are the
	// prometheus.Counter children for (root, op), so the per-operation
	// accounting below needs no label hashing or vector lookup. The
	// counters are held behind a pointer so the closure returned by
	// account captures a single word instead of three interfaces.
	mu       sync.Mutex
	root     string
	counters map[string]*[3]prometheus.Counter
}

var _ Filesystem = (*metricsFS)(nil)

func (m *metricsFS) account(op string) func(bytes int) {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		// The root of the wrapped filesystem never changes.
		m.root = m.next.URI()
	}
	counters, ok := m.counters[op]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, op),
			metricTotalOperationsCount.WithLabelValues(m.root, op),
			nil,
		}
		// Only read, readat, write and writeat ever account bytes
		// (every other caller passes -1). Resolving the bytes child
		// here for other operations would create a zero-valued
		// series that the old code never exposed, so leave it nil
		// and let the closure below resolve it on demand instead.
		if op == metricOpRead || op == metricOpReadAt || op == metricOpWrite || op == metricOpWriteAt {
			counters[2] = metricTotalBytesCount.WithLabelValues(m.root, op)
		}
		m.counters[op] = counters
	}
	m.mu.Unlock()
	return func(bytes int) {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
		if bytes >= 0 {
			if counters[2] != nil {
				counters[2].Add(float64(bytes))
			} else {
				// Unreachable with the current callers, but keeps
				// the old behaviour (create the child on first
				// use) if a future caller accounts bytes for
				// another operation.
				metricTotalBytesCount.WithLabelValues(m.root, op).Add(float64(bytes))
			}
		}
	}
}

func (m *metricsFS) Chmod(name string, mode FileMode) error {
	defer m.account(metricOpChmod)(-1)
	return m.next.Chmod(name, mode)
}

func (m *metricsFS) Lchown(name string, uid, gid string) error {
	defer m.account(metricOpLchmod)(-1)
	return m.next.Lchown(name, uid, gid)
}

func (m *metricsFS) Chtimes(name string, atime time.Time, mtime time.Time) error {
	defer m.account(metricOpChtimes)(-1)
	return m.next.Chtimes(name, atime, mtime)
}

func (m *metricsFS) Create(name string) (File, error) {
	defer m.account(metricOpCreate)(-1)
	f, err := m.next.Create(name)
	if err != nil {
		return nil, err
	}
	return &metricsFile{next: f, fs: m}, nil
}

func (m *metricsFS) CreateSymlink(target, name string) error {
	defer m.account(metricOpCreateSymlink)(-1)
	return m.next.CreateSymlink(target, name)
}

func (m *metricsFS) DirNames(name string) ([]string, error) {
	defer m.account(metricOpDirNames)(-1)
	return m.next.DirNames(name)
}

func (m *metricsFS) Lstat(name string) (FileInfo, error) {
	defer m.account(metricOpLstat)(-1)
	return m.next.Lstat(name)
}

func (m *metricsFS) Mkdir(name string, perm FileMode) error {
	defer m.account(metricOpMkdir)(-1)
	return m.next.Mkdir(name, perm)
}

func (m *metricsFS) MkdirAll(name string, perm FileMode) error {
	defer m.account(metricOpMkdirAll)(-1)
	return m.next.MkdirAll(name, perm)
}

func (m *metricsFS) Open(name string) (File, error) {
	defer m.account(metricOpOpen)(-1)
	f, err := m.next.Open(name)
	if err != nil {
		return nil, err
	}
	return &metricsFile{next: f, fs: m}, nil
}

func (m *metricsFS) OpenFile(name string, flags int, mode FileMode) (File, error) {
	defer m.account(metricOpOpenFile)(-1)
	f, err := m.next.OpenFile(name, flags, mode)
	if err != nil {
		return nil, err
	}
	return &metricsFile{next: f, fs: m}, nil
}

func (m *metricsFS) ReadSymlink(name string) (string, error) {
	defer m.account(metricOpReadSymlink)(-1)
	return m.next.ReadSymlink(name)
}

func (m *metricsFS) Remove(name string) error {
	defer m.account(metricOpRemove)(-1)
	return m.next.Remove(name)
}

func (m *metricsFS) RemoveAll(name string) error {
	defer m.account(metricOpRemoveAll)(-1)
	return m.next.RemoveAll(name)
}

func (m *metricsFS) Rename(oldname, newname string) error {
	defer m.account(metricOpRename)(-1)
	return m.next.Rename(oldname, newname)
}

func (m *metricsFS) Stat(name string) (FileInfo, error) {
	defer m.account(metricOpStat)(-1)
	return m.next.Stat(name)
}

func (m *metricsFS) Walk(name string, walkFn WalkFunc) error {
	defer m.account(metricOpWalk)(-1)
	return m.next.Walk(name, walkFn)
}

func (m *metricsFS) Watch(path string, ignore Matcher, ctx context.Context, ignorePerms bool) (<-chan Event, <-chan error, error) {
	defer m.account(metricOpWatch)(-1)
	return m.next.Watch(path, ignore, ctx, ignorePerms)
}

func (m *metricsFS) Hide(name string) error {
	defer m.account(metricOpHide)(-1)
	return m.next.Hide(name)
}

func (m *metricsFS) Unhide(name string) error {
	defer m.account(metricOpUnhide)(-1)
	return m.next.Unhide(name)
}

func (m *metricsFS) Glob(pattern string) ([]string, error) {
	defer m.account(metricOpGlob)(-1)
	return m.next.Glob(pattern)
}

func (m *metricsFS) Roots() ([]string, error) {
	defer m.account(metricOpRoots)(-1)
	return m.next.Roots()
}

func (m *metricsFS) Usage(name string) (Usage, error) {
	defer m.account(metricOpUsage)(-1)
	return m.next.Usage(name)
}

func (m *metricsFS) Type() FilesystemType {
	defer m.account(metricOpType)(-1)
	return m.next.Type()
}

func (m *metricsFS) URI() string {
	defer m.account(metricOpURI)(-1)
	return m.next.URI()
}

func (m *metricsFS) Options() []Option {
	defer m.account(metricOpOptions)(-1)
	return m.next.Options()
}

func (m *metricsFS) SameFile(fi1, fi2 FileInfo) bool {
	defer m.account(metricOpSameFile)(-1)
	return m.next.SameFile(fi1, fi2)
}

func (m *metricsFS) PlatformData(name string, withOwnership, withXattrs bool, xattrFilter XattrFilter) (protocol.PlatformData, error) {
	defer m.account(metricOpPlatformData)(-1)
	return m.next.PlatformData(name, withOwnership, withXattrs, xattrFilter)
}

func (m *metricsFS) GetXattr(name string, xattrFilter XattrFilter) ([]protocol.Xattr, error) {
	defer m.account(metricOpGetXattr)(-1)
	return m.next.GetXattr(name, xattrFilter)
}

func (m *metricsFS) SetXattr(path string, xattrs []protocol.Xattr, xattrFilter XattrFilter) error {
	defer m.account(metricOpSetXattr)(-1)
	return m.next.SetXattr(path, xattrs, xattrFilter)
}

func (m *metricsFS) underlying() (Filesystem, bool) {
	return m.next, true
}

type metricsFile struct {
	fs   *metricsFS
	next File
}

func (m *metricsFile) Read(p []byte) (n int, err error) {
	acc := m.fs.account(metricOpRead)
	defer func() { acc(n) }()
	return m.next.Read(p)
}

func (m *metricsFile) ReadAt(p []byte, off int64) (n int, err error) {
	acc := m.fs.account(metricOpReadAt)
	defer func() { acc(n) }()
	return m.next.ReadAt(p, off)
}

func (m *metricsFile) Seek(offset int64, whence int) (int64, error) {
	defer m.fs.account(metricOpSeek)(-1)
	return m.next.Seek(offset, whence)
}

func (m *metricsFile) Stat() (FileInfo, error) {
	defer m.fs.account(metricOpStat)(-1)
	return m.next.Stat()
}

func (m *metricsFile) Sync() error {
	defer m.fs.account(metricOpSync)(-1)
	return m.next.Sync()
}

func (m *metricsFile) Truncate(size int64) error {
	defer m.fs.account(metricOpTruncate)(-1)
	return m.next.Truncate(size)
}

func (m *metricsFile) Write(p []byte) (n int, err error) {
	acc := m.fs.account(metricOpWrite)
	defer func() { acc(n) }()
	return m.next.Write(p)
}

func (m *metricsFile) WriteAt(p []byte, off int64) (n int, err error) {
	acc := m.fs.account(metricOpWriteAt)
	defer func() { acc(n) }()
	return m.next.WriteAt(p, off)
}

func (m *metricsFile) Close() error {
	defer m.fs.account(metricOpClose)(-1)
	return m.next.Close()
}

func (m *metricsFile) Name() string {
	defer m.fs.account(metricOpName)(-1)
	return m.next.Name()
}

func (m *metricsFile) unwrap() File {
	return m.next
}
