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
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/syncthing/syncthing/lib/events"
	"github.com/syncthing/syncthing/lib/protocol"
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

// C1 (audit 6): getPagingParams must bound (page-1)*perpage to int32,
// so getFolderErrors, Jobs and newPager never see a wrapped negative
// start on 32-bit builds. The default perpage and all small values
// must be unchanged.
func TestGetPagingParams32BitSafe(t *testing.T) {
	t.Parallel()

	cases := []struct {
		query       string
		wantPage    int
		wantPerpage int
	}{
		{"", 1, 1 << 16}, // defaults unchanged
		{"page=2&perpage=100", 2, 100},
		{"page=2&perpage=1", 2, 1},                            // perpage 1 must not move the page: the int64 cap is load-bearing here (2^31 overflows int32)
		{"page=32768&perpage=65536", 32768, 65536},            // largest fitting product with default perpage
		{"page=32769&perpage=65536", 32768, 65536},            // capped: (32769-1)*65536 would exceed int32
		{"page=2147483647&perpage=2147483647", 2, 2147483647}, // worst case
		{"page=2147483647&perpage=1", 2147483647, 1},          // audit 7 C7: the echoed page must stay 2^31-1, never wrap to a negative number on 32-bit builds (uncapped maxPage is 2^31 here)
	}
	for _, tc := range cases {
		qs, err := url.ParseQuery(tc.query)
		if err != nil {
			t.Fatal(err)
		}
		page, perpage := getPagingParams(qs)
		if page != tc.wantPage || perpage != tc.wantPerpage {
			t.Errorf("getPagingParams(%q) = (%d, %d), want (%d, %d)", tc.query, page, perpage, tc.wantPage, tc.wantPerpage)
		}
		// The echoed page itself must stay within [1, 2^31-1]:
		// a negative page would be served verbatim in the JSON
		// response (audit 7 C7).
		if page < 1 || page > 2147483647 {
			t.Errorf("getPagingParams(%q): echoed page %d out of range [1, 2^31-1]", tc.query, page)
		}
		// The product as computed on a 32-bit build must stay
		// non-negative and equal to the 64-bit product.
		start32 := int32(page-1) * int32(perpage)
		if start32 < 0 {
			t.Errorf("getPagingParams(%q): (page-1)*perpage wraps to %d on int32", tc.query, start32)
		}
		if int64(start32) != int64(page-1)*int64(perpage) {
			t.Errorf("getPagingParams(%q): int32 product %d != int64 product %d", tc.query, start32, int64(page-1)*int64(perpage))
		}
	}
}

// Audit 6 #6: the constant middleware headers are assigned as
// pre-allocated slices under canonical keys, so a later Set on the
// same logical key must update the entry instead of creating a
// duplicate, and Get must find the value.
func TestMiddlewareHeadersCanonical(t *testing.T) {
	t.Parallel()

	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A later Set on the same logical key must update the entry
		// created by the middleware, not add a second one.
		w.Header().Set("X-Syncthing-ID", "other")
	})
	h := corsMiddleware(noCacheMiddleware(withDetailsMiddleware(protocol.DeviceID{}, inner)), false)
	req := httptest.NewRequest(http.MethodGet, "/rest/system/ping", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	for _, key := range []string{"X-Frame-Options", "X-Xss-Protection", "X-Content-Type-Options", "Cache-Control", "Pragma", "X-Syncthing-Version", "X-Syncthing-Id"} {
		if vals := w.Header()[key]; len(vals) != 1 {
			t.Errorf("header %q: got %d values %q, want exactly 1", key, len(vals), vals)
		}
	}
	if got := w.Header().Get("X-Syncthing-Id"); got != "other" {
		t.Errorf("X-Syncthing-Id after later Set = %q, want %q", got, "other")
	}
	// No duplicate entry under the non-canonical spelling.
	if vals := w.Header()["X-Syncthing-ID"]; len(vals) != 0 {
		t.Errorf("non-canonical key X-Syncthing-ID has values %q, want none", vals)
	}
}

// Audit 6 #9: restPing/getHealth write a constant JSON body,
// byte-identical to the previous sendJSON output.
func TestRestPingGetHealthBytes(t *testing.T) {
	t.Parallel()

	var s *service
	for _, tc := range []struct {
		name string
		fn   func(http.ResponseWriter, *http.Request)
		want string
	}{
		{"ping", s.restPing, "{\"ping\":\"pong\"}\n"},
		{"health", s.getHealth, "{\"status\":\"OK\"}\n"},
	} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		w := httptest.NewRecorder()
		tc.fn(w, req)
		if w.Body.String() != tc.want {
			t.Errorf("%s: body %q, want %q", tc.name, w.Body.String(), tc.want)
		}
		if ct := w.Header().Get("Content-Type"); ct != "application/json" {
			t.Errorf("%s: Content-Type %q, want application/json", tc.name, ct)
		}
	}
}

// Audit 7 C8: getEventSub on a service built without New must not
// panic on the uninitialized eventSubs map; the nil-guard must
// initialize all three maps.
func TestGetEventSubNilGuard(t *testing.T) {
	t.Parallel()

	s := &service{evLogger: events.NoopLogger}
	sub := s.getEventSub(DefaultEventMask)
	if sub == nil {
		t.Fatal("getEventSub returned nil subscription")
	}
	// A second mask must get its own subscription.
	if s.getEventSub(events.StartupComplete) == nil {
		t.Fatal("getEventSub returned nil subscription for second mask")
	}
}
