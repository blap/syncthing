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

	"github.com/syncthing/syncthing/lib/config"
	"github.com/syncthing/syncthing/lib/events"
	"github.com/syncthing/syncthing/lib/protocol"
)

var (
	a10Device3 = protocol.NewDeviceID([]byte("a10-device3"))
	a10Device4 = protocol.NewDeviceID([]byte("a10-device4"))
	a10Device5 = protocol.NewDeviceID([]byte("a10-device5"))
)

func a10Devices() []protocol.DeviceID {
	// Built lazily: device1/device2 are set in testutils_test.go's init(),
	// which runs after package-level variable initialization.
	return []protocol.DeviceID{device1, device2, a10Device3, a10Device4, a10Device5}
}

// a10WrapperWithDevices returns a config wrapper with the 5 test devices
// and the default folder shared with all of them.
func a10WrapperWithDevices(t testing.TB) (config.Wrapper, config.FolderConfiguration) {
	t.Helper()
	cfg := defaultCfgWrapper.RawCopy()
	w, cancel := newConfigWrapper(cfg)
	t.Cleanup(cancel)
	fcfg := newFolderConfig()
	fcfg.Devices = nil
	for _, dev := range a10Devices() {
		fcfg.Devices = append(fcfg.Devices, config.FolderDeviceConfiguration{DeviceID: dev})
	}
	waiter, _ := w.Modify(func(cfg *config.Configuration) {
		for _, dev := range a10Devices() {
			cfg.SetDevice(newDeviceConfiguration(cfg.Defaults.Device, dev, dev.String()[:8]))
		}
		cfg.SetFolder(fcfg)
	})
	waiter.Wait()
	return w, fcfg
}

// Audit 10 #6 (global): ConnectionStats calls device.String() once per
// device per poll. With 5 remote devices connected (so ClusterConfig has
// warmed the cache in the fixed code), the String() part is 5x 320 B/5
// allocs on top of cfg.Devices().
func BenchmarkA10ConnectionStats(b *testing.B) {
	w, _ := a10WrapperWithDevices(b)
	m := setupModel(b, w)
	defer cleanupModel(m)
	for _, dev := range a10Devices() {
		fc := addFakeConn(m, dev, "default")
		// ConnectionStats calls conn.RemoteAddr().String() for
		// connected devices; the fake connection mock returns a nil
		// address unless stubbed (real connections always have one).
		fc.RemoteAddrReturns(&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 22000})
	}
	var sink map[string]any
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sink = m.ConnectionStats()
	}
	_ = sink
}

// Audit 10 #3 (global): sendSummary calls DeviceID.String() once per
// (folder, remote device) per summary tick.
func BenchmarkA10SendSummary(b *testing.B) {
	w, _ := a10WrapperWithDevices(b)
	m := setupModel(b, w)
	defer cleanupModel(m)
	for _, dev := range a10Devices() {
		addFakeConn(m, dev, "default")
	}
	svc := &folderSummaryService{cfg: w, model: m, id: myID, evLogger: events.NoopLogger}
	ctx := context.Background()
	svc.sendSummary(ctx, "default") // warm gauges (and, after the fix, the cache)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		svc.sendSummary(ctx, "default")
	}
}

// Audit 10 #7 (global): indexHandler.receive calls deviceID.String() once
// per received Index batch (here an empty batch, isolating the event-log
// tail of receive).
func BenchmarkA10IndexHandlerReceive(b *testing.B) {
	w, fcfg := a10WrapperWithDevices(b)
	m := setupModel(b, w)
	defer cleanupModel(m)
	runner, ok := m.folderRunners.Get("default")
	if !ok {
		b.Fatal("no folder runner for default")
	}
	fc := newFakeConnection(device1, m)
	h, err := newIndexHandler(fc, newDeviceDownloadState(), fcfg, m.sdb, runner, &clusterConfigDeviceInfo{}, events.NoopLogger)
	if err != nil {
		b.Fatal(err)
	}
	fs := []protocol.FileInfo{}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := h.receive(fs, true, "IndexUpdate", 0, 0); err != nil {
			b.Fatal(err)
		}
	}
}
