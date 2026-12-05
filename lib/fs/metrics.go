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
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpChmod]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpChmod),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpChmod),
			nil,
		}
		m.counters[metricOpChmod] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.Chmod(name, mode)
}

func (m *metricsFS) Lchown(name string, uid, gid string) error {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpLchmod]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpLchmod),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpLchmod),
			nil,
		}
		m.counters[metricOpLchmod] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.Lchown(name, uid, gid)
}

func (m *metricsFS) Chtimes(name string, atime time.Time, mtime time.Time) error {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpChtimes]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpChtimes),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpChtimes),
			nil,
		}
		m.counters[metricOpChtimes] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.Chtimes(name, atime, mtime)
}

func (m *metricsFS) Create(name string) (File, error) {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpCreate]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpCreate),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpCreate),
			nil,
		}
		m.counters[metricOpCreate] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	f, err := m.next.Create(name)
	if err != nil {
		return nil, err
	}
	return &metricsFile{next: f, fs: m}, nil
}

func (m *metricsFS) CreateSymlink(target, name string) error {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpCreateSymlink]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpCreateSymlink),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpCreateSymlink),
			nil,
		}
		m.counters[metricOpCreateSymlink] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.CreateSymlink(target, name)
}

func (m *metricsFS) DirNames(name string) ([]string, error) {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpDirNames]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpDirNames),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpDirNames),
			nil,
		}
		m.counters[metricOpDirNames] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.DirNames(name)
}

func (m *metricsFS) Lstat(name string) (FileInfo, error) {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpLstat]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpLstat),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpLstat),
			nil,
		}
		m.counters[metricOpLstat] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.Lstat(name)
}

func (m *metricsFS) Mkdir(name string, perm FileMode) error {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpMkdir]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpMkdir),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpMkdir),
			nil,
		}
		m.counters[metricOpMkdir] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.Mkdir(name, perm)
}

func (m *metricsFS) MkdirAll(name string, perm FileMode) error {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpMkdirAll]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpMkdirAll),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpMkdirAll),
			nil,
		}
		m.counters[metricOpMkdirAll] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.MkdirAll(name, perm)
}

func (m *metricsFS) Open(name string) (File, error) {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpOpen]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpOpen),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpOpen),
			nil,
		}
		m.counters[metricOpOpen] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	f, err := m.next.Open(name)
	if err != nil {
		return nil, err
	}
	return &metricsFile{next: f, fs: m}, nil
}

func (m *metricsFS) OpenFile(name string, flags int, mode FileMode) (File, error) {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpOpenFile]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpOpenFile),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpOpenFile),
			nil,
		}
		m.counters[metricOpOpenFile] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	f, err := m.next.OpenFile(name, flags, mode)
	if err != nil {
		return nil, err
	}
	return &metricsFile{next: f, fs: m}, nil
}

func (m *metricsFS) ReadSymlink(name string) (string, error) {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpReadSymlink]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpReadSymlink),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpReadSymlink),
			nil,
		}
		m.counters[metricOpReadSymlink] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.ReadSymlink(name)
}

func (m *metricsFS) Remove(name string) error {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpRemove]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpRemove),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpRemove),
			nil,
		}
		m.counters[metricOpRemove] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.Remove(name)
}

func (m *metricsFS) RemoveAll(name string) error {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpRemoveAll]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpRemoveAll),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpRemoveAll),
			nil,
		}
		m.counters[metricOpRemoveAll] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.RemoveAll(name)
}

func (m *metricsFS) Rename(oldname, newname string) error {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpRename]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpRename),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpRename),
			nil,
		}
		m.counters[metricOpRename] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.Rename(oldname, newname)
}

func (m *metricsFS) Stat(name string) (FileInfo, error) {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpStat]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpStat),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpStat),
			nil,
		}
		m.counters[metricOpStat] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.Stat(name)
}

func (m *metricsFS) Walk(name string, walkFn WalkFunc) error {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpWalk]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpWalk),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpWalk),
			nil,
		}
		m.counters[metricOpWalk] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.Walk(name, walkFn)
}

func (m *metricsFS) Watch(path string, ignore Matcher, ctx context.Context, ignorePerms bool) (<-chan Event, <-chan error, error) {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpWatch]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpWatch),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpWatch),
			nil,
		}
		m.counters[metricOpWatch] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.Watch(path, ignore, ctx, ignorePerms)
}

func (m *metricsFS) Hide(name string) error {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpHide]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpHide),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpHide),
			nil,
		}
		m.counters[metricOpHide] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.Hide(name)
}

func (m *metricsFS) Unhide(name string) error {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpUnhide]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpUnhide),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpUnhide),
			nil,
		}
		m.counters[metricOpUnhide] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.Unhide(name)
}

