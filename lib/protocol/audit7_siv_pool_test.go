// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package protocol

import (
	"bytes"
	"context"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/syncthing/syncthing/internal/gen/bep"
	"github.com/syncthing/syncthing/lib/testutil"
)

// a7FakeRawModel is a minimal rawModel returning fixed data for every
// request.
type a7FakeRawModel struct {
	data []byte
}

func (m *a7FakeRawModel) Index(*Index) error                       { return nil }
func (m *a7FakeRawModel) IndexUpdate(*IndexUpdate) error           { return nil }
func (m *a7FakeRawModel) ClusterConfig(*ClusterConfig) error       { return nil }
func (m *a7FakeRawModel) Closed(error)                             {}
func (m *a7FakeRawModel) DownloadProgress(*DownloadProgress) error { return nil }

func (m *a7FakeRawModel) Request(*Request) (RequestResponse, error) {
	buf := make([]byte, len(m.data))
	copy(buf, m.data)
	return &fakeRequestResponse{buf}, nil
}

// TestSIVPoolConnectionRequest pins the pooled AES-SIV path of
// encryptedConnection.Request: the encrypted block hash must be
// byte-identical to a fresh encryptBlockHash, deterministic across
// calls for the same file, and the response must still decrypt. It
// also checks the pool map actually fills (one pool per fileKey) and
// that a second file gets its own pool.
func TestSIVPoolConnectionRequest(t *testing.T) {
	var key [keySize]byte
	m := newTestModel()
	c := getRawConnection(NewConnection(c0ID, nil, nil, testutil.NoopCloser{}, m, new(mockedConnectionInfo), CompressionNever, testKeyGen))
	e := newEncryptedConnection(c, c, newFolderKeyRegistry(), testKeyGen)
	e.folderKeys.keys["folder"] = &key
	fileKey := testKeyGen.FileKey("file", &key)

	var mu sync.Mutex
	var seenHashes [][]byte
	go func() {
		for msg := range c.outbox {
			req := msg.msg.(*bep.Request)
			mu.Lock()
			seenHashes = append(seenHashes, append([]byte(nil), req.Hash...))
			mu.Unlock()
			// The outgoing name is encrypted; decrypt it to find the
			// fileKey the requester will use to decrypt the response.
			realName, err := decryptName(req.Name, &key)
			if err != nil {
				c.handleResponse(&Response{ID: int(req.Id), Code: ErrorCodeGeneric})
				continue
			}
			fk := testKeyGen.FileKey(realName, &key)
			c.handleResponse(&Response{ID: int(req.Id), Data: encryptBytes(make([]byte, minPaddedSize), fk)})
		}
	}()

	// Two requests for the same file: both must succeed and produce
	// the same encrypted hash as a fresh AEAD.
	for i := 0; i < 2; i++ {
		bs, err := e.Request(context.Background(), &Request{Folder: "folder", Name: "file", Size: minPaddedSize, Hash: make([]byte, 32)})
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		if len(bs) != minPaddedSize {
			t.Fatalf("request %d: bad size %d", i, len(bs))
		}
	}
	if got := e.sivPoolCount.Load(); got != 2 {
		t.Fatalf("expected 2 SIV pools after 2 requests for one file (folderKey name pool + fileKey block-hash pool), got %d", got)
	}
	mu.Lock()
	hashes := append([][]byte(nil), seenHashes...)
	mu.Unlock()
	if len(hashes) != 2 {
		t.Fatalf("expected 2 outgoing requests, got %d", len(hashes))
	}
	want := encryptBlockHash(make([]byte, 32), 0, fileKey)
	for i, h := range hashes {
		if !bytes.Equal(h, want) {
			t.Fatalf("request %d: pooled encrypted hash differs from fresh encryptBlockHash", i)
		}
	}

	// A second file gets its own block-hash pool; the name pool is
	// shared (same folderKey).
	if _, err := e.Request(context.Background(), &Request{Folder: "folder", Name: "other", Size: minPaddedSize, Hash: make([]byte, 32)}); err != nil {
		t.Fatalf("second file request: %v", err)
	}
	if got := e.sivPoolCount.Load(); got != 3 {
		t.Fatalf("expected 3 SIV pools after a second file (1 name pool + 2 block-hash pools), got %d", got)
	}
}

