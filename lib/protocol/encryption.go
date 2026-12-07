// Copyright (C) 2019 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package protocol

import (
	"context"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/miscreant/miscreant.go"
	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/hkdf"
	"golang.org/x/crypto/scrypt"
	"google.golang.org/protobuf/proto"

	"github.com/syncthing/syncthing/internal/gen/bep"
	"github.com/syncthing/syncthing/internal/protoutil"
	"github.com/syncthing/syncthing/lib/rand"
)

const (
	nonceSize             = 24   // chacha20poly1305.NonceSizeX
	tagSize               = 16   // chacha20poly1305.Overhead()
	keySize               = 32   // fits both chacha20poly1305 and AES-SIV
	minPaddedSize         = 1024 // smallest block we'll allow
	blockOverhead         = tagSize + nonceSize
	maxPathComponent      = 200              // characters
	encryptedDirExtension = ".syncthing-enc" // for top level dirs
	miscreantAlgo         = "AES-SIV"
	folderKeyCacheEntries = 1000
	fileKeyCacheEntries   = 5000
)

// The encryptedModel sits between the encrypted device and the model. It
// receives encrypted metadata and requests from the untrusted device, so it
// must decrypt those and answer requests by encrypting the data.
type encryptedModel struct {
	model      rawModel
	folderKeys *folderKeyRegistry
	keyGen     *KeyGenerator
	// Pools of AES-SIV AEADs, one pool per fileKey, so Request does not
	// pay a NewAEAD per block. Pointers, not values: the methods have
	// value receivers, and copying a sync.Map or atomic.Int64 would
	// copy a lock (vet copylocks). The map is capped at
	// fileKeyCacheEntries pools; above the cap a fresh AEAD is used.
	sivPools     *sync.Map // [32]byte -> *sync.Pool of cipher.AEAD
	sivPoolCount *atomic.Int64
}

func newEncryptedModel(model rawModel, keyGen *KeyGenerator) encryptedModel {
	return encryptedModel{
		model:        model,
		folderKeys:   newFolderKeyRegistry(),
		keyGen:       keyGen,
		sivPools:     &sync.Map{},
		sivPoolCount: new(atomic.Int64),
	}
}

func (e encryptedModel) Index(idx *Index) error {
	if folderKey, ok := e.folderKeys.get(idx.Folder); ok {
		// incoming index data to be decrypted
		if err := decryptFileInfos(e.keyGen, idx.Files, folderKey); err != nil {
			return err
		}
	}
	return e.model.Index(idx)
}

func (e encryptedModel) IndexUpdate(idxUp *IndexUpdate) error {
	if folderKey, ok := e.folderKeys.get(idxUp.Folder); ok {
		// incoming index data to be decrypted
		if err := decryptFileInfos(e.keyGen, idxUp.Files, folderKey); err != nil {
			return err
		}
	}
	return e.model.IndexUpdate(idxUp)
}

