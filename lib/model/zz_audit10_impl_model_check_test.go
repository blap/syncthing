// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package model

import (
	"context"
	"net"
	"testing"

	"github.com/syncthing/syncthing/lib/events"
	"github.com/syncthing/syncthing/lib/protocol"
)

func TestA10IndexHandlerDeviceStr(t *testing.T) {
	w, fcfg := a10WrapperWithDevices(t)
	m := setupModel(t, w)
	defer cleanupModel(m)
	runner, ok := m.folderRunners.Get("default")
	if !ok {
		t.Fatal("no folder runner for default")
	}
	fc := newFakeConnection(device1, m)
	h, err := newIndexHandler(fc, newDeviceDownloadState(), fcfg, m.sdb, runner, &clusterConfigDeviceInfo{}, events.NoopLogger)
	if err != nil {
		t.Fatal(err)
	}
	if h.deviceStr != device1.String() {
		t.Fatalf("deviceStr = %q, want %q", h.deviceStr, device1.String())
	}
	// receive must succeed and log with the cached string.
	if err := h.receive([]protocol.FileInfo{}, true, "IndexUpdate", 0, 0); err != nil {
		t.Fatal(err)
	}
}

func TestA10SendSummaryCachesDeviceStrings(t *testing.T) {
	w, _ := a10WrapperWithDevices(t)
	m := setupModel(t, w)
	defer cleanupModel(m)
	for _, dev := range a10Devices() {
		addFakeConn(m, dev, "default")
	}
	svc := &folderSummaryService{cfg: w, model: m, id: myID, evLogger: events.NoopLogger}
	svc.sendSummary(context.Background(), "default")
	for _, dev := range a10Devices() {
		if got := svc.deviceIDStrings[dev]; got != dev.String() {
			t.Fatalf("cached string for %v = %q, want %q", dev, got, dev.String())
		}
	}
}

func TestA10ClusterConfigWarmsDeviceIDStrings(t *testing.T) {
	w, _ := a10WrapperWithDevices(t)
	m := setupModel(t, w)
	defer cleanupModel(m)
	fc := addFakeConn(m, device1, "default")
	// ConnectionStats calls conn.RemoteAddr().String() for connected
	// devices; the fake connection mock returns a nil address unless
	// stubbed (real connections always have one).
	fc.RemoteAddrReturns(&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 22000})
	if got := m.deviceIDStrings[device1]; got != device1.String() {
		t.Fatalf("deviceIDStrings[device1] = %q, want %q", got, device1.String())
	}
	// ConnectionStats must key the connection by the cached string.
	stats := m.ConnectionStats()
	conns, ok := stats["connections"].(map[string]ConnectionStats)
	if !ok {
		t.Fatalf("connections is %T, want map[string]ConnectionStats", stats["connections"])
	}
	if _, ok := conns[device1.String()]; !ok {
		t.Fatalf("ConnectionStats has no entry for %q (keys: %v)", device1.String(), keysOf(conns))
	}
}

func TestA10ConnectionStatsColdFallback(t *testing.T) {
	// No ClusterConfig ever ran: the cold cache must fall back to
	// String() and still return the right keys.
	w, _ := a10WrapperWithDevices(t)
	m := newModel(t, w, myID, nil)
	stats := m.ConnectionStats()
	conns, ok := stats["connections"].(map[string]ConnectionStats)
	if !ok {
		t.Fatalf("connections is %T, want map[string]ConnectionStats", stats["connections"])
	}
	for _, dev := range a10Devices() {
		if _, ok := conns[dev.String()]; !ok {
			t.Fatalf("ConnectionStats has no entry for %q", dev.String())
		}
	}
}

func keysOf(m map[string]ConnectionStats) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

func BenchmarkA10DeviceIDString(b *testing.B) {
	var sink string
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sink = device1.String()
	}
	_ = sink
}

func BenchmarkA10DeviceIDStringCached(b *testing.B) {
	m := map[protocol.DeviceID]string{device1: device1.String()}
	var sink string
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sink = m[device1]
	}
	_ = sink
}

// Replica of sendSummary's per-device loop with a fresh String() per
// device (the pre-fix code path), to isolate the in-context cost.
func BenchmarkA10SendSummaryLoopFresh(b *testing.B) {
	w, _ := a10WrapperWithDevices(b)
	m := setupModel(b, w)
	defer cleanupModel(m)
	for _, dev := range a10Devices() {
		addFakeConn(m, dev, "default")
	}
	devs := a10Devices()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, dev := range devs {
			comp, err := m.Completion(dev, "default")
			if err != nil {
				b.Fatal(err)
			}
			ev := comp.Map()
			ev["folder"] = "default"
			ev["device"] = dev.String()
			_ = ev
		}
	}
}

// Same loop, but with the string cached in a map (the post-fix code path).
func BenchmarkA10SendSummaryLoopCached(b *testing.B) {
	w, _ := a10WrapperWithDevices(b)
	m := setupModel(b, w)
	defer cleanupModel(m)
	for _, dev := range a10Devices() {
		addFakeConn(m, dev, "default")
	}
	devs := a10Devices()
	cache := make(map[protocol.DeviceID]string, len(devs))
	for _, dev := range devs {
		cache[dev] = dev.String()
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, dev := range devs {
			comp, err := m.Completion(dev, "default")
			if err != nil {
				b.Fatal(err)
			}
			ev := comp.Map()
			ev["folder"] = "default"
			ev["device"] = cache[dev]
			_ = ev
		}
	}
}
