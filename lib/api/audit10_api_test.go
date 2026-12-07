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
	"log/slog"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/syncthing/syncthing/internal/slogutil"
	"github.com/syncthing/syncthing/lib/protocol"
)

// Audit 10, #8: jsonFileInfo.MarshalJSON escapes the file name inline
// instead of going through json.Marshal. The manual escape must stay
// byte-identical to encoding/json with SetEscapeHTML (the default for
// json.Marshal): <>& as \u003c/\u003e/\u0026, \n \r \t as-is, other
// controls as \u00xx, U+2028/29 as \u2028/\u2029, and each invalid
// UTF-8 byte as \ufffd (one per byte, via utf8.DecodeRuneInString).
// These are the 14 tricky names from audit 10 (audit 9's list), plus
// the 8 whole-function cases below; TestJsonFileInfoGolden covers the
// remaining field-level traps (Modified outside [0, 9999], permissions
// rendering, platform literal).

func audit10FileInfo(name string) protocol.FileInfo {
	return protocol.FileInfo{
		Name:         name,
		Type:         protocol.FileInfoTypeFile,
		Size:         131072,
		ModifiedS:    time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).Unix(),
		ModifiedBy:   12345,
		Version:      protocol.Vector{Counters: []protocol.Counter{{ID: 12345, Value: 3}}},
		Sequence:     42,
		Blocks:       []protocol.BlockInfo{{Hash: make([]byte, 32), Size: 131072}},
		BlocksHash:   make([]byte, 32),
		Permissions:  0o644,
		RawBlockSize: 131072,
	}
}

func audit10CompareMarshalJSON(t *testing.T, fi protocol.FileInfo) {
	t.Helper()
	// The manual escaper replaces each invalid UTF-8 byte with \ufffd,
	// like encoding/json did through Go 1.26. Go 1.27's encoding/json
	// passes invalid bytes through raw, so the reference must be built
	// from the sanitized name for the comparison to be
	// toolchain-independent; for valid names this changes nothing.
	// Note the second step: json.Marshal never escapes a U+FFFD rune,
	// it writes it raw, while the manual escaper writes the six-byte
	// escape \ufffd — so the reference's literal U+FFFD bytes (which
	// can only come from the sanitized name here) are rewritten to
	// the escape form. Exact for these fixtures: no other field
	// contains U+FFFD.
	ref := fi
	invalid := !utf8.ValidString(fi.Name)
	if invalid {
		ref.Name = audit10SanitizeName(fi.Name)
	}
	wantStruct := fileIntfJSONMap(ref)
	wantStruct.NumBlocks = len(fi.Blocks)
	want, wantErr := json.Marshal(wantStruct)
	if invalid {
		want = bytes.ReplaceAll(want, []byte("\uFFFD"), []byte(`\ufffd`))
	}
	got, gotErr := json.Marshal(jsonFileInfo(fi))
	if wantErr != nil || gotErr != nil {
		t.Fatalf("unexpected error: old=%v new=%v", wantErr, gotErr)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("JSON differs:\n got: %s\nwant: %s", got, want)
	}
}

// audit10SanitizeName replaces each invalid UTF-8 byte with U+FFFD,
// mirroring the manual escaper in jsonFileInfo.MarshalJSON (and
// encoding/json through Go 1.26).
func audit10SanitizeName(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			b.WriteString("\ufffd")
			i++
			continue
		}
		b.WriteString(s[i : i+size])
		i += size
	}
	return b.String()
}

func TestAudit10MarshalJSONNameEquivalence(t *testing.T) {
	names := []string{
		`a<b>&"q".txt`,         // HTML <>& and quote
		"a\x00b\x01c\x1fd.txt", // control characters
		"a\nb\rc\td.txt",       // \n \r \t
		`a\b\\c.txt`,           // backslash
		"a\x7fb.txt",           // DEL (must NOT be escaped)
		"emoji-\U0001F600-file.txt",
		"İ.txt",                // multi-byte rune
		"a\u2028b\u2029c.txt",  // U+2028 U+2029
		"invalid-\xff\xfe.txt", // invalid UTF-8 bytes
		"truncated-\xc3",       // truncated UTF-8 sequence
		"lone-\x80\xbf.txt",    // stray continuation bytes
		"naïve/naÏve.txt",
		"",      // empty name
		"ſ.txt", // long s, multi-byte
	}
	for _, name := range names {
		t.Run(strconv.Quote(name), func(t *testing.T) {
			audit10CompareMarshalJSON(t, audit10FileInfo(name))
		})
	}
}