func (e encryptedModel) Request(req *Request) (RequestResponse, error) {
	folderKey, ok := e.folderKeys.get(req.Folder)
	if !ok {
		return e.model.Request(req)
	}

	// Figure out the real file name, offset and size from the encrypted /
	// tweaked values.

	// Decrypt the file name with a pooled AES-SIV AEAD for this
	// folderKey: NewAEAD costs ~1,200 B/5 allocs per Request, and the
	// name is decrypted once per Request just like the block hash
	// below. Same pool map and cap as the block-hash pool; the key of
	// the map is the key material itself, so the folderKey pool and
	// the fileKey pools share the map without collision. Sequential
	// reuse is safe (s2v resets its internal state on every call);
	// the AEAD is checked out, used once, and returned.
	deslashedName, err := deslashify(req.Name)
	if err != nil {
		return nil, fmt.Errorf("decrypting name: %w", err)
	}
	encNameBytes, err := base32Hex.DecodeString(deslashedName)
	if err != nil {
		return nil, fmt.Errorf("decrypting name: %w", err)
	}
	var nameSIVPool *sync.Pool
	if v, ok := e.sivPools.Load(*folderKey); ok {
		nameSIVPool = v.(*sync.Pool)
	} else if e.sivPoolCount.Add(1) <= fileKeyCacheEntries {
		nameSIVPool = &sync.Pool{New: func() any {
			aead, err := miscreant.NewAEAD(miscreantAlgo, folderKey[:], 0)
			if err != nil {
				panic("cipher failure: " + err.Error())
			}
			return aead
		}}
		if actual, loaded := e.sivPools.LoadOrStore(*folderKey, nameSIVPool); loaded {
			nameSIVPool = actual.(*sync.Pool)
			e.sivPoolCount.Add(-1)
		}
	} else {
		e.sivPoolCount.Add(-1)
	}
	var decName []byte
	if nameSIVPool != nil {
		aead := nameSIVPool.Get().(cipher.AEAD)
		decName, err = aead.Open(nil, nil, encNameBytes, nil)
		nameSIVPool.Put(aead)
	} else {
		decName, err = decryptDeterministic(encNameBytes, folderKey, nil)
	}
	if err != nil {
		return nil, fmt.Errorf("decrypting name: %w", err)
	}
	realName := string(decName)
	realSize := req.Size - blockOverhead
	if req.Offset < 0 || req.BlockNo < 0 || int64(req.BlockNo) > req.Offset/blockOverhead {
		return nil, newProtocolError(errors.New("invalid encrypted request offset or block number"), "request")
	}
	realOffset := req.Offset - int64(req.BlockNo)*blockOverhead

	if req.Size < minPaddedSize {
		return nil, errors.New("short request")
	}

	// Decrypt the block hash with a pooled AES-SIV AEAD for this
	// fileKey: NewAEAD costs ~1,200 B/5 allocs per block. Sequential
	// reuse of the AEAD is safe (s2v resets its internal state on
	// every call), while concurrent use of one AEAD is not — the AEAD
	// is checked out of the pool, used for both Open attempts, and
	// returned before any other use. The pool map is capped at
	// fileKeyCacheEntries entries; above the cap a fresh AEAD is used
	// (no regression, just no saving).
	fileKey := e.keyGen.FileKey(realName, folderKey)
	var additional [8]byte
	binary.BigEndian.PutUint64(additional[:], uint64(realOffset))
	var realHash []byte
	var sivPool *sync.Pool
	if v, ok := e.sivPools.Load(*fileKey); ok {
		sivPool = v.(*sync.Pool)
	} else if e.sivPoolCount.Add(1) <= fileKeyCacheEntries {
		sivPool = &sync.Pool{New: func() any {
			aead, err := miscreant.NewAEAD(miscreantAlgo, fileKey[:], 0)
			if err != nil {
				panic("cipher failure: " + err.Error())
			}
			return aead
		}}
		if actual, loaded := e.sivPools.LoadOrStore(*fileKey, sivPool); loaded {
			sivPool = actual.(*sync.Pool)
			e.sivPoolCount.Add(-1)
		}
	} else {
		e.sivPoolCount.Add(-1)
	}
	if sivPool != nil {
		aead := sivPool.Get().(cipher.AEAD)
		realHash, err = aead.Open(nil, nil, req.Hash, additional[:])
		if err != nil {
			// "Legacy", no offset additional data?
			realHash, err = aead.Open(nil, nil, req.Hash, nil)
		}
		sivPool.Put(aead)
	} else {
		realHash, err = decryptDeterministic(req.Hash, fileKey, additional[:])
		if err != nil {
			// "Legacy", no offset additional data?
			realHash, err = decryptDeterministic(req.Hash, fileKey, nil)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("decrypting block hash: %w", err)
	}

	// Perform that request and grab the data.

	req.Name = realName
	req.Size = realSize
	req.Offset = realOffset
	req.Hash = realHash
	resp, err := e.model.Request(req)
	if err != nil {
		return nil, err
	}

	// Encrypt the response. Blocks smaller than minPaddedSize are padded
	// with random data.

	data := resp.Data()
	var padded []byte
	if len(data) < minPaddedSize {
		// The padded buffer comes from the small pool (cap 2048)
		// instead of a fresh 1 KiB allocation per small block. No
		// zeroing is needed beyond the pool's [:len] contract: the
		// copied prefix overwrites [:len(data)] and rand.Read fills
		// the whole remainder with fresh random bytes, so no stale
		// pool bytes can reach the ciphertext. encryptBytes Seals
		// into fresh output and does not retain data, so the buffer
		// can go back to the pool right after the Seal.
		padded = BufferPool.Get(minPaddedSize)
		copy(padded, data)
		if _, err := rand.Read(padded[len(data):]); err != nil {
			panic("catastrophic randomness failure")
		}
		data = padded
	}
	enc := encryptBytes(data, fileKey)
	if padded != nil {
		BufferPool.Put(padded)
	}
	resp.Close()
	return rawResponse{enc}, nil
}

func (e encryptedModel) DownloadProgress(p *DownloadProgress) error {
	if _, ok := e.folderKeys.get(p.Folder); !ok {
		return e.model.DownloadProgress(p)
	}

	// We currently ignore these, though we could in principle translate
	// them and use partially downloaded encrypted files like we do normal
	// files.
	return nil
}

func (e encryptedModel) ClusterConfig(config *ClusterConfig) error {
	return e.model.ClusterConfig(config)
}

func (e encryptedModel) Closed(err error) {
	e.model.Closed(err)
}

// The encryptedConnection sits between the model and the encrypted device. It
// encrypts outgoing metadata and decrypts incoming responses.
type encryptedConnection struct {
	ConnectionInfo

	conn       *rawConnection
	folderKeys *folderKeyRegistry
	keyGen     *KeyGenerator
	// Pools of AES-SIV AEADs, one pool per fileKey, so Request does not
	// pay a NewAEAD per block. Pointers, not values: the methods have
	// value receivers, and copying a sync.Map or atomic.Int64 would
	// copy a lock (vet copylocks). The map is capped at
	// fileKeyCacheEntries pools; above the cap a fresh AEAD is used.
	sivPools     *sync.Map // [32]byte -> *sync.Pool of cipher.AEAD
	sivPoolCount *atomic.Int64
}

func newEncryptedConnection(ci ConnectionInfo, conn *rawConnection, folderKeys *folderKeyRegistry, keyGen *KeyGenerator) encryptedConnection {
	return encryptedConnection{
		ConnectionInfo: ci,
		conn:           conn,
		folderKeys:     folderKeys,
		keyGen:         keyGen,
		sivPools:       &sync.Map{},
		sivPoolCount:   new(atomic.Int64),
	}
}

func (e encryptedConnection) Start() {
	e.conn.Start()
}

func (e encryptedConnection) DeviceID() DeviceID {
	return e.conn.DeviceID()
}

func (e encryptedConnection) Index(ctx context.Context, idx *Index) error {
	if folderKey, ok := e.folderKeys.get(idx.Folder); ok {
		encryptFileInfos(e.keyGen, idx.Files, folderKey)
	}
	return e.conn.Index(ctx, idx)
}

func (e encryptedConnection) IndexUpdate(ctx context.Context, idxUp *IndexUpdate) error {
	if folderKey, ok := e.folderKeys.get(idxUp.Folder); ok {
		encryptFileInfos(e.keyGen, idxUp.Files, folderKey)
	}
	return e.conn.IndexUpdate(ctx, idxUp)
}

func (e encryptedConnection) Request(ctx context.Context, req *Request) ([]byte, error) {
	folderKey, ok := e.folderKeys.get(req.Folder)
	if !ok {
		return e.conn.Request(ctx, req)
	}
	fileKey := e.keyGen.FileKey(req.Name, folderKey)

	// Encrypt / adjust the request parameters.

	encSize := max(req.Size,
		// Make a request for minPaddedSize data instead of the smaller
		// block. We'll chop of the extra data later.
		minPaddedSize)
	encSize += blockOverhead
	// Encrypt the file name with a pooled AES-SIV AEAD for this
	// folderKey: NewAEAD costs ~1,200 B/5 allocs per Request. Same
	// pool map and cap as the block-hash pool below; the key of the
	// map is the key material itself, so the folderKey pool and the
	// fileKey pools share the map without collision. Sequential reuse
	// is safe (s2v resets its internal state on every call); the AEAD
	// is checked out, used once, and returned.
	var nameSIVPool *sync.Pool
	if v, ok := e.sivPools.Load(*folderKey); ok {
		nameSIVPool = v.(*sync.Pool)
	} else if e.sivPoolCount.Add(1) <= fileKeyCacheEntries {
		nameSIVPool = &sync.Pool{New: func() any {
			aead, err := miscreant.NewAEAD(miscreantAlgo, folderKey[:], 0)
			if err != nil {
				panic("cipher failure: " + err.Error())
			}
			return aead
		}}
		if actual, loaded := e.sivPools.LoadOrStore(*folderKey, nameSIVPool); loaded {
			nameSIVPool = actual.(*sync.Pool)
			e.sivPoolCount.Add(-1)
		}
	} else {
		e.sivPoolCount.Add(-1)
	}
	var encName string
	if nameSIVPool != nil {
		aead := nameSIVPool.Get().(cipher.AEAD)
		encName = slashify(base32Hex.EncodeToString(aead.Seal(nil, nil, []byte(req.Name), nil)))
		nameSIVPool.Put(aead)
	} else {
		encName = encryptName(req.Name, folderKey)
	}
	encOffset := req.Offset + int64(req.BlockNo*blockOverhead)
	// Encrypt the block hash with a pooled AES-SIV AEAD for this
	// fileKey: NewAEAD costs ~1,200 B/5 allocs per block. Sequential
	// reuse of the AEAD is safe (s2v resets its internal state on
	// every call), while concurrent use of one AEAD is not — the AEAD
	// is checked out of the pool, used once, and returned before any
	// other use. The pool map is capped at fileKeyCacheEntries
	// entries; above the cap a fresh AEAD is used (no regression,
	// just no saving). The offset goes into the encrypted block hash
	// as additional data, essentially mixing in with the nonce.
	var additional [8]byte
	binary.BigEndian.PutUint64(additional[:], uint64(req.Offset))
	var encHash []byte
	var sivPool *sync.Pool
	if v, ok := e.sivPools.Load(*fileKey); ok {
		sivPool = v.(*sync.Pool)
	} else if e.sivPoolCount.Add(1) <= fileKeyCacheEntries {
		sivPool = &sync.Pool{New: func() any {
			aead, err := miscreant.NewAEAD(miscreantAlgo, fileKey[:], 0)
			if err != nil {
				panic("cipher failure: " + err.Error())
			}
			return aead
		}}
		if actual, loaded := e.sivPools.LoadOrStore(*fileKey, sivPool); loaded {
			sivPool = actual.(*sync.Pool)
			e.sivPoolCount.Add(-1)
		}
	} else {
		e.sivPoolCount.Add(-1)
	}
	if sivPool != nil {
		aead := sivPool.Get().(cipher.AEAD)
		encHash = aead.Seal(nil, nil, req.Hash, additional[:])
		sivPool.Put(aead)
	} else {
		encHash = encryptBlockHash(req.Hash, req.Offset, fileKey)
	}

	// Perform that request, getting back an encrypted block.

	encReq := &Request{
		ID:      req.ID,
		Folder:  req.Folder,
		Name:    encName,
		Offset:  encOffset,
		Size:    encSize,
		Hash:    encHash,
		BlockNo: req.BlockNo,
	}
	bs, err := e.conn.Request(ctx, encReq)
	if err != nil {
		return nil, err
	}

	// Return the decrypted block (or an error if it fails decryption)

	bs, err = DecryptBytes(bs, fileKey)
	if err != nil {
		return nil, err
	}
	if len(bs) < req.Size {
		err := newProtocolError(fmt.Errorf("decrypted response size %d smaller than requested %d", len(bs), req.Size), "response")
		e.conn.internalClose(err)
		return nil, err
	}
	return bs[:req.Size], nil
}

func (e encryptedConnection) DownloadProgress(ctx context.Context, dp *DownloadProgress) {
	if _, ok := e.folderKeys.get(dp.Folder); !ok {
		e.conn.DownloadProgress(ctx, dp)
	}

	// No need to send these
}

func (e encryptedConnection) ClusterConfig(config *ClusterConfig, passwords map[string]string) {
	e.folderKeys.setPasswords(e.keyGen, passwords)
	e.conn.ClusterConfig(config, passwords)
}

func (e encryptedConnection) Close(err error) {
	e.conn.Close(err)
}

func (e encryptedConnection) Closed() <-chan struct{} {
	return e.conn.Closed()
}

func (e encryptedConnection) Statistics() Statistics {
	return e.conn.Statistics()
}

func encryptFileInfos(keyGen *KeyGenerator, files []FileInfo, folderKey *[keySize]byte) {
	for i, fi := range files {
		files[i] = encryptFileInfo(keyGen, fi, folderKey)
	}
}

// encryptFileInfo encrypts a FileInfo and wraps it into a new fake FileInfo
// with an encrypted name.
func encryptFileInfo(keyGen *KeyGenerator, fi FileInfo, folderKey *[keySize]byte) FileInfo {
	fileKey := keyGen.FileKey(fi.Name, folderKey)

	// The entire FileInfo is encrypted with a random nonce, and concatenated
	// with that nonce. Size the buffer with WireSize and marshal directly
	// into a pooled buffer instead of letting proto.Marshal allocate the
	// output, which saves one allocation of the whole serialized size per
	// file. MarshalTo panics if the buffer is too small, so the size must
	// come from WireSize, which is verified against proto.Size.
	wire := fi.ToWire(false)
	buf := BufferPool.Get(fi.WireSize())
	if _, err := protoutil.MarshalTo(buf, wire); err != nil {
		BufferPool.Put(buf)
		panic("impossible serialization mishap: " + err.Error())
	}
	encryptedFI := encryptBytes(buf, fileKey)
	BufferPool.Put(buf)

	// The vector is set to something that is higher than any other version sent
	// previously. We do this because
	// there is no way for the insecure device on the other end to do proper
	// conflict resolution, so they will simply accept and keep whatever is the
	// latest version they see. The secure devices will decrypt the real
	// FileInfo, see the real Version, and act appropriately regardless of what
	// this fake version happens to be.
	// The vector also needs to be deterministic/the same among all trusted
	// devices with the same vector, such that the pulling/remote completion
	// works correctly on the untrusted device(s).

	version := Vector{
		Counters: []Counter{
			{
				ID: 1,
			},
		},
	}
	for _, counter := range fi.Version.Counters {
		version.Counters[0].Value += counter.Value
	}

	// Construct the fake block list. Each block will be blockOverhead bytes
	// larger than the corresponding real one and have an encrypted hash.
	// Very small blocks will be padded upwards to minPaddedSize.
	//
	// The encrypted hash becomes just a "token" for the data -- it doesn't
	// help verifying it, but it lets the encrypted device do block level
	// diffs and data reuse properly when it gets a new version of a file.
	//
	// A single AES-SIV AEAD is created for all blocks of the file instead
	// of one per block (as encryptBlockHash does). The cipher keeps mutable
	// internal state, so the AEAD must not escape this call or be shared
	// between goroutines; sequential use within this call is safe. The
	// AEAD comes from a pool on the KeyGenerator keyed by this fileKey
	// (NewAEAD costs ~1,200 B/5 allocs per file); it is checked out here
	// and returned after the loop below. Above the pool-map cap, or when
	// the KeyGenerator has no pools, a fresh AEAD is used instead.
	var aead cipher.AEAD
	var blockSIVPool *sync.Pool
	if len(fi.Blocks) > 0 {
		if keyGen.sivPools != nil {
			if v, ok := keyGen.sivPools.Load(*fileKey); ok {
				blockSIVPool = v.(*sync.Pool)
			} else if keyGen.sivPoolCount.Add(1) <= fileKeyCacheEntries {
				blockSIVPool = &sync.Pool{New: func() any {
					a, err := miscreant.NewAEAD(miscreantAlgo, fileKey[:], 0)
					if err != nil {
						panic("cipher failure: " + err.Error())
					}
					return a
				}}
				if actual, loaded := keyGen.sivPools.LoadOrStore(*fileKey, blockSIVPool); loaded {
					blockSIVPool = actual.(*sync.Pool)
					keyGen.sivPoolCount.Add(-1)
				}
			} else {
				keyGen.sivPoolCount.Add(-1)
			}
		}
		if blockSIVPool != nil {
			aead = blockSIVPool.Get().(cipher.AEAD)
		} else {
			var err error
			aead, err = miscreant.NewAEAD(miscreantAlgo, fileKey[:], 0)
			if err != nil {
				panic("cipher failure: " + err.Error())
			}
		}
	}

	var offset int64
	var additional [8]byte
	blocks := make([]BlockInfo, len(fi.Blocks))
	for i, b := range fi.Blocks {
		if b.Size < minPaddedSize {
			b.Size = minPaddedSize
		}
		size := b.Size + blockOverhead
		// Same as encryptBlockHash: the offset goes into the encrypted
		// block hash as additional data.
		binary.BigEndian.PutUint64(additional[:], uint64(b.Offset))
		hash := aead.Seal(nil, nil, b.Hash, additional[:])
		blocks[i] = BlockInfo{
			Hash:   hash,
			Offset: offset,
			Size:   size,
		}
		offset += int64(size)
	}
	if blockSIVPool != nil {
		blockSIVPool.Put(aead)
	}

	// Encrypt the file name with a pooled AES-SIV AEAD for this
	// folderKey, from the same pool map on the KeyGenerator as the
	// block AEAD above (~1,200 B/5 allocs saved per file). Above the
	// pool-map cap, or when the KeyGenerator has no pools, the
	// unpooled encryptName is used instead.
	var nameSIVPool *sync.Pool
	if keyGen.sivPools != nil {
		if v, ok := keyGen.sivPools.Load(*folderKey); ok {
			nameSIVPool = v.(*sync.Pool)
		} else if keyGen.sivPoolCount.Add(1) <= fileKeyCacheEntries {
			nameSIVPool = &sync.Pool{New: func() any {
				a, err := miscreant.NewAEAD(miscreantAlgo, folderKey[:], 0)
				if err != nil {
					panic("cipher failure: " + err.Error())
				}
				return a
			}}
			if actual, loaded := keyGen.sivPools.LoadOrStore(*folderKey, nameSIVPool); loaded {
				nameSIVPool = actual.(*sync.Pool)
				keyGen.sivPoolCount.Add(-1)
			}
		} else {
			keyGen.sivPoolCount.Add(-1)
		}
	}
	var encName string
	if nameSIVPool != nil {
		nameAEAD := nameSIVPool.Get().(cipher.AEAD)
		encName = slashify(base32Hex.EncodeToString(nameAEAD.Seal(nil, nil, []byte(fi.Name), nil)))
		nameSIVPool.Put(nameAEAD)
	} else {
		encName = encryptName(fi.Name, folderKey)
	}

	// Construct the fake FileInfo. This is mostly just a wrapper around the
	// encrypted FileInfo and fake block list. We'll represent symlinks as
	// directories, because they need some sort of on disk representation
	// but have no data outside of the metadata. Deletion and sequence
	// numbering are handled as usual.

	typ := FileInfoTypeFile
	if fi.Type != FileInfoTypeFile {
		typ = FileInfoTypeDirectory
	}
	enc := FileInfo{
		Name:        encName,
		Type:        typ,
		Permissions: 0o644,
		ModifiedS:   1234567890, // Sat Feb 14 00:31:30 CET 2009
		Deleted:     fi.Deleted,
		Version:     version,
		Sequence:    fi.Sequence,
		Encrypted:   encryptedFI,
	}
	if fi.IsInvalid() {
		enc.LocalFlags = FlagLocalRemoteInvalid
	}
	if typ == FileInfoTypeFile {
		enc.Size = offset // new total file size
		enc.Blocks = blocks
		enc.RawBlockSize = int32(fi.BlockSize() + blockOverhead)
	}

	return enc
}

func encryptBlockHash(hash []byte, offset int64, fileKey *[keySize]byte) []byte {
	// The offset goes into the encrypted block hash as additional data,
	// essentially mixing in with the nonce. This means a block hash
	// remains stable for the same data at the same offset, but doesn't
	// reveal the existence of identical data blocks at other offsets.
	var additional [8]byte
	binary.BigEndian.PutUint64(additional[:], uint64(offset))
	return encryptDeterministic(hash, fileKey, additional[:])
}

func decryptFileInfos(keyGen *KeyGenerator, files []FileInfo, folderKey *[keySize]byte) error {
	for i, fi := range files {
		decFI, err := DecryptFileInfo(keyGen, fi, folderKey)
		if err != nil {
			return err
		}
		files[i] = decFI
	}
	return nil
}

// DecryptFileInfo extracts the encrypted portion of a FileInfo, decrypts it
// and returns that.
func DecryptFileInfo(keyGen *KeyGenerator, fi FileInfo, folderKey *[keySize]byte) (FileInfo, error) {
	// Decrypt the file name with a pooled AES-SIV AEAD for this
	// folderKey, from the pool map on the KeyGenerator (same map as
	// encryptFileInfo above; ~1,200 B/5 allocs saved per file). Above
	// the pool-map cap, or when the KeyGenerator has no pools, the
	// unpooled decryptName is used instead.
	deslashedName, err := deslashify(fi.Name)
	if err != nil {
		return FileInfo{}, err
	}
	encNameBytes, err := base32Hex.DecodeString(deslashedName)
	if err != nil {
		return FileInfo{}, err
	}
	var nameSIVPool *sync.Pool
	if keyGen.sivPools != nil {
		if v, ok := keyGen.sivPools.Load(*folderKey); ok {
			nameSIVPool = v.(*sync.Pool)
		} else if keyGen.sivPoolCount.Add(1) <= fileKeyCacheEntries {
			nameSIVPool = &sync.Pool{New: func() any {
				a, err := miscreant.NewAEAD(miscreantAlgo, folderKey[:], 0)
				if err != nil {
					panic("cipher failure: " + err.Error())
				}
				return a
			}}
			if actual, loaded := keyGen.sivPools.LoadOrStore(*folderKey, nameSIVPool); loaded {
				nameSIVPool = actual.(*sync.Pool)
				keyGen.sivPoolCount.Add(-1)
			}
		} else {
			keyGen.sivPoolCount.Add(-1)
		}
	}
	var decName []byte
	if nameSIVPool != nil {
		aead := nameSIVPool.Get().(cipher.AEAD)
		decName, err = aead.Open(nil, nil, encNameBytes, nil)
		nameSIVPool.Put(aead)
	} else {
		decName, err = decryptDeterministic(encNameBytes, folderKey, nil)
	}
	if err != nil {
		return FileInfo{}, err
	}
	realName := string(decName)

	fileKey := keyGen.FileKey(realName, folderKey)
	dec, err := DecryptBytes(fi.Encrypted, fileKey)
	if err != nil {
		return FileInfo{}, err
	}

	var decFI bep.FileInfo
	if err := proto.Unmarshal(dec, &decFI); err != nil {
		return FileInfo{}, err
	}

	// Preserve sequence, which is legitimately controlled by the untrusted device
	decFI.Sequence = fi.Sequence

	res := FileInfoFromWire(&decFI)
	if err := checkFileInfoConsistency(res); err != nil {
		return FileInfo{}, newProtocolError(err, "decrypted file info")
	}
	return res, nil
}

var base32Hex = base32.HexEncoding.WithPadding(base32.NoPadding)

// encryptName encrypts the given string in a deterministic manner (the
// result is always the same for any given string) and encodes it in a
// filesystem-friendly manner.
func encryptName(name string, key *[keySize]byte) string {
	enc := encryptDeterministic([]byte(name), key, nil)
	return slashify(base32Hex.EncodeToString(enc))
}

// decryptName decrypts a string from encryptName
func decryptName(name string, key *[keySize]byte) (string, error) {
	name, err := deslashify(name)
	if err != nil {
		return "", err
	}
	bs, err := base32Hex.DecodeString(name)
	if err != nil {
		return "", err
	}
	dec, err := decryptDeterministic(bs, key, nil)
	if err != nil {
		return "", err
	}

	return string(dec), nil
}

// encryptBytes encrypts bytes with a random nonce
func encryptBytes(data []byte, key *[keySize]byte) []byte {
	nonce := randomNonce()
	return encrypt(data, nonce, key)
}

// encryptDeterministic encrypts bytes using AES-SIV
func encryptDeterministic(data []byte, key *[keySize]byte, additionalData []byte) []byte {
	aead, err := miscreant.NewAEAD(miscreantAlgo, key[:], 0)
	if err != nil {
		panic("cipher failure: " + err.Error())
	}
	return aead.Seal(nil, nil, data, additionalData)
}

// decryptDeterministic decrypts bytes using AES-SIV
func decryptDeterministic(data []byte, key *[keySize]byte, additionalData []byte) ([]byte, error) {
	aead, err := miscreant.NewAEAD(miscreantAlgo, key[:], 0)
	if err != nil {
		panic("cipher failure: " + err.Error())
	}
	return aead.Open(nil, nil, data, additionalData)
}

func encrypt(data []byte, nonce *[nonceSize]byte, key *[keySize]byte) []byte {
	aead, err := chacha20poly1305.NewX(key[:])
	if err != nil {
		// Can only fail if the key is the wrong length
		panic("cipher failure: " + err.Error())
	}

	if aead.NonceSize() != nonceSize || aead.Overhead() != tagSize {
		// We want these values to be constant for our type declarations so
		// we don't use the values returned by the GCM, but we verify them
		// here.
		panic("crypto parameter mismatch")
	}

	// Data is appended to the nonce
	return aead.Seal(nonce[:], nonce[:], data, nil)
}

// DecryptBytes returns the decrypted bytes, or an error if decryption
// failed.
func DecryptBytes(data []byte, key *[keySize]byte) ([]byte, error) {
	if len(data) < blockOverhead {
		return nil, errors.New("data too short")
	}

	aead, err := chacha20poly1305.NewX(key[:])
	if err != nil {
		// Can only fail if the key is the wrong length
		panic("cipher failure: " + err.Error())
	}

	if aead.NonceSize() != nonceSize || aead.Overhead() != tagSize {
		// We want these values to be constant for our type declarations so
		// we don't use the values returned by the GCM, but we verify them
		// here.
		panic("crypto parameter mismatch")
	}

	return aead.Open(nil, data[:nonceSize], data[nonceSize:], nil)
}

// randomNonce is a normal, cryptographically random nonce
func randomNonce() *[nonceSize]byte {
	var nonce [nonceSize]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		panic("catastrophic randomness failure: " + err.Error())
	}
	return &nonce
}

