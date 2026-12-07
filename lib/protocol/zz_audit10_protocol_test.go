// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package protocol

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

// Audit 10 (#9, #10): equivalence tests and benchmarks for the
// LogAttr / slashify / deslashify optimizations. The reference
// implementations below are verbatim copies of the pre-audit-10
// production code; the tests prove the optimized bodies produce
// byte-identical results (including identical panics/errors on
// degenerate inputs).

var (
	a10LogAttrSink slog.Attr
	a10StringSink  string
)

// Reference copies of the pre-optimization production code.

func a10LogAttrReference(f *FileInfo) slog.Attr {
	attrs := []any{slog.String("name", f.Name)}
	var kind string
	switch f.Type {
	case FileInfoTypeFile:
		kind = "file"
		if !f.Deleted {
			attrs = append(
				attrs,
				slog.Any("modified", f.ModTime()),
				slog.String("permissions", fmt.Sprintf("0%03o", f.Permissions)),
				slog.Int64("size", f.Size),
				slog.Int("blocksize", f.BlockSize()),
			)
		}
	case FileInfoTypeDirectory:
		kind = "dir"
		attrs = append(attrs, slog.String("permissions", fmt.Sprintf("0%03o", f.Permissions)))
	case FileInfoTypeSymlink:
		kind = "symlink"
		attrs = append(attrs, slog.String("target", string(f.SymlinkTarget)))
	}
	return slog.Group(kind, attrs...)
}

func a10SlashifyReference(s string) string {
	comps := make([]string, 0, len(s)/maxPathComponent+3)
	comps = append(comps, s[:1]+encryptedDirExtension)
	s = s[1:]
	comps = append(comps, s[:2])
	s = s[2:]

	for len(s) > maxPathComponent {
		comps = append(comps, s[:maxPathComponent])
		s = s[maxPathComponent:]
	}
	if len(s) > 0 {
		comps = append(comps, s)
	}
	return strings.Join(comps, "/")
}

func a10DeslashifyReference(s string) (string, error) {
	if s == "" || !strings.HasPrefix(s[1:], encryptedDirExtension) {
		return "", fmt.Errorf("invalid encrypted path: %q", s)
	}
	s = s[:1] + s[1+len(encryptedDirExtension):]
	return strings.ReplaceAll(s, "/", ""), nil
}

// renderLogAttr renders a LogAttr result deterministically (no time)
// so the reference and the production implementation can be compared
// byte for byte.
func renderLogAttr(a slog.Attr) string {
	var buf bytes.Buffer
	h := slog.NewTextHandler(&buf, &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, attr slog.Attr) slog.Attr {
			if attr.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return attr
		},
	})
	slog.New(h).Info("msg", a)
	return buf.String()
}

func TestAudit10LogAttrEquivalence(t *testing.T) {
	cases := []FileInfo{
		{Name: "dir/sub/file.dat", Type: FileInfoTypeFile, Permissions: 0o644, Size: 123456, ModifiedS: 1700000000, ModifiedNs: 123456789, RawBlockSize: 131072},
		{Name: "dir/gone.dat", Type: FileInfoTypeFile, Permissions: 0o644, Deleted: true, ModifiedS: 1700000000},
		{Name: "dir/sub", Type: FileInfoTypeDirectory, Permissions: 0o755, ModifiedS: 1700000000},
		{Name: "link", Type: FileInfoTypeSymlink, SymlinkTarget: []byte("dir/sub/file.dat"), ModifiedS: 1700000000},
		{Name: "suid", Type: FileInfoTypeFile, Permissions: 0o4755, Size: 1, ModifiedS: 1700000000, RawBlockSize: 131072},
		{Name: "sticky", Type: FileInfoTypeDirectory, Permissions: 0o1777, ModifiedS: 1700000000},
	}
	for i := range cases {
		f := &cases[i]
		if got, want := renderLogAttr(f.LogAttr()), renderLogAttr(a10LogAttrReference(f)); got != want {
			t.Errorf("case %d (%q):\n got %q\nwant %q", i, f.Name, got, want)
		}
	}
}

