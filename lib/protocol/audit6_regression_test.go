// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

// Regression tests for the audit 6 protocol correctness fixes (C4, C5,
// C6). These guard behaviour that previously failed silently (a leaked
// awaiting entry, a panic, an accepted invalid index); keep them.

package protocol

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/syncthing/syncthing/lib/testutil"
)

// C4: a cancelled Request must not leak its awaiting entry, whether the
// cancellation hits while sending or while waiting for the response.
func TestRequestCancelledDoesNotLeakAwaiting(t *testing.T) {
	t.Run("during send", func(t *testing.T) {
		m := newTestModel()
		c := getRawConnection(NewConnection(c0ID, new(bytes.Buffer), new(bytes.Buffer), testutil.NoopCloser{}, m, new(mockedConnectionInfo), CompressionNever, testKeyGen))
		// Not started: no writerLoop consumes outbox, so send blocks until ctx fires.
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(50 * time.Millisecond)
			cancel()
		}()
		_, err := c.Request(ctx, &Request{Folder: "default", Name: "foo", Size: 100, Hash: make([]byte, 32)})
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("expected ErrClosed, got %v", err)
		}
		c.awaitingMut.Lock()
		n := len(c.awaiting)
		c.awaitingMut.Unlock()
		if n != 0 {
			t.Fatalf("awaiting leaked %d entries after cancelled Request (send path)", n)
		}
	})

	t.Run("while waiting", func(t *testing.T) {
		m := newTestModel()
		ar, _ := io.Pipe()
		br, bw := io.Pipe()
		// Drain what c0 writes (and discard it) so its writes succeed, but
		// never send a Response back: the Request then sits in the final
		// select waiting for a response.
		go io.Copy(io.Discard, br)
		c0 := getRawConnection(NewConnection(c0ID, ar, bw, testutil.NoopCloser{}, m, new(mockedConnectionInfo), CompressionNever, testKeyGen))
		c0.Start()
		defer closeAndWait(c0, ar, bw, br)
		// writerLoop only serves outbox after the first ClusterConfig.
		c0.ClusterConfig(&ClusterConfig{}, nil)

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := c0.Request(ctx, &Request{Folder: "default", Name: "foo", Size: 100, Hash: make([]byte, 32)})
			done <- err
		}()
		time.Sleep(200 * time.Millisecond)
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled, got %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Request did not return after cancel")
		}
		c0.awaitingMut.Lock()
		n := len(c0.awaiting)
		c0.awaitingMut.Unlock()
		if n != 0 {
			t.Fatalf("awaiting leaked %d entries after cancelled Request (wait path)", n)
		}
		// A late response must not panic and must not resurrect the entry.
		id := c0.nextID - 1
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("late handleResponse panicked: %v", r)
				}
			}()
			c0.handleResponse(&Response{ID: id, Code: 0, Data: []byte("late")})
		}()
		c0.awaitingMut.Lock()
		n = len(c0.awaiting)
		c0.awaitingMut.Unlock()
		if n != 0 {
			t.Fatalf("awaiting has %d entries after late response", n)
		}
	})
}

// C5: Close(nil) must not panic; the model is closed with a generic
// (non-nil) reason.
func TestCloseNilDoesNotPanic(t *testing.T) {
	oldCloseTimeout := CloseTimeout
	CloseTimeout = 50 * time.Millisecond
	defer func() { CloseTimeout = oldCloseTimeout }()

	m := newTestModel()
	c := getRawConnection(NewConnection(c0ID, new(bytes.Buffer), new(bytes.Buffer), testutil.NoopCloser{}, m, new(mockedConnectionInfo), CompressionNever, testKeyGen))
	// Not started, on purpose (audit repro): Close must not panic.
	c.Close(nil)
	select {
	case <-m.closedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("model.Closed not called after Close(nil)")
	}
	if err := m.closedError(); err == nil {
		t.Error("expected a non-nil close reason in model.Closed, got nil")
	}
}

// C6: Index/IndexUpdate messages with a folder name over 1024 chars, a
// negative last/prev sequence, or a file with a negative sequence must
// be rejected on receipt; a valid index must still be accepted.
func TestIndexValidationRejectsInvalidSequences(t *testing.T) {
	newConn := func(buf *bytes.Buffer) *rawConnection {
		return &rawConnection{
			cr:          &countingReader{Reader: buf},
			cw:          &countingWriter{Writer: buf},
			compression: CompressionNever,
		}
	}
	validFile := FileInfo{
		Name:   "foo",
		Type:   FileInfoTypeFile,
		Size:   1234,
		Blocks: []BlockInfo{{Size: 1234, Offset: 0, Hash: make([]byte, 32)}},
	}

	cases := []struct {
		name    string
		write   func(c *rawConnection) error
		wantSub string
	}{
		{
			name: "folder 2000 chars",
			write: func(c *rawConnection) error {
				return c.writeMessage((&Index{Folder: strings.Repeat("a", 2000), Files: []FileInfo{validFile}}).toWire())
			},
			wantSub: "folder",
		},
		{
			name: "LastSequence -1",
			write: func(c *rawConnection) error {
				return c.writeMessage((&Index{Folder: "default", LastSequence: -1, Files: []FileInfo{validFile}}).toWire())
			},
			wantSub: "sequence",
		},
		{
			name: "file Sequence -5",
			write: func(c *rawConnection) error {
				f := validFile
				f.Sequence = -5
				return c.writeMessage((&Index{Folder: "default", Files: []FileInfo{f}}).toWire())
			},
			wantSub: "sequence",
		},
		{
			name: "all three at once",
			write: func(c *rawConnection) error {
				f := validFile
				f.Sequence = -5
				return c.writeMessage((&Index{Folder: strings.Repeat("a", 2000), LastSequence: -1, Files: []FileInfo{f}}).toWire())
			},
			wantSub: "",
		},
		{
			name: "IndexUpdate PrevSequence -9",
			write: func(c *rawConnection) error {
				return c.writeMessage((&IndexUpdate{Folder: "default", PrevSequence: -9, Files: []FileInfo{validFile}}).toWire())
			},
			wantSub: "sequence",
		},
		{
			name: "IndexUpdate LastSequence -1",
			write: func(c *rawConnection) error {
				return c.writeMessage((&IndexUpdate{Folder: "default", LastSequence: -1, Files: []FileInfo{validFile}}).toWire())
			},
			wantSub: "sequence",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := new(bytes.Buffer)
			c := newConn(buf)
			if err := tc.write(c); err != nil {
				t.Fatalf("writeMessage failed: %v", err)
			}
			_, err := c.readMessage(make([]byte, 4))
			if err == nil {
				t.Fatalf("expected readMessage to reject invalid index, got nil error")
			}
			if tc.wantSub != "" && !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error %v does not mention %q", err, tc.wantSub)
			}
		})
	}

	t.Run("valid index still accepted", func(t *testing.T) {
		buf := new(bytes.Buffer)
		c := newConn(buf)
		if err := c.writeMessage((&Index{Folder: "default", Files: []FileInfo{validFile}}).toWire()); err != nil {
			t.Fatal(err)
		}
		if _, err := c.readMessage(make([]byte, 4)); err != nil {
			t.Fatalf("valid index rejected: %v", err)
		}
	})
}
