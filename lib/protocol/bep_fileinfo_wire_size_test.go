// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package protocol

import (
	"bytes"
	"encoding/binary"
	"math/rand"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/syncthing/syncthing/internal/gen/bep"
)

// wireSizeSink keeps benchmark results from being optimized away.
var wireSizeSink int

func TestFileInfoWireSize(t *testing.T) {
	cases := map[string]FileInfo{
		"empty": {},
		"file": {
			Name:         "foo/bar.txt",
			Size:         12345,
			ModifiedS:    1700000000,
			ModifiedNs:   123456789,
			ModifiedBy:   42,
			Version:      Vector{Counters: []Counter{{ID: 1, Value: 2}}},
			Sequence:     7,
			Permissions:  0o644,
			RawBlockSize: 128 << 10,
			Type:         FileInfoTypeFile,
			Blocks: []BlockInfo{
				{Hash: make([]byte, 32), Offset: 0, Size: 128 << 10},
				{Hash: make([]byte, 32), Offset: 128 << 10, Size: 12345},
			},
			BlocksHash: make([]byte, 32),
		},
		"zero valued fields are omitted": {
			Name:        "x",
			Version:     Vector{Counters: []Counter{{ID: 0, Value: 0}}},
			Blocks:      []BlockInfo{{}},
			Permissions: 0,
		},
		"negative int32 fields use ten byte varints": {
			Name:       "x",
			ModifiedNs: -1,
		},
		"directory": {
			Name:        "somedir",
			Type:        FileInfoTypeDirectory,
			Permissions: 0o755,
			Version:     Vector{Counters: []Counter{{ID: 123456789, Value: 987654321}}},
		},
		"symlink": {
			Name:          "link",
			Type:          FileInfoTypeSymlink,
			SymlinkTarget: []byte("target/path"),
		},
		"deleted": {
			Name:    "gone.txt",
			Deleted: true,
			Version: Vector{Counters: []Counter{{ID: 5, Value: 9}}},
		},
		"invalid and ignored": {
			Name:       "bad",
			LocalFlags: FlagLocalUnsupported | FlagLocalIgnored,
		},
		"no permissions": {
			Name:          "noperm",
			NoPermissions: true,
		},
		"encrypted": {
			Name:      "secret",
			Encrypted: make([]byte, 48),
			Blocks: []BlockInfo{
				{Hash: make([]byte, 48), Offset: 0, Size: 128 << 10},
			},
			PreviousBlocksHash: make([]byte, 32),
		},
		"full platform data": {
			Name: "withmeta",
			Platform: PlatformData{
				Unix:    &UnixData{OwnerName: "alice", GroupName: "staff", UID: 501, GID: 20},
				Windows: &bep.WindowsData{OwnerName: `DOMAIN\bob`, OwnerIsGroup: true},
				Linux:   &XattrData{Xattrs: []Xattr{{Name: "user.foo", Value: []byte("bar")}, {Name: "user.empty"}}},
				Darwin:  &XattrData{},
				FreeBSD: &XattrData{Xattrs: []Xattr{{Name: "a", Value: []byte{0, 1, 2}}}},
			},
		},
		"empty platform data": {
			Name:     "noplatform",
			Platform: PlatformData{},
		},
		"many blocks": func() FileInfo {
			f := FileInfo{Name: "big.bin", Size: 1 << 30, RawBlockSize: 128 << 10}
			for i := 0; i < 8192; i++ {
				f.Blocks = append(f.Blocks, BlockInfo{Hash: make([]byte, 32), Offset: int64(i) * (128 << 10), Size: 128 << 10})
			}
			return f
		}(),
	}

	for name, f := range cases {
		t.Run(name, func(t *testing.T) {
			checkWireSize(t, f)
		})
	}
}