func (m *metricsFS) Glob(pattern string) ([]string, error) {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpGlob]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpGlob),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpGlob),
			nil,
		}
		m.counters[metricOpGlob] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.Glob(pattern)
}

func (m *metricsFS) Roots() ([]string, error) {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpRoots]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpRoots),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpRoots),
			nil,
		}
		m.counters[metricOpRoots] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.Roots()
}

func (m *metricsFS) Usage(name string) (Usage, error) {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpUsage]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpUsage),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpUsage),
			nil,
		}
		m.counters[metricOpUsage] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.Usage(name)
}

func (m *metricsFS) Type() FilesystemType {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpType]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpType),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpType),
			nil,
		}
		m.counters[metricOpType] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.Type()
}

func (m *metricsFS) URI() string {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpURI]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpURI),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpURI),
			nil,
		}
		m.counters[metricOpURI] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.URI()
}

func (m *metricsFS) Options() []Option {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpOptions]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpOptions),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpOptions),
			nil,
		}
		m.counters[metricOpOptions] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.Options()
}

func (m *metricsFS) SameFile(fi1, fi2 FileInfo) bool {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpSameFile]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpSameFile),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpSameFile),
			nil,
		}
		m.counters[metricOpSameFile] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.SameFile(fi1, fi2)
}

func (m *metricsFS) PlatformData(name string, withOwnership, withXattrs bool, xattrFilter XattrFilter) (protocol.PlatformData, error) {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpPlatformData]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpPlatformData),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpPlatformData),
			nil,
		}
		m.counters[metricOpPlatformData] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.PlatformData(name, withOwnership, withXattrs, xattrFilter)
}

func (m *metricsFS) GetXattr(name string, xattrFilter XattrFilter) ([]protocol.Xattr, error) {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpGetXattr]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpGetXattr),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpGetXattr),
			nil,
		}
		m.counters[metricOpGetXattr] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.GetXattr(name, xattrFilter)
}

func (m *metricsFS) SetXattr(path string, xattrs []protocol.Xattr, xattrFilter XattrFilter) error {
	t0 := time.Now()
	m.mu.Lock()
	if m.counters == nil {
		m.counters = make(map[string]*[3]prometheus.Counter)
		m.root = m.next.URI()
	}
	counters, ok := m.counters[metricOpSetXattr]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.root, metricOpSetXattr),
			metricTotalOperationsCount.WithLabelValues(m.root, metricOpSetXattr),
			nil,
		}
		m.counters[metricOpSetXattr] = counters
	}
	m.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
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
	t0 := time.Now()
	m.fs.mu.Lock()
	if m.fs.counters == nil {
		m.fs.counters = make(map[string]*[3]prometheus.Counter)
		m.fs.root = m.fs.next.URI()
	}
	counters, ok := m.fs.counters[metricOpRead]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.fs.root, metricOpRead),
			metricTotalOperationsCount.WithLabelValues(m.fs.root, metricOpRead),
			metricTotalBytesCount.WithLabelValues(m.fs.root, metricOpRead),
		}
		m.fs.counters[metricOpRead] = counters
	}
	m.fs.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
		counters[2].Add(float64(n))
	}()
	return m.next.Read(p)
}

func (m *metricsFile) ReadAt(p []byte, off int64) (n int, err error) {
	t0 := time.Now()
	m.fs.mu.Lock()
	if m.fs.counters == nil {
		m.fs.counters = make(map[string]*[3]prometheus.Counter)
		m.fs.root = m.fs.next.URI()
	}
	counters, ok := m.fs.counters[metricOpReadAt]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.fs.root, metricOpReadAt),
			metricTotalOperationsCount.WithLabelValues(m.fs.root, metricOpReadAt),
			metricTotalBytesCount.WithLabelValues(m.fs.root, metricOpReadAt),
		}
		m.fs.counters[metricOpReadAt] = counters
	}
	m.fs.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
		counters[2].Add(float64(n))
	}()
	return m.next.ReadAt(p, off)
}

func (m *metricsFile) Seek(offset int64, whence int) (int64, error) {
	t0 := time.Now()
	m.fs.mu.Lock()
	if m.fs.counters == nil {
		m.fs.counters = make(map[string]*[3]prometheus.Counter)
		m.fs.root = m.fs.next.URI()
	}
	counters, ok := m.fs.counters[metricOpSeek]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.fs.root, metricOpSeek),
			metricTotalOperationsCount.WithLabelValues(m.fs.root, metricOpSeek),
			nil,
		}
		m.fs.counters[metricOpSeek] = counters
	}
	m.fs.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.Seek(offset, whence)
}

