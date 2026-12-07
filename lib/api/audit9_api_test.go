// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/julienschmidt/httprouter"

	"github.com/syncthing/syncthing/internal/db"
	"github.com/syncthing/syncthing/internal/db/sqlite"
	"github.com/syncthing/syncthing/internal/slogutil"
	"github.com/syncthing/syncthing/lib/config"
	connmocks "github.com/syncthing/syncthing/lib/connections/mocks"
	"github.com/syncthing/syncthing/lib/discover"
	discovermocks "github.com/syncthing/syncthing/lib/discover/mocks"
	"github.com/syncthing/syncthing/lib/events"
	eventmocks "github.com/syncthing/syncthing/lib/events/mocks"
	"github.com/syncthing/syncthing/lib/model"
	modelmocks "github.com/syncthing/syncthing/lib/model/mocks"
	"github.com/syncthing/syncthing/lib/protocol"
	"github.com/syncthing/syncthing/lib/ur"
)

func audit9Service(t *testing.T, ann bool, childErrors map[string]error, cache map[protocol.DeviceID]discover.CacheEntry) *service {
	t.Helper()
	cfg := newMockedConfig()
	cfg.GUIReturns(config.GUIConfiguration{APIKey: testAPIKey, RawAddress: "127.0.0.1:0"})
	cfg.OptionsReturns(config.OptionsConfiguration{LocalAnnEnabled: ann, GlobalAnnEnabled: ann})
	discoverer := new(discovermocks.Manager)
	if childErrors != nil {
		discoverer.ChildErrorsReturns(childErrors)
	}
	if cache != nil {
		discoverer.CacheReturns(cache)
	}
	m := new(modelmocks.Model)
	eventSub := new(eventmocks.BufferedSubscription)
	diskEventSub := new(eventmocks.BufferedSubscription)
	connections := new(connmocks.Service)
	mockedSummary := &modelmocks.FolderSummaryService{}
	mockedSummary.SummaryReturns(new(model.FolderSummary), nil)
	urService := ur.New(cfg, m, connections, false)
	mdb, err := sqlite.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		mdb.Close()
	})
	kdb := db.NewMiscDB(mdb)
	svc := New(protocol.LocalDeviceID, cfg, "../../gui", "syncthing", m, eventSub, diskEventSub, events.NoopLogger, discoverer, connections, urService, mockedSummary, slogutil.NewRecorder(0), slogutil.NewRecorder(0), false, kdb).(*service)
	svc.listenerAddr = &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8384}
	return svc
}

// audit9JSONKeys returns the top-level object keys of raw in order.
func audit9JSONKeys(t *testing.T, raw []byte) []string {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		t.Fatal(err)
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		t.Fatalf("expected object, got %v", tok)
	}
	var keys []string
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			t.Fatal(err)
		}
		key, ok := tok.(string)
		if !ok {
			t.Fatalf("expected string key, got %v", tok)
		}
		keys = append(keys, key)
		var skip any
		if err := dec.Decode(&skip); err != nil {
			t.Fatal(err)
		}
	}
	return keys
}