func TestFileInfoWireSizeRandom(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 500; i++ {
		checkWireSize(t, randomFileInfo(rng))
	}

	// The inline Index/IndexUpdate size in writeMessage must equal
	// proto.Size exactly: an undersize would panic in MarshalTo, an
	// oversize would corrupt the length prefix. Verify through the real
	// send path: the message length prefix must equal proto.Size and
	// the frame must hold exactly that many message bytes.
	checkWire := func(t *testing.T, wire proto.Message, roundTrip bool) {
		t.Helper()
		buf := new(bytes.Buffer)
		c := &rawConnection{
			cr:          &countingReader{Reader: buf},
			cw:          &countingWriter{Writer: buf},
			compression: CompressionNever,
		}
		if err := c.writeMessage(wire); err != nil {
			t.Fatal(err)
		}
		bs := buf.Bytes()
		hdrSize := int(binary.BigEndian.Uint16(bs))
		msgLen := int(binary.BigEndian.Uint32(bs[2+hdrSize:]))
		if want := proto.Size(wire); msgLen != want {
			t.Fatalf("inline size = %d, proto.Size = %d\n%+v", msgLen, want, wire)
		}
		if got := len(bs); got != 2+hdrSize+4+msgLen {
			t.Fatalf("frame length = %d, want %d (2 + %d header + 4 + %d message)", got, 2+hdrSize+4+msgLen, hdrSize, msgLen)
		}
		if roundTrip {
			got, err := c.readMessage(make([]byte, 4))
			if err != nil {
				t.Fatal(err)
			}
			if !proto.Equal(got, wire) {
				t.Fatalf("round-tripped message differs:\n got %+v\nwant %+v", got, wire)
			}
		}
	}
	// Round-trip only when the receive-side inline validation accepts
	// the index (block hashes must be 32 or 48 bytes).
	hashesValid := func(files []FileInfo) bool {
		for _, f := range files {
			for _, b := range f.Blocks {
				if l := len(b.Hash); l != 32 && l != 48 {
					return false
				}
			}
		}
		return true
	}
	for i := 0; i < 100; i++ {
		idx := &Index{
			Folder:       []string{"", "default"}[rng.Intn(2)],
			LastSequence: int64([]int{0, 1, 100, 1 << 40}[rng.Intn(4)]),
		}
		for j := 0; j < rng.Intn(5); j++ {
			idx.Files = append(idx.Files, randomFileInfo(rng))
		}
		if i%10 == 0 {
			big := FileInfo{Name: "big.bin", Size: 500 * (128 << 10), RawBlockSize: 128 << 10}
			for k := 0; k < 500; k++ {
				big.Blocks = append(big.Blocks, BlockInfo{Hash: make([]byte, 32), Offset: int64(k) * (128 << 10), Size: 128 << 10})
			}
			idx.Files = append(idx.Files, big)
		}
		checkWire(t, idx.toWire(), hashesValid(idx.Files))
	}
	// Same check for IndexUpdate, which shares the inline size loop in
	// writeMessage and adds PrevSequence (field 4, omitted when zero).
	for i := 0; i < 100; i++ {
		idxUp := &IndexUpdate{
			Folder:       []string{"", "default"}[rng.Intn(2)],
			LastSequence: int64([]int{0, 1, 100, 1 << 40}[rng.Intn(4)]),
			PrevSequence: int64([]int{0, 0, 1, 999, 1 << 40}[rng.Intn(5)]),
		}
		for j := 0; j < rng.Intn(5); j++ {
			idxUp.Files = append(idxUp.Files, randomFileInfo(rng))
		}
		if i%10 == 0 {
			big := FileInfo{Name: "big.bin", Size: 500 * (128 << 10), RawBlockSize: 128 << 10}
			for k := 0; k < 500; k++ {
				big.Blocks = append(big.Blocks, BlockInfo{Hash: make([]byte, 32), Offset: int64(k) * (128 << 10), Size: 128 << 10})
			}
			idxUp.Files = append(idxUp.Files, big)
		}
		checkWire(t, idxUp.toWire(), hashesValid(idxUp.Files))
	}
	// Deterministic fixtures covering shapes the random loop may miss,
	// for both message types.
	fixtureFiles := func(nFiles, nBlocks int) []FileInfo {
		files := make([]FileInfo, 0, nFiles)
		for i := 0; i < nFiles; i++ {
			f := FileInfo{Name: "file.bin", Size: int64(nBlocks) * (128 << 10), RawBlockSize: 128 << 10, Type: FileInfoTypeFile}
			for k := 0; k < nBlocks; k++ {
				f.Blocks = append(f.Blocks, BlockInfo{Hash: make([]byte, 32), Offset: int64(k) * (128 << 10), Size: 128 << 10})
			}
			files = append(files, f)
		}
		return files
	}
	for _, tc := range []struct {
		name    string
		files   []FileInfo
		prevSeq int64
	}{
		{"100 files x 500 blocks", fixtureFiles(100, 500), 999},
		{"1 file x 500 blocks", fixtureFiles(1, 500), 0},
		{"1 file x 1 block", fixtureFiles(1, 1), 42},
		{"0 files", nil, 0},
		{"3 files x 0 blocks", fixtureFiles(3, 0), 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkWire(t, (&Index{Folder: "default", LastSequence: 1000, Files: tc.files}).toWire(), true)
			checkWire(t, (&IndexUpdate{Folder: "default", LastSequence: 1000, PrevSequence: tc.prevSeq, Files: tc.files}).toWire(), true)
		})
	}
}

func checkWireSize(t *testing.T, f FileInfo) {
	t.Helper()
	want := proto.Size(f.ToWire(false))
	if got := f.WireSize(); got != want {
		t.Fatalf("WireSize() = %d, proto.Size(ToWire(false)) = %d\n%+v", got, want, f)
	}
	bs, err := proto.Marshal(f.ToWire(false))
	if err != nil {
		t.Fatal(err)
	}
	if got := f.WireSize(); got != len(bs) {
		t.Fatalf("WireSize() = %d, len(proto.Marshal(ToWire(false))) = %d", got, len(bs))
	}
}