func (m *metricsFile) Stat() (FileInfo, error) {
	t0 := time.Now()
	m.fs.mu.Lock()
	if m.fs.counters == nil {
		m.fs.counters = make(map[string]*[3]prometheus.Counter)
		m.fs.root = m.fs.next.URI()
	}
	counters, ok := m.fs.counters[metricOpStat]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.fs.root, metricOpStat),
			metricTotalOperationsCount.WithLabelValues(m.fs.root, metricOpStat),
			nil,
		}
		m.fs.counters[metricOpStat] = counters
	}
	m.fs.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.Stat()
}

func (m *metricsFile) Sync() error {
	t0 := time.Now()
	m.fs.mu.Lock()
	if m.fs.counters == nil {
		m.fs.counters = make(map[string]*[3]prometheus.Counter)
		m.fs.root = m.fs.next.URI()
	}
	counters, ok := m.fs.counters[metricOpSync]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.fs.root, metricOpSync),
			metricTotalOperationsCount.WithLabelValues(m.fs.root, metricOpSync),
			nil,
		}
		m.fs.counters[metricOpSync] = counters
	}
	m.fs.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.Sync()
}

func (m *metricsFile) Truncate(size int64) error {
	t0 := time.Now()
	m.fs.mu.Lock()
	if m.fs.counters == nil {
		m.fs.counters = make(map[string]*[3]prometheus.Counter)
		m.fs.root = m.fs.next.URI()
	}
	counters, ok := m.fs.counters[metricOpTruncate]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.fs.root, metricOpTruncate),
			metricTotalOperationsCount.WithLabelValues(m.fs.root, metricOpTruncate),
			nil,
		}
		m.fs.counters[metricOpTruncate] = counters
	}
	m.fs.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.Truncate(size)
}

func (m *metricsFile) Write(p []byte) (n int, err error) {
	t0 := time.Now()
	m.fs.mu.Lock()
	if m.fs.counters == nil {
		m.fs.counters = make(map[string]*[3]prometheus.Counter)
		m.fs.root = m.fs.next.URI()
	}
	counters, ok := m.fs.counters[metricOpWrite]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.fs.root, metricOpWrite),
			metricTotalOperationsCount.WithLabelValues(m.fs.root, metricOpWrite),
			metricTotalBytesCount.WithLabelValues(m.fs.root, metricOpWrite),
		}
		m.fs.counters[metricOpWrite] = counters
	}
	m.fs.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
		counters[2].Add(float64(n))
	}()
	return m.next.Write(p)
}

func (m *metricsFile) WriteAt(p []byte, off int64) (n int, err error) {
	t0 := time.Now()
	m.fs.mu.Lock()
	if m.fs.counters == nil {
		m.fs.counters = make(map[string]*[3]prometheus.Counter)
		m.fs.root = m.fs.next.URI()
	}
	counters, ok := m.fs.counters[metricOpWriteAt]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.fs.root, metricOpWriteAt),
			metricTotalOperationsCount.WithLabelValues(m.fs.root, metricOpWriteAt),
			metricTotalBytesCount.WithLabelValues(m.fs.root, metricOpWriteAt),
		}
		m.fs.counters[metricOpWriteAt] = counters
	}
	m.fs.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
		counters[2].Add(float64(n))
	}()
	return m.next.WriteAt(p, off)
}

func (m *metricsFile) Close() error {
	t0 := time.Now()
	m.fs.mu.Lock()
	if m.fs.counters == nil {
		m.fs.counters = make(map[string]*[3]prometheus.Counter)
		m.fs.root = m.fs.next.URI()
	}
	counters, ok := m.fs.counters[metricOpClose]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.fs.root, metricOpClose),
			metricTotalOperationsCount.WithLabelValues(m.fs.root, metricOpClose),
			nil,
		}
		m.fs.counters[metricOpClose] = counters
	}
	m.fs.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.Close()
}

func (m *metricsFile) Name() string {
	t0 := time.Now()
	m.fs.mu.Lock()
	if m.fs.counters == nil {
		m.fs.counters = make(map[string]*[3]prometheus.Counter)
		m.fs.root = m.fs.next.URI()
	}
	counters, ok := m.fs.counters[metricOpName]
	if !ok {
		counters = &[3]prometheus.Counter{
			metricTotalOperationSeconds.WithLabelValues(m.fs.root, metricOpName),
			metricTotalOperationsCount.WithLabelValues(m.fs.root, metricOpName),
			nil,
		}
		m.fs.counters[metricOpName] = counters
	}
	m.fs.mu.Unlock()
	defer func() {
		if dur := time.Since(t0).Seconds(); dur > 0 {
			counters[0].Add(dur)
		}
		counters[1].Inc()
	}()
	return m.next.Name()
}

func (m *metricsFile) unwrap() File {
	return m.next
}