// keysFromPasswords converts a set of folder ID to password into a set of
// folder ID to encryption key, using our key derivation function.
func keysFromPasswords(keyGen *KeyGenerator, passwords map[string]string) map[string]*[keySize]byte {
	res := make(map[string]*[keySize]byte, len(passwords))
	for folder, password := range passwords {
		res[folder] = keyGen.KeyFromPassword(folder, password)
	}
	return res
}

func knownBytes(folderID string) []byte {
	return []byte("syncthing" + folderID)
}

type KeyGenerator struct {
	mut        sync.Mutex
	folderKeys *lru.TwoQueueCache[folderKeyCacheKey, *[keySize]byte]
	fileKeys   *lru.TwoQueueCache[fileKeyCacheKey, *[keySize]byte]
	// Pools of AES-SIV AEADs, one pool per key, shared by all
	// connections: encryptFileInfo/DecryptFileInfo are free functions
	// and only reach the pools through the KeyGenerator they already
	// take as a parameter. Pointers, not values: copying a sync.Map
	// or atomic.Int64 would copy a lock (vet copylocks). The map is
	// capped at fileKeyCacheEntries pools; above the cap a fresh AEAD
	// is used. The key of the map is the key material itself, so one
	// map serves folderKeys (names) and fileKeys (block hashes and
	// file payloads).
	sivPools     *sync.Map // [32]byte -> *sync.Pool of cipher.AEAD
	sivPoolCount *atomic.Int64
}