func TestAudit10LogAttrPermissions(t *testing.T) {
	// All permission values the audit required, incl. setuid/setgid/
	// sticky, plus the largest possible uint32 octal value, which
	// must not be truncated by the manual formatting.
	perms := []uint32{
		0, 0o1, 0o7, 0o77, 0o644, 0o755, 0o777,
		0o4755,        // setuid
		0o2755,        // setgid
		0o1777,        // sticky
		0o7777,        // setuid+setgid+sticky
		0o37777777777, // max uint32
	}
	for _, perm := range perms {
		f := &FileInfo{Name: "f", Type: FileInfoTypeFile, Permissions: perm, ModifiedS: 1700000000, RawBlockSize: 131072}
		if got, want := renderLogAttr(f.LogAttr()), renderLogAttr(a10LogAttrReference(f)); got != want {
			t.Errorf("perm %#o:\n got %q\nwant %q", perm, got, want)
		}
		// Also as a directory, which takes the second formatting site.
		f.Type = FileInfoTypeDirectory
		if got, want := renderLogAttr(f.LogAttr()), renderLogAttr(a10LogAttrReference(f)); got != want {
			t.Errorf("dir perm %#o:\n got %q\nwant %q", perm, got, want)
		}
	}
}

func a10Base32Name(n int) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"
	return strings.Repeat(alphabet, n/len(alphabet)+1)[:n]
}

func TestAudit10SlashifyEquivalence(t *testing.T) {
	for _, n := range []int{3, 77, 200, 201, 650} {
		name := a10Base32Name(n)
		if got, want := slashify(name), a10SlashifyReference(name); got != want {
			t.Errorf("slashify len %d:\n got %q\nwant %q", n, got, want)
		}
		// Round-trip: deslashify(slashify(n)) == n, for both the new
		// and the reference deslashify.
		slashed := slashify(name)
		if got, err := deslashify(slashed); err != nil || got != name {
			t.Errorf("deslashify(slashify) len %d: got %q, err %v", n, got, err)
		}
		if got, err := a10DeslashifyReference(slashed); err != nil || got != name {
			t.Errorf("reference deslashify(slashify) len %d: got %q, err %v", n, got, err)
		}
	}
}

func callSlashify(fn func(string) string, s string) (out string, panicked bool) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
		}
	}()
	out = fn(s)
	return out, false
}

func callDeslashify(fn func(string) (string, error), s string) (out string, errStr string, panicked bool) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
		}
	}()
	out, err := fn(s)
	if err != nil {
		errStr = err.Error()
	}
	return out, errStr, false
}

func TestAudit10SlashifyDegenerate(t *testing.T) {
	// Degenerate inputs: both implementations must panic (slashify)
	// or fail (deslashify) in exactly the same cases. The panic is
	// unreachable from real base32 output, which is always >= 3 chars.
	for _, s := range []string{"", "A", "AB"} {
		_, newPanicked := callSlashify(slashify, s)
		_, oldPanicked := callSlashify(a10SlashifyReference, s)
		if newPanicked != oldPanicked {
			t.Errorf("slashify(%q): new panicked=%v, reference panicked=%v", s, newPanicked, oldPanicked)
		}
	}
	for _, s := range []string{"", "A", "AB", "ABC", "A.syncthing-enc", "X.syncthing-enc/AB", "A.other/BC"} {
		newOut, newErr, newPanicked := callDeslashify(deslashify, s)
		oldOut, oldErr, oldPanicked := callDeslashify(a10DeslashifyReference, s)
		if newPanicked != oldPanicked || newOut != oldOut || newErr != oldErr {
			t.Errorf("deslashify(%q): new (%q, %q, panicked=%v), reference (%q, %q, panicked=%v)",
				s, newOut, newErr, newPanicked, oldOut, oldErr, oldPanicked)
		}
	}
}