func randomFileInfo(rng *rand.Rand) FileInfo {
	pick := func(options ...int) int {
		return options[rng.Intn(len(options))]
	}
	randBytes := func(n int) []byte {
		if n == 0 {
			return nil
		}
		b := make([]byte, n)
		_, _ = rng.Read(b)
		return b
	}
	f := FileInfo{
		Name:               []string{"", "a", "dir/file with spaces.txt", "ünïcode/fïle"}[rng.Intn(4)],
		Size:               int64(pick(0, 1, 12345, 1<<30)),
		ModifiedS:          int64(pick(0, 1, 1700000000)),
		ModifiedNs:         int32(pick(0, 1, 999999999, -1)),
		ModifiedBy:         ShortID(pick(0, 1, 42)),
		Sequence:           int64(pick(0, 1, 100)),
		Permissions:        uint32(pick(0, 0o644, 0o755, 0o777)),
		RawBlockSize:       int32(pick(0, 128<<10, 256<<10)),
		Type:               FileInfoType(pick(0, 1, 4)),
		Deleted:            rng.Intn(2) == 0,
		NoPermissions:      rng.Intn(2) == 0,
		SymlinkTarget:      randBytes(pick(0, 0, 5)),
		BlocksHash:         randBytes(pick(0, 0, 32)),
		PreviousBlocksHash: randBytes(pick(0, 0, 32)),
		Encrypted:          randBytes(pick(0, 0, 48)),
	}
	if rng.Intn(2) == 0 {
		f.LocalFlags = FlagLocal(rng.Intn(1 << 7))
	}
	for i := 0; i < rng.Intn(4); i++ {
		f.Version.Counters = append(f.Version.Counters, Counter{
			ID:    ShortID(pick(0, 1, 123456789)),
			Value: uint64(pick(0, 1, 1000000)),
		})
	}
	for i := 0; i < rng.Intn(9); i++ {
		f.Blocks = append(f.Blocks, BlockInfo{
			Hash:   randBytes(pick(0, 0, 32, 48)),
			Offset: int64(pick(0, 1, 1<<20)),
			Size:   pick(0, 1, 128<<10),
		})
	}
	if rng.Intn(2) == 0 {
		f.Platform.Unix = &UnixData{
			OwnerName: []string{"", "alice"}[rng.Intn(2)],
			GroupName: []string{"", "staff"}[rng.Intn(2)],
			UID:       pick(0, 1, 501, -1),
			GID:       pick(0, 1, 20, -1),
		}
	}
	if rng.Intn(2) == 0 {
		f.Platform.Windows = &bep.WindowsData{
			OwnerName:    []string{"", "bob"}[rng.Intn(2)],
			OwnerIsGroup: rng.Intn(2) == 0,
		}
	}
	if rng.Intn(2) == 0 {
		x := &XattrData{}
		for i := 0; i < rng.Intn(3); i++ {
			x.Xattrs = append(x.Xattrs, Xattr{Name: []string{"", "user.x"}[rng.Intn(2)], Value: randBytes(pick(0, 0, 4))})
		}
		f.Platform.Linux = x
	}
	if rng.Intn(2) == 0 {
		x := &XattrData{}
		for i := 0; i < rng.Intn(3); i++ {
			x.Xattrs = append(x.Xattrs, Xattr{Name: "com.apple.x", Value: randBytes(pick(0, 0, 4))})
		}
		f.Platform.Darwin = x
	}
	return f
}

func benchmarkFileInfo() FileInfo {
	f := FileInfo{
		Name:         "some/large/file.bin",
		Size:         1 << 30,
		ModifiedS:    1700000000,
		ModifiedNs:   123456789,
		Version:      Vector{Counters: []Counter{{ID: 12345, Value: 6789}, {ID: 98765, Value: 4321}}},
		Sequence:     42,
		Permissions:  0o644,
		RawBlockSize: 128 << 10,
		Platform: PlatformData{
			Unix:  &UnixData{OwnerName: "alice", GroupName: "staff", UID: 501, GID: 20},
			Linux: &XattrData{Xattrs: []Xattr{{Name: "user.foo", Value: []byte("bar")}}},
		},
	}
	for i := 0; i < 8192; i++ {
		f.Blocks = append(f.Blocks, BlockInfo{Hash: make([]byte, 32), Offset: int64(i) * (128 << 10), Size: 128 << 10})
	}
	return f
}

func BenchmarkFileInfoWireSize(b *testing.B) {
	f := benchmarkFileInfo()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		wireSizeSink = f.WireSize()
	}
}

func BenchmarkFileInfoWireSizeViaToWire(b *testing.B) {
	f := benchmarkFileInfo()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		wireSizeSink = proto.Size(f.ToWire(false))
	}
}
