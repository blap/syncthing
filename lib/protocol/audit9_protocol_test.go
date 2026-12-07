// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package protocol

import (
	"bytes"
	"context"
	"encoding/binary"
	"sync"
	"testing"

	"github.com/miscreant/miscreant.go"
	"github.com/syncthing/syncthing/internal/gen/bep"
	"github.com/syncthing/syncthing/lib/testutil"
)

// TestAudit9SIVPoolRequestNames pins the pooled AES-SIV path for Request
// names (audit 9 #1): the encrypted name sent by encryptedConnection.Request
// must be byte-identical to a fresh encryptName, deterministic across
// calls, and the name decrypted by encryptedModel.Request must round-trip.
// A tampered name must still fail after the AEAD has been reused.
func TestAudit9SIVPoolRequestNames(t *testing.T) {
	var key [keySize]byte

	// Connection side: capture the outgoing encrypted name.
	m := newTestModel()
	c := getRawConnection(NewConnection(c0ID, nil, nil, testutil.NoopCloser{}, m, new(mockedConnectionInfo), CompressionNever, testKeyGen))
	e := newEncryptedConnection(c, c, newFolderKeyRegistry(), testKeyGen)
	e.folderKeys.keys["folder"] = &key
	fileKey := testKeyGen.FileKey("file", &key)
	names := make(chan string, 8)
	go func() {
		for msg := range c.outbox {
			req := msg.msg.(*bep.Request)
			names <- req.Name
			c.handleResponse(&Response{ID: int(req.Id), Data: encryptBytes(make([]byte, minPaddedSize), fileKey)})
		}
	}()

	wantName := encryptName("file", &key)
	for i := 0; i < 2; i++ {
		bs, err := e.Request(context.Background(), &Request{Folder: "folder", Name: "file", Size: minPaddedSize, Hash: make([]byte, 32)})
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		if len(bs) != minPaddedSize {
			t.Fatalf("request %d: bad size %d", i, len(bs))
		}
		if got := <-names; got != wantName {
			t.Fatalf("request %d: pooled encrypted name %q differs from fresh encryptName %q", i, got, wantName)
		}
	}

	// Model side: the pooled decryptName must accept the fresh
	// encryptName output, round-trip the data, and reject a tampered
	// name even after the AEAD has been reused.
	plain := make([]byte, minPaddedSize)
	for i := range plain {
		plain[i] = byte(i)
	}
	me := newEncryptedModel(&a7FakeRawModel{data: plain}, testKeyGen)
	me.folderKeys.keys["folder"] = &key
	encHash := encryptBlockHash(make([]byte, 32), 0, fileKey)
	newReq := func(name string) *Request {
		return &Request{
			Folder: "folder", Name: name,
			Size: minPaddedSize + blockOverhead, Offset: 0, BlockNo: 0,
			Hash: encHash,
		}
	}
	for i := 0; i < 2; i++ {
		resp, err := me.Request(newReq(wantName))
		if err != nil {
			t.Fatalf("model request %d: %v", i, err)
		}
		dec, err := DecryptBytes(resp.Data(), fileKey)
		if err != nil || !bytes.Equal(dec, plain) {
			t.Fatalf("model request %d: wrong data (%v)", i, err)
		}
		resp.Close()
	}

	// Tamper with the last base32 character of the encrypted name:
	// same length and still valid base32, so the failure must come
	// from the AEAD authentication, after reuse.
	bad := []byte(wantName)
	if bad[len(bad)-1] == 'A' {
		bad[len(bad)-1] = 'B'
	} else {
		bad[len(bad)-1] = 'A'
	}
	if _, err := me.Request(newReq(string(bad))); err == nil {
		t.Fatal("expected error for tampered encrypted name, got nil")
	}

	// A name encrypted under a different folder key must not decrypt.
	var otherKey [keySize]byte
	otherKey[0] = 1
	if _, err := me.Request(newReq(encryptName("file", &otherKey))); err == nil {
		t.Fatal("expected error for name encrypted under another key, got nil")
	}
}