func NewKeyGenerator() *KeyGenerator {
	folderKeys, _ := lru.New2Q[folderKeyCacheKey, *[keySize]byte](folderKeyCacheEntries)
	fileKeys, _ := lru.New2Q[fileKeyCacheKey, *[keySize]byte](fileKeyCacheEntries)
	return &KeyGenerator{
		folderKeys:   folderKeys,
		fileKeys:     fileKeys,
		sivPools:     &sync.Map{},
		sivPoolCount: new(atomic.Int64),
	}
}

type folderKeyCacheKey struct {
	folderID string
	password string
}

// KeyFromPassword uses key derivation to generate a stronger key from a
// probably weak password.
func (g *KeyGenerator) KeyFromPassword(folderID, password string) *[keySize]byte {
	cacheKey := folderKeyCacheKey{folderID, password}
	g.mut.Lock()
	defer g.mut.Unlock()
	if key, ok := g.folderKeys.Get(cacheKey); ok {
		return key
	}
	bs, err := scrypt.Key([]byte(password), knownBytes(folderID), 32768, 8, 1, keySize)
	if err != nil {
		panic("key derivation failure: " + err.Error())
	}
	if len(bs) != keySize {
		panic("key derivation failure: wrong number of bytes")
	}
	var key [keySize]byte
	copy(key[:], bs)
	g.folderKeys.Add(cacheKey, &key)
	return &key
}

