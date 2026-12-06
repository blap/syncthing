// Copyright (C) 2016 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package fs

import (
	"log/slog"
	"sync"
	"time"
)

// The database is where we store the virtual mtimes
type database interface {
	GetMtime(folder, name string) (ondisk, virtual time.Time)
	PutMtime(folder, name string, ondisk, virtual time.Time) error
	DeleteMtime(folder, name string) error
}

type mtimeFS struct {
	Filesystem

	chtimes         func(string, time.Time, time.Time) error
	db              database
	folderID        string
	caseInsensitive bool

	// mu guards cache and gen. cache holds the mtime mappings already
	// read from the database (including misses, stored as zero times),
	// so that load() only queries the database once per name. The
	// database is the source of truth; save() is the only writer of a
	// folder's rows in steady state (the leveldb -> sqlite migration
	// runs once at startup, before any folder is created) and updates
	// the cache together with the database. gen is bumped by save() so
	// that a load() that read the database before a save() does not
	// overwrite the fresh mapping with the stale value it read.
	mu    sync.Mutex
	cache map[string][2]time.Time
	gen   uint64
}

// maxMtimeCacheEntries bounds the memory used by the mtime cache. When the
// bound is reached, entries read from the database are no longer added to
// the cache (see load); the entries already cached are kept, and the
// database remains the source of truth, so not caching is always safe.
const maxMtimeCacheEntries = 1 << 16

type MtimeFSOption func(*mtimeFS)

func WithCaseInsensitivity(v bool) MtimeFSOption {
	return func(f *mtimeFS) {
		f.caseInsensitive = v
	}
}

type optionMtime struct {
	db       database
	folderID string
	options  []MtimeFSOption
}

// NewMtimeOption makes any filesystem provide nanosecond mtime precision,
// regardless of what shenanigans the underlying filesystem gets up to.
func NewMtimeOption(db database, folderID string, options ...MtimeFSOption) Option {
	return &optionMtime{
		db:       db,
		folderID: folderID,
		options:  options,
	}
}

func (o *optionMtime) apply(fs Filesystem) Filesystem {
	f := &mtimeFS{
		Filesystem: fs,
		chtimes:    fs.Chtimes, // for mocking it out in the tests
		db:         o.db,
		folderID:   o.folderID,
	}
	for _, opt := range o.options {
		opt(f)
	}
	return f
}

func (*optionMtime) String() string {
	return "mtime"
}

func (f *mtimeFS) Chtimes(name string, atime, mtime time.Time) error {
	// Do a normal Chtimes call, don't care if it succeeds or not.
	_ = f.chtimes(name, atime, mtime)

	// Stat the file to see what happened. Here we *do* return an error,
	// because it might be "does not exist" or similar.
	info, err := f.Filesystem.Lstat(name)
	if err != nil {
		return err
	}

	f.save(name, info.ModTime(), mtime)
	return nil
}

func (f *mtimeFS) Stat(name string) (FileInfo, error) {
	info, err := f.Filesystem.Stat(name)
	if err != nil {
		return nil, err
	}

	ondisk, virtual := f.load(name)
	if ondisk.Equal(info.ModTime()) {
		info = mtimeFileInfo{
			FileInfo: info,
			mtime:    virtual,
		}
	}

	return info, nil
}

func (f *mtimeFS) Lstat(name string) (FileInfo, error) {
	info, err := f.Filesystem.Lstat(name)
	if err != nil {
		return nil, err
	}

	ondisk, virtual := f.load(name)
	if ondisk.Equal(info.ModTime()) {
		info = mtimeFileInfo{
			FileInfo: info,
			mtime:    virtual,
		}
	}

	return info, nil
}

func (f *mtimeFS) Create(name string) (File, error) {
	fd, err := f.Filesystem.Create(name)
	if err != nil {
		return nil, err
	}
	return mtimeFile{fd, f}, nil
}

func (f *mtimeFS) Open(name string) (File, error) {
	fd, err := f.Filesystem.Open(name)
	if err != nil {
		return nil, err
	}
	return mtimeFile{fd, f}, nil
}

func (f *mtimeFS) OpenFile(name string, flags int, mode FileMode) (File, error) {
	fd, err := f.Filesystem.OpenFile(name, flags, mode)
	if err != nil {
		return nil, err
	}
	return mtimeFile{fd, f}, nil
}