func audit9StatusKeys(t *testing.T, svc *service) ([]string, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	svc.getSystemStatus(rec, httptest.NewRequest("GET", "/rest/system/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	var res map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	return audit9JSONKeys(t, rec.Body.Bytes()), res
}

// #3: getSystemStatus emits the keys in alphabetical order (the order
// the map encoder used to produce), with no discovery keys when
// announcement is off.
func TestGetSystemStatusKeysAnnOff(t *testing.T) {
	t.Parallel()

	svc := audit9Service(t, false, nil, nil)
	keys, res := audit9StatusKeys(t, svc)
	want := []string{"alloc", "connectionServiceStatus", "cpuPercent", "goroutines", "guiAddressOverridden", "guiAddressUsed", "lastDialStatus", "myID", "pathSeparator", "startTime", "sys", "tilde", "uptime", "urVersionMax"}
	if !slicesEqual(keys, want) {
		t.Fatalf("keys = %v, want %v", keys, want)
	}
	if res["cpuPercent"] != float64(0) {
		t.Errorf("cpuPercent = %v, want 0", res["cpuPercent"])
	}
	if res["urVersionMax"] != float64(3) {
		t.Errorf("urVersionMax = %v, want 3", res["urVersionMax"])
	}
	if res["pathSeparator"] != string(filepath.Separator) {
		t.Errorf("pathSeparator = %v, want %v", res["pathSeparator"], string(filepath.Separator))
	}
	if res["myID"] == "" {
		t.Error("myID empty")
	}
}

// #3: with announcement on, the four discovery keys exist, in
// alphabetical position, with the right values.
func TestGetSystemStatusKeysAnnOn(t *testing.T) {
	t.Parallel()

	svc := audit9Service(t, true, map[string]error{
		"global": errors.New("boom"),
		"local":  nil,
	}, nil)
	keys, res := audit9StatusKeys(t, svc)
	want := []string{"alloc", "connectionServiceStatus", "cpuPercent", "discoveryEnabled", "discoveryErrors", "discoveryMethods", "discoveryStatus", "goroutines", "guiAddressOverridden", "guiAddressUsed", "lastDialStatus", "myID", "pathSeparator", "startTime", "sys", "tilde", "uptime", "urVersionMax"}
	if !slicesEqual(keys, want) {
		t.Fatalf("keys = %v, want %v", keys, want)
	}
	if res["discoveryEnabled"] != true {
		t.Errorf("discoveryEnabled = %v, want true", res["discoveryEnabled"])
	}
	if res["discoveryMethods"] != float64(2) {
		t.Errorf("discoveryMethods = %v, want 2", res["discoveryMethods"])
	}
	status, ok := res["discoveryStatus"].(map[string]any)
	if !ok || len(status) != 2 {
		t.Fatalf("discoveryStatus = %v, want 2 entries", res["discoveryStatus"])
	}
	if global, ok := status["global"].(map[string]any); !ok || global["error"] != "boom" {
		t.Errorf("discoveryStatus[global] = %v, want error boom", status["global"])
	}
	if local, ok := status["local"].(map[string]any); !ok || local["error"] != nil {
		t.Errorf("discoveryStatus[local] = %v, want null error", status["local"])
	}
	errs, ok := res["discoveryErrors"].(map[string]any)
	if !ok || len(errs) != 1 || errs["global"] != "boom" {
		t.Errorf("discoveryErrors = %v, want {global: boom}", res["discoveryErrors"])
	}
}

// #3: with announcement on but no discovery methods, the discovery
// maps are emitted empty ({}), not omitted: the pointer fields must
// be non-nil even when the maps are empty.
func TestGetSystemStatusKeysAnnOnEmptyDiscovery(t *testing.T) {
	t.Parallel()

	svc := audit9Service(t, true, map[string]error{}, nil)
	keys, res := audit9StatusKeys(t, svc)
	for _, key := range []string{"discoveryEnabled", "discoveryErrors", "discoveryMethods", "discoveryStatus"} {
		if !slicesContains(keys, key) {
			t.Errorf("key %q missing with announcement on and empty discovery", key)
		}
	}
	if res["discoveryMethods"] != float64(0) {
		t.Errorf("discoveryMethods = %v, want 0", res["discoveryMethods"])
	}
	if status, ok := res["discoveryStatus"].(map[string]any); !ok || len(status) != 0 {
		t.Errorf("discoveryStatus = %v, want {}", res["discoveryStatus"])
	}
	if errs, ok := res["discoveryErrors"].(map[string]any); !ok || len(errs) != 0 {
		t.Errorf("discoveryErrors = %v, want {}", res["discoveryErrors"])
	}
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func slicesContains(s []string, v string) bool {
	for _, e := range s {
		if e == v {
			return true
		}
	}
	return false
}

// #5: getSystemDiscovery caches DeviceID strings: repeated polls
// return identical bytes and the cache holds one entry per device;
// a device added later is picked up on the next poll.
func TestGetSystemDiscoveryCache(t *testing.T) {
	t.Parallel()

	cache := make(map[protocol.DeviceID]discover.CacheEntry, 5)
	for i := 0; i < 5; i++ {
		cache[protocol.NewDeviceID([]byte(fmt.Sprintf("device-%d", i)))] = discover.CacheEntry{
			Addresses: []string{"tcp://127.0.0.1:22000"},
		}
	}
	svc := audit9Service(t, false, nil, cache)
	req := httptest.NewRequest("GET", "/rest/system/discovery", nil)

	call := func() []byte {
		rec := httptest.NewRecorder()
		svc.getSystemDiscovery(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d", rec.Code)
		}
		return rec.Body.Bytes()
	}

	first := call()
	second := call()
	if !bytes.Equal(first, second) {
		t.Fatalf("repeated polls differ:\n%s\n%s", first, second)
	}
	if got := len(svc.deviceIDStrs); got != 5 {
		t.Fatalf("cached strings = %d, want 5", got)
	}
	var res map[string]discover.CacheEntry
	if err := json.Unmarshal(first, &res); err != nil {
		t.Fatal(err)
	}
	if len(res) != 5 {
		t.Fatalf("discovery entries = %d, want 5", len(res))
	}

	// A sixth device appears: the next poll includes it and the cache grows.
	sixth := protocol.NewDeviceID([]byte("device-5"))
	cache[sixth] = discover.CacheEntry{Addresses: []string{"tcp://127.0.0.1:22001"}}
	third := call()
	if err := json.Unmarshal(third, &res); err != nil {
		t.Fatal(err)
	}
	if len(res) != 6 {
		t.Fatalf("discovery entries after adding a device = %d, want 6", len(res))
	}
	if got := len(svc.deviceIDStrs); got != 6 {
		t.Fatalf("cached strings = %d, want 6", got)
	}
}

// C1: getLang parses Accept-Language the same way as before the Cut +
// 64-entry cap change. Equal weights keep no defined order (the codes
// come from a map), so those cases are compared as sets.
func TestGetLangEquivalence(t *testing.T) {
	t.Parallel()

	var svc *service
	cases := []struct {
		header  string
		want    []string
		ordered bool
	}{
		{"", []string{""}, true},
		{"en-US", []string{"en-us"}, true},
		{"en-US,en;q=0.9,pt-BR;q=0.8,de;q=0.7", []string{"en-us", "en", "pt-br", "de"}, true},
		{"fr;q=0.5,de;q=0.9", []string{"de", "fr"}, true},
		{"en;q=abc,de;q=0.5", []string{"de"}, true},
		{"EN-US,PT-BR", []string{"en-us", "pt-br"}, false},
	}
	for _, tc := range cases {
		req := httptest.NewRequest("GET", "/rest/svc/lang", nil)
		req.Header.Set("Accept-Language", tc.header)
		rec := httptest.NewRecorder()
		svc.getLang(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%q: status %d", tc.header, rec.Code)
		}
		var got []string
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("%q: %v", tc.header, err)
		}
		if !tc.ordered {
			sort.Strings(got)
			sort.Strings(tc.want)
		}
		if !slicesEqual(got, tc.want) {
			t.Errorf("%q: got %v, want %v", tc.header, got, tc.want)
		}
	}
}

// C1: a pathological header with ~60k codes is capped at 64 entries.
func TestGetLangCap64(t *testing.T) {
	t.Parallel()

	var svc *service
	var sb strings.Builder
	for i := 0; i < 60000; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		fmt.Fprintf(&sb, "aa-%05d;q=0.5", i)
	}
	req := httptest.NewRequest("GET", "/rest/svc/lang", nil)
	req.Header.Set("Accept-Language", sb.String())
	rec := httptest.NewRecorder()
	svc.getLang(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	var got []string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 64 {
		t.Fatalf("got %d langs, want 64", len(got))
	}
}

func audit9ConfigMux() *httprouter.Router {
	mux := &configMuxBuilder{Router: httprouter.New(), id: protocol.LocalDeviceID, cfg: newMockedConfig()}
	mux.registerFolders("/rest/config/folders")
	mux.registerDevices("/rest/config/devices")
	mux.registerConfig("/rest/config")
	return mux.Router
}

func audit9DoPUT(t *testing.T, mux *httprouter.Router, path string, body []byte) (int, string) {
	t.Helper()
	req := httptest.NewRequest("PUT", path, bytes.NewReader(body))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func audit9NullsBody(n int) []byte {
	var sb strings.Builder
	sb.Grow(n * 5)
	sb.WriteString("[")
	for i := 0; i < n; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		sb.WriteString("null")
	}
	sb.WriteString("]")
	return []byte(sb.String())
}

// C3: the folders/devices PUTs reject over-cap lists before parsing
// them, with the same message as before, and admit exactly 10000.
func TestConfigListCap(t *testing.T) {
	t.Parallel()

	mux := audit9ConfigMux()
	cases := []struct {
		path       string
		body       []byte
		wantStatus int
		wantBody   string
	}{
		{"/rest/config/folders", audit9NullsBody(200000), http.StatusBadRequest, "too many folders (limit 10000)"},
		{"/rest/config/folders", audit9NullsBody(10001), http.StatusBadRequest, "too many folders (limit 10000)"},
		{"/rest/config/folders", audit9NullsBody(10000), http.StatusOK, ""},
		{"/rest/config/folders", []byte("[]"), http.StatusOK, ""},
		{"/rest/config/folders", []byte(`[{"id":"a[b,c]d"}]`), http.StatusOK, ""},
		{"/rest/config/devices", audit9NullsBody(200000), http.StatusBadRequest, "too many devices (limit 10000)"},
		{"/rest/config/devices", audit9NullsBody(10001), http.StatusBadRequest, "too many devices (limit 10000)"},
		{"/rest/config/devices", audit9NullsBody(10000), http.StatusOK, ""},
		{"/rest/config/devices", []byte("[]"), http.StatusOK, ""},
	}
	for _, tc := range cases {
		status, body := audit9DoPUT(t, mux, tc.path, tc.body)
		if status != tc.wantStatus {
			t.Errorf("%s (%d elements): status %d, want %d (body %q)", tc.path, len(tc.body), status, tc.wantStatus, body)
			continue
		}
		if tc.wantBody != "" && !strings.Contains(body, tc.wantBody) {
			t.Errorf("%s: body %q, want it to contain %q", tc.path, body, tc.wantBody)
		}
	}
}

// C3: adjustConfig counts folders, devices, remoteIgnoredDevices and
// per-folder devices before decoding, with early exit at 10001; small
// and well-formed bodies still work, and strings containing brackets
// or commas are not miscounted.
func TestAdjustConfigCap(t *testing.T) {
	t.Parallel()

	mux := audit9ConfigMux()
	nulls := func(n int) string { return string(audit9NullsBody(n)) }
	cases := []struct {
		name       string
		body       string
		wantStatus int
		wantBody   string
		notBody    string
	}{
		{"folders 200k nulls", `{"folders":` + nulls(200000) + `}`, http.StatusBadRequest, "too many folders or devices (limit 10000)", ""},
		{"devices 200k nulls", `{"devices":` + nulls(200000) + `}`, http.StatusBadRequest, "too many folders or devices (limit 10000)", ""},
		{"ignored devices 200k nulls", `{"remoteIgnoredDevices":` + nulls(200000) + `}`, http.StatusBadRequest, "too many folders or devices (limit 10000)", ""},
		{"nested devices 200k nulls", `{"folders":[{"id":"x","devices":` + nulls(200000) + `}]}`, http.StatusBadRequest, "too many devices in folder (limit 10000)", ""},
		// \u escapes in keys must be recognised: the decoded key is
		// what counts, so an escaped "folders" still trips the cap
		// and an escaped non-target never does.
		{"folders escaped key 200k nulls", `{"fold\u0065rs":` + nulls(200000) + `}`, http.StatusBadRequest, "too many folders or devices (limit 10000)", ""},
		{"folders fully escaped key 200k nulls", `{"\u0066olders":` + nulls(200000) + `}`, http.StatusBadRequest, "too many folders or devices (limit 10000)", ""},
		{"devices escaped key 200k nulls", `{"devic\u0065s":` + nulls(200000) + `}`, http.StatusBadRequest, "too many folders or devices (limit 10000)", ""},
		{"ignored devices escaped key 200k nulls", `{"remoteIgnoredDevic\u0065s":` + nulls(200000) + `}`, http.StatusBadRequest, "too many folders or devices (limit 10000)", ""},
		{"nested devices escaped key 200k nulls", `{"folders":[{"id":"x","devic\u0065s":` + nulls(200000) + `}]}`, http.StatusBadRequest, "too many devices in folder (limit 10000)", ""},
		{"folders escaped key valid", `{"fold\u0065rs":[{"id":"x","path":"/tmp/x","devices":[]}]}`, http.StatusOK, "", ""},
		{"escaped key that is not a target 200k nulls", `{"fold\u0065rsX":` + nulls(200000) + `}`, http.StatusOK, "", "too many"},
		{"escaped non-letter key 200k nulls", `{"fold\u002ers":` + nulls(200000) + `}`, http.StatusOK, "", "too many"},
		{"folders 10001 nulls", `{"folders":` + nulls(10001) + `}`, http.StatusBadRequest, "too many folders or devices (limit 10000)", ""},
		{"nested devices 10001 nulls", `{"folders":[{"id":"x","devices":` + nulls(10001) + `}]}`, http.StatusBadRequest, "too many devices in folder (limit 10000)", ""},
		// 10000 nulls pass the counter; ReadJSON rejects them (empty
		// folder ID), so nothing persists.
		{"folders 10000 nulls", `{"folders":` + nulls(10000) + `}`, http.StatusBadRequest, "folder has empty ID", "too many"},
		{"empty", `{}`, http.StatusOK, "", ""},
		{"folders not an array", `{"folders":"notarray"}`, http.StatusBadRequest, "", "too many"},
		{"malformed", `not json`, http.StatusBadRequest, "", "too many"},
		{"unknown key array", `{"x":[1,2]}`, http.StatusOK, "", ""},
		{"brackets in string", `{"folders":[{"id":"a[b,c]d","path":"/tmp/x","devices":[]}]}`, http.StatusOK, "", ""},
		{"commas in nested strings", `{"folders":[{"id":"x","path":"/tmp/x","devices":[` + strings.Repeat(`"a,b",`, 9999) + `"a,b"]}]}`, http.StatusBadRequest, "", "too many"},
		{"nested same-name key", `{"folders":[{"id":"x","path":"/tmp/x","versioning":{"type":"simple"}}],"devices":[]}`, http.StatusOK, "", ""},
		{"valid folder and device", `{"folders":[{"id":"x","path":"/tmp/x","devices":[]}],"devices":[]}`, http.StatusOK, "", ""},
	}
	for _, tc := range cases {
		status, body := audit9DoPUT(t, mux, "/rest/config", []byte(tc.body))
		if status != tc.wantStatus {
			t.Errorf("%s: status %d, want %d (body %q)", tc.name, status, tc.wantStatus, body)
			continue
		}
		if tc.wantBody != "" && !strings.Contains(body, tc.wantBody) {
			t.Errorf("%s: body %q, want it to contain %q", tc.name, body, tc.wantBody)
		}
		if tc.notBody != "" && strings.Contains(body, tc.notBody) {
			t.Errorf("%s: body %q, want it NOT to contain %q", tc.name, body, tc.notBody)
		}
	}
}