// Benchmark fixtures (package level, data-dependent loop index).

var a10LogAttrFiles = []FileInfo{
	{Name: "dir/sub/file.dat", Type: FileInfoTypeFile, Permissions: 0o644, Size: 123456, ModifiedS: 1700000000, ModifiedNs: 123456789, RawBlockSize: 131072},
	{Name: "other/longer-name-here.bin", Type: FileInfoTypeFile, Permissions: 0o755, Size: 987654321, ModifiedS: 1700000001, ModifiedNs: 987654321, RawBlockSize: 262144},
	{Name: "a.dat", Type: FileInfoTypeFile, Permissions: 0o600, Size: 42, ModifiedS: 1700000002, RawBlockSize: 131072},
	{Name: "x/y/z.dat", Type: FileInfoTypeFile, Permissions: 0o4755, Size: 1 << 20, ModifiedS: 1700000003, ModifiedNs: 1, RawBlockSize: 131072},
}

var a10LogAttrDirs = []FileInfo{
	{Name: "dir/sub", Type: FileInfoTypeDirectory, Permissions: 0o755, ModifiedS: 1700000000},
	{Name: "other", Type: FileInfoTypeDirectory, Permissions: 0o1777, ModifiedS: 1700000001},
	{Name: "d", Type: FileInfoTypeDirectory, Permissions: 0o700, ModifiedS: 1700000002},
	{Name: "deep/nested/dir", Type: FileInfoTypeDirectory, Permissions: 0o2755, ModifiedS: 1700000003},
}

var a10SlashifyNames = []string{
	a10Base32Name(77),
	a10Base32Name(77),
	a10Base32Name(77),
	a10Base32Name(77),
}

var a10SlashifyLongNames = []string{
	a10Base32Name(650),
	a10Base32Name(650),
	a10Base32Name(650),
	a10Base32Name(650),
}

var a10DeslashifyNames = []string{
	slashify(a10Base32Name(77)),
	slashify(a10Base32Name(77)),
	slashify(a10Base32Name(77)),
	slashify(a10Base32Name(77)),
}

var a10LogAttrDeleted = []FileInfo{
	{Name: "dir/gone.dat", Type: FileInfoTypeFile, Permissions: 0o644, Deleted: true, ModifiedS: 1700000000},
	{Name: "other/gone.bin", Type: FileInfoTypeFile, Permissions: 0o755, Deleted: true, ModifiedS: 1700000001},
	{Name: "gone.dat", Type: FileInfoTypeFile, Permissions: 0o600, Deleted: true, ModifiedS: 1700000002},
	{Name: "x/gone.dat", Type: FileInfoTypeFile, Permissions: 0o4755, Deleted: true, ModifiedS: 1700000003},
}

func BenchmarkAudit10LogAttrFile(b *testing.B) {
	for i := 0; i < b.N; i++ {
		a10LogAttrSink = a10LogAttrFiles[i&3].LogAttr()
	}
}

func BenchmarkAudit10LogAttrDeleted(b *testing.B) {
	for i := 0; i < b.N; i++ {
		a10LogAttrSink = a10LogAttrDeleted[i&3].LogAttr()
	}
}

func BenchmarkAudit10LogAttrDir(b *testing.B) {
	for i := 0; i < b.N; i++ {
		a10LogAttrSink = a10LogAttrDirs[i&3].LogAttr()
	}
}

func BenchmarkAudit10Slashify(b *testing.B) {
	for i := 0; i < b.N; i++ {
		a10StringSink = slashify(a10SlashifyNames[i&3])
	}
}

func BenchmarkAudit10SlashifyLong(b *testing.B) {
	for i := 0; i < b.N; i++ {
		a10StringSink = slashify(a10SlashifyLongNames[i&3])
	}
}

func BenchmarkAudit10Deslashify(b *testing.B) {
	for i := 0; i < b.N; i++ {
		r, _ := deslashify(a10DeslashifyNames[i&3])
		a10StringSink = r
	}
}