func TestAudit10MarshalJSONFullCases(t *testing.T) {
	cases := []struct {
		name string
		fi   protocol.FileInfo
	}{
		{
			name: "simple name",
			fi:   audit10FileInfo("dir/file.txt"),
		},
		{
			name: "difficult name",
			fi:   audit10FileInfo("a<b>&\"q\"\n\x01\\end.txt"),
		},
		{
			name: "invalid UTF-8 name",
			fi:   audit10FileInfo("bad-\xff\xfe\xc3.txt"),
		},
		{
			name: "emoji and dotted I and long s",
			fi:   audit10FileInfo("😀-İ-ſ.txt"),
		},
		{
			name: "U+2028 and U+2029",
			fi:   audit10FileInfo("\u2028\u2029.txt"),
		},
		{
			name: "permissions 0755",
			fi: func() protocol.FileInfo {
				fi := audit10FileInfo("exec.sh")
				fi.Permissions = 0o755
				return fi
			}(),
		},
		{
			name: "deleted",
			fi: func() protocol.FileInfo {
				fi := audit10FileInfo("gone.txt")
				fi.Deleted = true
				fi.NoPermissions = true
				fi.Blocks = nil
				fi.BlocksHash = nil
				fi.PreviousBlocksHash = []byte{}
				return fi
			}(),
		},
		{
			name: "non-empty platform",
			fi: func() protocol.FileInfo {
				fi := audit10FileInfo("owned.txt")
				fi.Platform = protocol.PlatformData{Unix: &protocol.UnixData{OwnerName: "bruno", GroupName: "bruno", UID: 1000, GID: 1000}}
				return fi
			}(),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			audit10CompareMarshalJSON(t, tc.fi)
		})
	}
}

// audit10LogRecorder is a slog.Handler that records every record it
// receives, for tests that must prove a log line was (not) emitted.
type audit10LogRecorder struct {
	records []slog.Record
}

func (r *audit10LogRecorder) Enabled(context.Context, slog.Level) bool { return true }

func (r *audit10LogRecorder) Handle(_ context.Context, rec slog.Record) error {
	r.records = append(r.records, rec.Clone())
	return nil
}

func (r *audit10LogRecorder) WithAttrs([]slog.Attr) slog.Handler { return r }
func (r *audit10LogRecorder) WithGroup(string) slog.Handler      { return r }

// Audit 10, C1: postSystemDebug must ignore keys that are not
// registered packages (the exact set GET /rest/system/debug returns).
// Unknown keys used to grow the level map without bound and spam one
// INFO line per key; SetPackageLevel logs "Changed package log level"
// for a new key whose level differs from the default, so the absence
// of such a record for a bogus key proves Set was never called for it.
func TestAudit10PostSystemDebugIgnoresUnknownPackages(t *testing.T) {
	pkgs := slogutil.PackageDescrs()
	// Package keys are short names (funcNameToPkg keeps the last path
	// element): the api package registers itself as "api" via
	// slogutil.NewAdapter in debug.go.
	legit := "api"
	if _, ok := pkgs[legit]; !ok {
		t.Fatalf("no registered api package in %v", pkgs)
	}
	origLevel := slogutil.PackageLevels()[legit]

	rec := &audit10LogRecorder{}
	old := slog.Default()
	slog.SetDefault(slog.New(rec))
	t.Cleanup(func() {
		slog.SetDefault(old)
		slogutil.SetPackageLevel(legit, origLevel)
	})

	body := `{"bogus-package-00001":"DEBUG","bogus-package-00002":"DEBUG","` + legit + `":"DEBUG"}`
	req := httptest.NewRequest("POST", "/rest/system/debug", strings.NewReader(body))
	w := httptest.NewRecorder()
	(&service{}).postSystemDebug(w, req)
	if w.Code != 200 {
		t.Fatalf("unexpected status %d: %s", w.Code, w.Body.String())
	}

	// Legitimate keys keep working.
	if got := slogutil.PackageLevels()[legit]; got != slog.LevelDebug {
		t.Fatalf("legit package level = %v, want DEBUG", got)
	}
	// No "Changed package log level" line for either bogus key: the
	// handler must never have called SetPackageLevel for them.
	for _, r := range rec.records {
		if r.Message != "Changed package log level" {
			continue
		}
		var pkg string
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "package" {
				pkg = a.Value.String()
			}
			return true
		})
		if strings.HasPrefix(pkg, "bogus-package-") {
			t.Fatalf("SetPackageLevel called for unknown package %q", pkg)
		}
	}
}

var audit10Sink []byte

// The benches call MarshalJSON directly (as the audit 10 replica did):
// going through json.Marshal would add the outer encoder's buffer copy
// on both sides and hide the delta.
func BenchmarkAudit10MarshalJSON(b *testing.B) {
	fi := audit10FileInfo("some/path/file.dat")
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		out, err := jsonFileInfo(fi).MarshalJSON()
		if err != nil {
			b.Fatal(err)
		}
		audit10Sink = out
	}
}

func BenchmarkAudit10MarshalJSON100(b *testing.B) {
	fis := make([]jsonFileInfo, 100)
	for i := range fis {
		fi := audit10FileInfo("some/path/file-" + strconv.Itoa(i) + ".dat")
		fis[i] = jsonFileInfo(fi)
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		for _, fi := range fis {
			out, err := fi.MarshalJSON()
			if err != nil {
				b.Fatal(err)
			}
			audit10Sink = out
		}
	}
}