var hkdfSalt = []byte("syncthing")

type fileKeyCacheKey struct {
	file string
	key  [keySize]byte
}

func (g *KeyGenerator) FileKey(filename string, folderKey *[keySize]byte) *[keySize]byte {
	g.mut.Lock()
	defer g.mut.Unlock()
	cacheKey := fileKeyCacheKey{filename, *folderKey}
	if key, ok := g.fileKeys.Get(cacheKey); ok {
		return key
	}
	kdf := hkdf.New(sha256.New, append(folderKey[:], filename...), hkdfSalt, nil)
	var fileKey [keySize]byte
	n, err := io.ReadFull(kdf, fileKey[:])
	if err != nil || n != keySize {
		panic("hkdf failure")
	}
	g.fileKeys.Add(cacheKey, &fileKey)
	return &fileKey
}

func PasswordToken(keyGen *KeyGenerator, folderID, password string) []byte {
	return encryptDeterministic(knownBytes(folderID), keyGen.KeyFromPassword(folderID, password), nil)
}

// slashify inserts slashes (and file extension) in the string to create an
// appropriate tree. ABCDEFGH... => A.syncthing-enc/BC/DEFGH... We can use
// forward slashes here because we're on the outside of native path formats,
// the slash is the wire format.
func slashify(s string) string {
	// We somewhat sloppily assume bytes == characters here, but the only
	// file names we should deal with are those that come from our base32
	// encoding.

	// One Grow covers the whole result: the input, the extension and
	// one slash per component (at most len(s)/maxPathComponent + 2).
	var b strings.Builder
	b.Grow(len(s) + len(encryptedDirExtension) + len(s)/maxPathComponent + 2)
	b.WriteString(s[:1])
	b.WriteString(encryptedDirExtension)
	b.WriteByte('/')
	b.WriteString(s[1:3])
	s = s[3:]

	for len(s) > maxPathComponent {
		b.WriteByte('/')
		b.WriteString(s[:maxPathComponent])
		s = s[maxPathComponent:]
	}
	if len(s) > 0 {
		b.WriteByte('/')
		b.WriteString(s)
	}
	return b.String()
}

