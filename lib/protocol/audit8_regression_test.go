// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

// Regression tests for the audit 8 protocol items: the lz4
// decompression-bomb cap (C2), the pooled message-shell reuse
// (top 10 #2) and the pooled handleRequest done channel (top 10 #7).

package protocol

import (
	"bytes"
	"encoding/binary"
	"io"
	"runtime"
	"sync"
	"testing"
	"time"

	lz4 "github.com/pierrec/lz4/v4"
	"google.golang.org/protobuf/proto"

	"github.com/syncthing/syncthing/internal/gen/bep"
)

// TestAudit8LZ4BombRejected: a tiny compressed payload claiming a huge
// decompressed size must be rejected by the ratio cap before any large
// buffer is allocated. A 12-byte payload claiming 1 MiB has a ratio
// far above the 255:1 maximum of the lz4 block format (255*(12-4) =
// 2040 bytes allowed).
func TestAudit8LZ4BombRejected(t *testing.T) {
	for _, claim := range []uint32{1 << 20, 0xFFFFFFFF} {
		payload := make([]byte, 12)
		binary.BigEndian.PutUint32(payload, claim)
		stream := new(bytes.Buffer)
		_ = binary.Write(stream, binary.BigEndian, uint32(len(payload)))
		stream.Write(payload)
		hdr := &bep.Header{Type: bep.MessageType_MESSAGE_TYPE_INDEX, Compression: bep.MessageCompression_MESSAGE_COMPRESSION_LZ4}
		c := &rawConnection{
			cr:          &countingReader{Reader: stream},
			cw:          &countingWriter{Writer: io.Discard},
			compression: CompressionNever,
		}
		runtime.GC()
		var m0, m1 runtime.MemStats
		runtime.ReadMemStats(&m0)
		_, err := c.readMessageAfterHeader(hdr, make([]byte, 4))
		runtime.ReadMemStats(&m1)
		if err == nil {
			t.Fatalf("claim %d: expected an error, got none", claim)
		}
		if alloc := m1.TotalAlloc - m0.TotalAlloc; alloc > 1<<20 {
			t.Errorf("claim %d: allocated %d bytes, expected < 1 MiB", claim, alloc)
		}
	}
}

// TestAudit8LZ4LegitHighRatioStillAccepted: the worst legitimate
// expansion (1 MiB of zeros, ~253.4:1) stays under the 255:1 cap, and
// a highly compressible real Response still round-trips.
func TestAudit8LZ4LegitHighRatioStillAccepted(t *testing.T) {
	zeros := make([]byte, 1<<20)
	comp := make([]byte, lz4.CompressBlockBound(len(zeros)))
	n, err := lz4Compress(zeros, comp)
	if err != nil {
		t.Fatal(err)
	}
	if ratio := float64(len(zeros)) / float64(n-4); ratio >= 255 {
		t.Fatalf("1 MiB of zeros compresses to %.1f:1, the 255:1 cap would reject it", ratio)
	}

	buf := new(bytes.Buffer)
	c := &rawConnection{
		cr:          &countingReader{Reader: buf},
		cw:          &countingWriter{Writer: buf},
		compression: CompressionAlways,
	}
	msg := (&Response{Data: make([]byte, 128<<10)}).toWire()
	if err := c.writeMessage(msg); err != nil {
		t.Fatal(err)
	}
	got, err := c.readMessage(make([]byte, 4))
	if err != nil {
		t.Fatalf("128 KiB zero Response rejected on receipt: %v", err)
	}
	if !bytes.Equal(got.(*bep.Response).Data, msg.Data) {
		t.Error("128 KiB zero Response round-trip mismatch")
	}
}