// TestSIVPoolModelRequest pins the pooled AES-SIV path of
// encryptedModel.Request: the data must round-trip, Seal/Open
// interleaving must work across calls, and an Open with a tampered
// hash must still fail after the AEAD has been reused.
func TestSIVPoolModelRequest(t *testing.T) {
	var key [keySize]byte
	plain := make([]byte, minPaddedSize)
	for i := range plain {
		plain[i] = byte(i)
	}
	e := newEncryptedModel(&a7FakeRawModel{data: plain}, testKeyGen)
	e.folderKeys.keys["folder"] = &key
	fileKey := testKeyGen.FileKey("file", &key)

	encName := encryptName("file", &key)
	encHash := encryptBlockHash(make([]byte, 32), 0, fileKey)
	newReq := func() *Request {
		return &Request{
			Folder: "folder", Name: encName,
			Size: minPaddedSize + blockOverhead, Offset: 0, BlockNo: 0,
			Hash: encHash,
		}
	}

	for i := 0; i < 2; i++ {
		resp, err := e.Request(newReq())
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		// The model side returns the response encrypted for the
		// untrusted device; decrypt it and compare.
		dec, err := DecryptBytes(resp.Data(), fileKey)
		if err != nil {
			t.Fatalf("request %d: decrypting response: %v", i, err)
		}
		if !bytes.Equal(dec, plain) {
			t.Fatalf("request %d: wrong data", i)
		}
		resp.Close()
	}
	if got := e.sivPoolCount.Load(); got != 2 {
		t.Fatalf("expected 2 SIV pools after 2 requests for one file (folderKey name pool + fileKey block-hash pool), got %d", got)
	}

	// Tampered hash must fail even after the AEAD was reused.
	bad := newReq()
	bad.Hash = append([]byte(nil), encHash...)
	bad.Hash[0] ^= 0xff
	if _, err := e.Request(bad); err == nil {
		t.Fatal("expected error for tampered block hash, got nil")
	}
}

// TestSIVPoolCap pins the pool-map cap: at most fileKeyCacheEntries
// (5,000) pools are created, and requests past the cap still succeed
// with a fresh AEAD (no regression, just no saving).
func TestSIVPoolCap(t *testing.T) {
	var key [keySize]byte
	plain := make([]byte, minPaddedSize)
	e := newEncryptedModel(&a7FakeRawModel{data: plain}, testKeyGen)
	e.folderKeys.keys["folder"] = &key

	for i := 0; i < fileKeyCacheEntries+5; i++ {
		name := "file-" + strconv.Itoa(i)
		fileKey := testKeyGen.FileKey(name, &key)
		resp, err := e.Request(&Request{
			Folder: "folder", Name: encryptName(name, &key),
			Size: minPaddedSize + blockOverhead, Offset: 0, BlockNo: 0,
			Hash: encryptBlockHash(make([]byte, 32), 0, fileKey),
		})
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		dec, err := DecryptBytes(resp.Data(), fileKey)
		if err != nil || !bytes.Equal(dec, plain) {
			t.Fatalf("request %d: wrong data (%v)", i, err)
		}
		resp.Close()
	}
	if got := e.sivPoolCount.Load(); got != fileKeyCacheEntries {
		t.Fatalf("expected %d SIV pools at the cap, got %d", fileKeyCacheEntries, got)
	}
}

// TestSIVPoolConcurrentRequests exercises the pools from several
// goroutines at once: an AEAD must never be used concurrently or
// returned twice, which would show up as wrong data, authentication
// failures, or a -race report.
func TestSIVPoolConcurrentRequests(t *testing.T) {
	var key [keySize]byte
	plain := make([]byte, minPaddedSize)
	for i := range plain {
		plain[i] = byte(i)
	}

	// Model side.
	me := newEncryptedModel(&a7FakeRawModel{data: plain}, testKeyGen)
	me.folderKeys.keys["folder"] = &key
	fileKey := testKeyGen.FileKey("file", &key)
	encName := encryptName("file", &key)
	encHash := encryptBlockHash(make([]byte, 32), 0, fileKey)

	// Connection side.
	m := newTestModel()
	c := getRawConnection(NewConnection(c0ID, nil, nil, testutil.NoopCloser{}, m, new(mockedConnectionInfo), CompressionNever, testKeyGen))
	ce := newEncryptedConnection(c, c, newFolderKeyRegistry(), testKeyGen)
	ce.folderKeys.keys["folder"] = &key
	go func() {
		for msg := range c.outbox {
			req := msg.msg.(*bep.Request)
			c.handleResponse(&Response{ID: int(req.Id), Data: encryptBytes(make([]byte, minPaddedSize), fileKey)})
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				resp, err := me.Request(&Request{
					Folder: "folder", Name: encName,
					Size: minPaddedSize + blockOverhead, Offset: 0, BlockNo: 0,
					Hash: encHash,
				})
				if err != nil {
					t.Errorf("model request: %v", err)
					return
				}
				dec, err := DecryptBytes(resp.Data(), fileKey)
				if err != nil {
					t.Errorf("model request: decrypting response: %v", err)
					resp.Close()
					return
				}
				if !bytes.Equal(dec, plain) {
					t.Errorf("model request: wrong data")
					resp.Close()
					return
				}
				resp.Close()
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				bs, err := ce.Request(ctx, &Request{Folder: "folder", Name: "file", Size: minPaddedSize})
				if err != nil {
					t.Errorf("connection request: %v", err)
					return
				}
				if len(bs) != minPaddedSize {
					t.Errorf("connection request: bad size %d", len(bs))
					return
				}
			}
		}()
	}
	wg.Wait()
}