// TestAudit9SIVPoolFileInfo pins the pooled AES-SIV paths of the Index
// path (audit 9 #2): encryptFileInfo must be byte-identical to the
// unpooled construction (fresh AEAD for the block hashes, fresh
// encryptName for the name), DecryptFileInfo must round-trip after
// reuse, and tampering with either the name or the payload must fail.
func TestAudit9SIVPoolFileInfo(t *testing.T) {
	kg := NewKeyGenerator()
	var key [keySize]byte
	fi := encFileInfo()
	fileKey := kg.FileKey(fi.Name, &key)

	// Reference block hashes from a fresh AEAD, as the unpooled code
	// built them.
	refAEAD, err := miscreant.NewAEAD(miscreantAlgo, fileKey[:], 0)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		enc := encryptFileInfo(kg, fi, &key)
		if got, want := enc.Name, encryptName(fi.Name, &key); got != want {
			t.Fatalf("encrypt %d: pooled encrypted name %q differs from fresh encryptName %q", i, got, want)
		}
		for j, b := range fi.Blocks {
			var additional [8]byte
			binary.BigEndian.PutUint64(additional[:], uint64(b.Offset))
			size := b.Size
			if size < minPaddedSize {
				size = minPaddedSize
			}
			want := refAEAD.Seal(nil, nil, b.Hash, additional[:])
			if !bytes.Equal(enc.Blocks[j].Hash, want) {
				t.Fatalf("encrypt %d block %d: pooled encrypted hash differs from fresh AEAD", i, j)
			}
			if enc.Blocks[j].Size != size+blockOverhead {
				t.Fatalf("encrypt %d block %d: bad size %d", i, j, enc.Blocks[j].Size)
			}
		}
		dec, err := DecryptFileInfo(kg, enc, &key)
		if err != nil {
			t.Fatalf("decrypt %d: %v", i, err)
		}
		if dec.Name != fi.Name || len(dec.Blocks) != len(fi.Blocks) {
			t.Fatalf("decrypt %d: wrong file info %+v", i, dec)
		}
		for j := range fi.Blocks {
			if !bytes.Equal(dec.Blocks[j].Hash, fi.Blocks[j].Hash) {
				t.Fatalf("decrypt %d block %d: hash mismatch", i, j)
			}
		}
	}
	// One pool for the fileKey (block hashes) plus one for the
	// folderKey (name); a second file shares the name pool.
	if got := kg.sivPoolCount.Load(); got != 2 {
		t.Fatalf("expected 2 SIV pools on the KeyGenerator (fileKey + folderKey), got %d", got)
	}
	other := encFileInfo()
	other.Name = "other"
	_ = encryptFileInfo(kg, other, &key)
	if got := kg.sivPoolCount.Load(); got != 3 {
		t.Fatalf("expected 3 SIV pools after a second file, got %d", got)
	}

	// Tampered name and tampered payload must both fail after reuse.
	enc := encryptFileInfo(kg, fi, &key)
	badName := enc
	badName.Name = badName.Name[:len(badName.Name)-1] + "A"
	if _, err := DecryptFileInfo(kg, badName, &key); err == nil {
		t.Fatal("expected error for tampered encrypted name, got nil")
	}
	badPayload := enc
	badPayload.Encrypted = append([]byte(nil), enc.Encrypted...)
	badPayload.Encrypted[0] ^= 0xff
	if _, err := DecryptFileInfo(kg, badPayload, &key); err == nil {
		t.Fatal("expected error for tampered encrypted payload, got nil")
	}
}

// TestAudit9SIVPoolFileInfoConcurrent exercises the KeyGenerator pools
// from several goroutines at once: an AEAD must never be used
// concurrently, which would show up as wrong data, authentication
// failures, or a -race report.
func TestAudit9SIVPoolFileInfoConcurrent(t *testing.T) {
	kg := NewKeyGenerator()
	var key [keySize]byte
	fi := encFileInfo()

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				enc := encryptFileInfo(kg, fi, &key)
				dec, err := DecryptFileInfo(kg, enc, &key)
				if err != nil {
					t.Errorf("decrypt: %v", err)
					return
				}
				if dec.Name != fi.Name {
					t.Errorf("wrong name %q", dec.Name)
					return
				}
			}
		}()
	}
	wg.Wait()
}

// TestAudit9BufferPoolLenOnlyZeroed pins the BufferPool.Get contract
// (audit 9 #8): only the returned [:len] is zeroed. A pooled buffer is
// poisoned over its whole capacity, returned, and checked out again:
// [:len] must be all zeroes on every checkout, whether the pool hands
// back the poisoned buffer or a fresh one.
func TestAudit9BufferPoolLenOnlyZeroed(t *testing.T) {
	for _, size := range []int{48, 108, 4096, 131080} {
		bp := newBufferPool()
		// Prime the pool with a poisoned buffer, retrying because
		// sync.Pool may drop a Put (notably under -race).
		poisoned := false
		for attempt := 0; attempt < 10 && !poisoned; attempt++ {
			bs := bp.Get(size)
			for i := range bs[:cap(bs)] {
				bs[:cap(bs)][i] = 0xAA
			}
			bp.Put(bs)
			bs2 := bp.Get(size)
			if len(bs2) != size {
				t.Fatalf("size %d: bad len %d", size, len(bs2))
			}
			if &bs2[:1][0] == &bs[:1][0] {
				poisoned = true
			}
			for i, v := range bs2 {
				if v != 0 {
					t.Fatalf("size %d: [:len] not zeroed at %d (attempt %d)", size, i, attempt)
				}
			}
			bp.Put(bs2)
		}
		if !poisoned {
			t.Logf("size %d: pool never returned the poisoned buffer in 10 attempts; [:len] zeroed held on fresh buffers", size)
		}
	}
}