// deslashify removes slashes and encrypted file extensions from the string.
// This is the inverse of slashify().
func deslashify(s string) (string, error) {
	if s == "" || !strings.HasPrefix(s[1:], encryptedDirExtension) {
		return "", fmt.Errorf("invalid encrypted path: %q", s)
	}
	// One Grow covers the whole result: the input minus the extension
	// (slashes only shrink it further).
	var b strings.Builder
	b.Grow(len(s) - len(encryptedDirExtension))
	b.WriteByte(s[0])
	for i := 1 + len(encryptedDirExtension); i < len(s); i++ {
		if s[i] != '/' {
			b.WriteByte(s[i])
		}
	}
	return b.String(), nil
}

type rawResponse struct {
	data []byte
}

func (r rawResponse) Data() []byte {
	return r.data
}

func (rawResponse) Close() {}
func (rawResponse) Wait()  {}

// IsEncryptedParent returns true if the path points at a parent directory of
// encrypted data, i.e. is not a "real" directory. This is determined by
// checking for a sentinel string in the path.
func IsEncryptedParent(pathComponents []string) bool {
	l := len(pathComponents)
	if l == 2 && len(pathComponents[1]) != 2 {
		return false
	} else if l == 0 {
		return false
	}
	if pathComponents[0] == "" {
		return false
	}
	if pathComponents[0][1:] != encryptedDirExtension {
		return false
	}
	if l < 2 {
		return true
	}
	for _, comp := range pathComponents[2:] {
		if len(comp) != maxPathComponent {
			return false
		}
	}
	return true
}

type folderKeyRegistry struct {
	keys map[string]*[keySize]byte // folder ID -> key
	mut  sync.RWMutex
}

func newFolderKeyRegistry() *folderKeyRegistry {
	return &folderKeyRegistry{
		keys: make(map[string]*[keySize]byte),
	}
}

func (r *folderKeyRegistry) get(folder string) (*[keySize]byte, bool) {
	r.mut.RLock()
	key, ok := r.keys[folder]
	r.mut.RUnlock()
	return key, ok
}

func (r *folderKeyRegistry) setPasswords(keyGen *KeyGenerator, passwords map[string]string) {
	r.mut.Lock()
	r.keys = keysFromPasswords(keyGen, passwords)
	r.mut.Unlock()
}
