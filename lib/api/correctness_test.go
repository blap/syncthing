// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/syncthing/syncthing/lib/events"
)

// C1: getRandomString must not allocate ~1 GB for ?length=1000000000.
func TestRandomStringLengthCapped(t *testing.T) {
	t.Parallel()

	baseURL := startHTTP(t, apiCfg)
	cli := &http.Client{Timeout: 10 * time.Second}

	for _, url := range []string{
		"/rest/svc/random/string?length=1000000000",
		"/rest/svc/random/string?length=2000",
	} {
		req, _ := http.NewRequest("GET", baseURL+url, nil)
		req.Header.Set("X-API-Key", testAPIKey)
		resp, err := cli.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var res map[string]string
		if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if len(res["random"]) != maxRandomStringLength {
			t.Errorf("%s: expected random string of length %d, got %d", url, maxRandomStringLength, len(res["random"]))
		}
	}
}

// C2: oversized request bodies are rejected (or truncated, for the
// error report) instead of being allocated in full.
func TestRequestBodyTooLarge(t *testing.T) {
	t.Parallel()

	baseURL := startHTTP(t, apiCfg)
	cli := &http.Client{Timeout: 10 * time.Second}

	// Ignores: a body over the cap must be rejected with 413, before
	// the model ever sees it.
	big := bytes.Repeat([]byte("x"), maxRequestBodySize+1)
	req, _ := http.NewRequest("POST", baseURL+"/rest/db/ignores?folder=default", bytes.NewReader(big))
	req.Header.Set("X-API-Key", testAPIKey)
	resp, err := cli.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("postDBIgnores oversized body: expected 413, got %d", resp.StatusCode)
	}

	// Folder versions restore: same cap.
	req, _ = http.NewRequest("POST", baseURL+"/rest/folder/versions?folder=default", bytes.NewReader(big))
	req.Header.Set("X-API-Key", testAPIKey)
	resp, err = cli.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("postFolderVersionsRestore oversized body: expected 413, got %d", resp.StatusCode)
	}

	// Small bodies still work.
	req, _ = http.NewRequest("POST", baseURL+"/rest/db/ignores?folder=default", strings.NewReader(`{"ignore":[]}`))
	req.Header.Set("X-API-Key", testAPIKey)
	resp, err = cli.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("postDBIgnores small body: expected 200, got %d", resp.StatusCode)
	}

	// System error: an oversized report is truncated and logged, not
	// allocated in full; the endpoint still answers 200.
	req, _ = http.NewRequest("POST", baseURL+"/rest/system/error", bytes.NewReader(big))
	req.Header.Set("X-API-Key", testAPIKey)
	resp, err = cli.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("postSystemError oversized body: expected 200, got %d", resp.StatusCode)
	}
}

// C2: unmarshalTo (all config POSTs) enforces the same cap.
func TestUnmarshalToBodyTooLarge(t *testing.T) {
	t.Parallel()

	var out map[string]any
	big := bytes.Repeat([]byte("x"), maxRequestBodySize+1)
	if err := unmarshalTo(io.NopCloser(bytes.NewReader(big)), &out); err == nil {
		t.Error("expected an error for an oversized body, got nil")
	}
	if err := unmarshalTo(io.NopCloser(strings.NewReader(`{"a":1}`)), &out); err != nil {
		t.Errorf("small body should unmarshal: %v", err)
	}
}

// noFlushWriter is an http.ResponseWriter that does not implement
// http.Flusher.
type noFlushWriter struct {
	header http.Header
	body   bytes.Buffer
	code   int
}

func (w *noFlushWriter) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}

func (w *noFlushWriter) Write(bs []byte) (int, error) { return w.body.Write(bs) }
func (w *noFlushWriter) WriteHeader(code int)         { w.code = code }

// C4: flushing must not panic when the ResponseWriter is not a Flusher.
func TestFlushResponseNoFlusher(t *testing.T) {
	t.Parallel()

	svc := &service{}
	w := &noFlushWriter{}
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("flushResponse panicked with a non-Flusher writer: %v", r)
		}
	}()
	svc.flushResponse(`{"ok": "test"}`, w)
	if !strings.Contains(w.body.String(), `"ok": "test"`) {
		t.Errorf("unexpected body %q", w.body.String())
	}
}

func TestGetEventsNoFlusher(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	evLogger := events.NewLogger()
	go evLogger.Serve(ctx)
	sub := evLogger.Subscribe(events.AllEvents)
	defer sub.Unsubscribe()
	bufsub := events.NewBufferedSubscription(sub, 10)

	svc := &service{}
	req := httptest.NewRequest("GET", "/rest/events?since=0&timeout=0", nil)
	w := &noFlushWriter{}
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("getEvents panicked with a non-Flusher writer: %v", r)
		}
	}()
	svc.getEvents(w, req, bufsub)
	if got := strings.TrimSpace(w.body.String()); got != "[]" {
		t.Errorf("expected empty event list, got %q", got)
	}
}