func (f *mtimeFS) underlying() (Filesystem, bool) {
	return f.Filesystem, true
}

func (f *mtimeFS) save(name string, ondisk, virtual time.Time) {
	if f.caseInsensitive {
		name = UnicodeLowercaseNormalized(name)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.gen++

	if ondisk.Equal(virtual) {
		// If the virtual time and the real on disk time are equal we don't
		// need to store anything.
		if err := f.db.DeleteMtime(f.folderID, name); err != nil {
			slog.Warn("Failed to delete virtual mtime", slog.String("folder", f.folderID), slog.String("file", name), slog.Any("error", err))
		}
		delete(f.cache, name)
		return
	}

	if err := f.db.PutMtime(f.folderID, name, ondisk, virtual); err != nil {
		// Log the error instead of silently losing the virtual mtime:
		// without the mapping the file is re-hashed on every scan.
		// Drop the cached entry so the next load() re-reads the
		// database instead of trusting a mapping that was not stored.
		slog.Warn("Failed to store virtual mtime", slog.String("folder", f.folderID), slog.String("file", name), slog.Any("error", err))
		delete(f.cache, name)
		return
	}
	if f.cache == nil {
		f.cache = make(map[string][2]time.Time)
	}
	// Same bound as load(): do not grow the cache past
	// maxMtimeCacheEntries. An already-cached name is still updated
	// (no growth), so a full cache never leaves a stale mapping
	// behind; a new name is dropped and the next load() re-reads the
	// database, which remains the source of truth.
	if _, ok := f.cache[name]; ok || len(f.cache) < maxMtimeCacheEntries {
		f.cache[name] = [2]time.Time{ondisk, virtual}
	}
}

func (f *mtimeFS) load(name string) (ondisk, virtual time.Time) {
	if f.caseInsensitive {
		name = UnicodeLowercaseNormalized(name)
	}

	f.mu.Lock()
	if v, ok := f.cache[name]; ok {
		f.mu.Unlock()
		return v[0], v[1]
	}
	gen := f.gen
	f.mu.Unlock()

	ondisk, virtual = f.db.GetMtime(f.folderID, name)

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.gen != gen {
		// The mapping was updated while we were reading the database;
		// don't overwrite the fresh value with the stale one we read.
		// If the fresh mapping is already cached, return it instead
		// of the stale value we read.
		if v, ok := f.cache[name]; ok {
			return v[0], v[1]
		}
		return ondisk, virtual
	}
	if f.cache == nil {
		f.cache = make(map[string][2]time.Time)
	}
	if len(f.cache) < maxMtimeCacheEntries {
		// Bound memory usage without dropping the entries already
		// cached: when the cache is full the value just read is
		// returned without being stored, and the next load() for
		// this name re-queries the database. The database remains
		// the source of truth, so not caching is always safe.
		f.cache[name] = [2]time.Time{ondisk, virtual}
	}
	return ondisk, virtual
}

// The mtimeFileInfo is an os.FileInfo that lies about the ModTime().

type mtimeFileInfo struct {
	FileInfo

	mtime time.Time
}

func (m mtimeFileInfo) ModTime() time.Time {
	return m.mtime
}

type mtimeFile struct {
	File

	fs *mtimeFS
}

func (f mtimeFile) Stat() (FileInfo, error) {
	info, err := f.File.Stat()
	if err != nil {
		return nil, err
	}

	ondisk, virtual := f.fs.load(f.Name())
	if ondisk.Equal(info.ModTime()) {
		info = mtimeFileInfo{
			FileInfo: info,
			mtime:    virtual,
		}
	}

	return info, nil
}

// Used by copyRange to unwrap to the real file and access SyscallConn
func (f mtimeFile) unwrap() File {
	return f.File
}

func GetMtimeMapping(fs Filesystem, file string) (ondisk, virtual time.Time) {
	fs, ok := unwrapFilesystem[*mtimeFS](fs)
	if !ok {
		return time.Time{}, time.Time{}
	}
	mtimeFs, ok := fs.(*mtimeFS)
	if !ok {
		return time.Time{}, time.Time{}
	}
	return mtimeFs.load(file)
}