// TestAudit8PooledShellNoResidue: proto.Unmarshal resets a reused
// shell before decoding, which is what makes pooling the message
// shells safe. A Request decoded over a shell that held a different
// Request must carry no residue, and an Index with 1 file decoded
// over a shell that held 3 files must not keep ghost files.
func TestAudit8PooledShellNoResidue(t *testing.T) {
	a, err := proto.Marshal((&Request{Folder: "f", Name: "aaa", Offset: 1, Size: 2, Hash: make([]byte, 32), FromTemporary: true, BlockNo: 7}).toWire())
	if err != nil {
		t.Fatal(err)
	}
	b, err := proto.Marshal((&Request{Folder: "g", Name: "b"}).toWire())
	if err != nil {
		t.Fatal(err)
	}
	shell := new(bep.Request)
	if err := proto.Unmarshal(a, shell); err != nil {
		t.Fatal(err)
	}
	if err := proto.Unmarshal(b, shell); err != nil {
		t.Fatal(err)
	}
	if shell.Name != "b" || shell.Folder != "g" || len(shell.Hash) != 0 || shell.FromTemporary || shell.BlockNo != 0 || shell.Offset != 0 || shell.Size != 0 {
		t.Errorf("Request shell kept residue of the previous message: %+v", shell)
	}

	mkIdx := func(names ...string) []byte {
		files := make([]FileInfo, len(names))
		for i, n := range names {
			files[i] = FileInfo{Name: n, Type: FileInfoTypeFile, Size: 1, Blocks: []BlockInfo{{Size: 1, Hash: make([]byte, 32)}}}
		}
		raw, err := proto.Marshal((&Index{Folder: "default", Files: files}).toWire())
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	idxShell := new(bep.Index)
	if err := proto.Unmarshal(mkIdx("one", "two", "three"), idxShell); err != nil {
		t.Fatal(err)
	}
	if err := proto.Unmarshal(mkIdx("only"), idxShell); err != nil {
		t.Fatal(err)
	}
	if len(idxShell.Files) != 1 || idxShell.Files[0].Name != "only" {
		t.Errorf("Index shell kept ghost files: %d files", len(idxShell.Files))
	}
}

// audit8OrderingModel records the order of "received" (the outbox
// drainer took the message) vs "closed" (the response was closed by
// handleRequest) events, so a spuriously woken handleRequest -- one
// that returns before the message was sent -- is observable.
type audit8OrderingModel struct {
	mu     sync.Mutex
	events []string
}

func (m *audit8OrderingModel) log(ev string) {
	m.mu.Lock()
	m.events = append(m.events, ev)
	m.mu.Unlock()
}

func (m *audit8OrderingModel) Index(*Index) error                 { return nil }
func (m *audit8OrderingModel) IndexUpdate(*IndexUpdate) error     { return nil }
func (m *audit8OrderingModel) ClusterConfig(*ClusterConfig) error { return nil }
func (m *audit8OrderingModel) Closed(error)                       {}
func (m *audit8OrderingModel) DownloadProgress(*DownloadProgress) error {
	return nil
}

func (m *audit8OrderingModel) Request(*Request) (RequestResponse, error) {
	return &audit8OrderingResponse{onClose: func() { m.log("closed") }}, nil
}

type audit8OrderingResponse struct {
	onClose func()
}

func (*audit8OrderingResponse) Data() []byte { return nil }
func (r *audit8OrderingResponse) Close()     { r.onClose() }
func (*audit8OrderingResponse) Wait()        {}

// TestAudit8HandleRequestDonePool: the pooled done channel must wake
// handleRequest exactly once, only after the message was sent --
// never spuriously, even across many reuses -- and the send() failure
// path (nobody receiving) must not deadlock: it signals while
// handleRequest is still inside send(), which is why the channel is
// cap 1. The returned channel must be empty.
func TestAudit8HandleRequestDonePool(t *testing.T) {
	m := &audit8OrderingModel{}
	c := &rawConnection{
		model:  m,
		outbox: make(chan asyncMessage),
		closed: make(chan struct{}),
	}
	req := &Request{Folder: "folder", Name: "file", Size: 0, Hash: make([]byte, 32)}

	// Success path with a slow drainer: 200 reuses of the pooled
	// channel. The drainer sleeps before signalling, so a poisoned
	// (spuriously readable) channel would log "closed" before
	// "received" deterministically. The drainer also checks the
	// channel is empty when it is handed over: a stale signal left
	// in a recycled channel would show up here.
	const iters = 200
	var drainErrs []string
	var drainErrsMu sync.Mutex
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		for i := 0; i < iters; i++ {
			hm := <-c.outbox
			select {
			case <-hm.done:
				drainErrsMu.Lock()
				drainErrs = append(drainErrs, "done channel readable before signalling (stale signal)")
				drainErrsMu.Unlock()
			default:
			}
			time.Sleep(2 * time.Millisecond)
			m.log("received")
			hm.done <- struct{}{}
		}
	}()
	for i := 0; i < iters; i++ {
		c.handleRequest(req)
	}
	<-drainDone
	drainErrsMu.Lock()
	errs := append([]string(nil), drainErrs...)
	drainErrsMu.Unlock()
	if len(errs) != 0 {
		t.Fatal(errs[0])
	}
	m.mu.Lock()
	events := append([]string(nil), m.events...)
	m.mu.Unlock()
	if len(events) != 2*iters {
		t.Fatalf("got %d events, want %d", len(events), 2*iters)
	}
	for i := 0; i < iters; i++ {
		if events[2*i] != "received" || events[2*i+1] != "closed" {
			t.Fatalf("iteration %d: events out of order: %q, %q", i, events[2*i], events[2*i+1])
		}
	}

	// Failure path: the connection is closed and nobody drains the
	// outbox. send() must still signal done (from inside send(),
	// hence cap 1) instead of deadlocking.
	close(c.closed)
	done := make(chan struct{})
	go func() {
		c.handleRequest(req)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handleRequest did not return on the send() failure path (deadlock?)")
	}

	// A channel returned to the pool must be empty. The pool may
	// legitimately drop the item (per-P private slot, GC), in which
	// case Get returns nil and there is nothing to check.
	if v := c.donePool.Get(); v != nil {
		ch := v.(chan struct{})
		select {
		case <-ch:
			t.Fatal("pooled done channel is readable after being returned (stale signal)")
		default:
		}
	} else {
		t.Log("done pool dropped the channel between Put and Get (allowed); emptiness checked per iteration above")
	}
}
