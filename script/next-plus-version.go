// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

//go:build ignore
// +build ignore

// Prints the tag for the next plus release, e.g. v2.2.1-plus.1.
//
// The base version is the highest version any tag names, counting plain
// upstream tags (v2.2.0) as well as the bases of plus tags (v2.2.0-plus.1):
// the fork does not carry upstream version tags past the release it was forked
// from, so a checkout of it alone would otherwise fall back to an old base and
// restart the suffix there.
//
// A release candidate counts as its own base too (v2.2.1-rc.1 gives 2.2.1), but
// only when the branch already contains it. The Android app insists that its
// native core carries the major.minor.patch the app itself does, and it builds
// the core from these tags, so a branch merged past an upstream candidate has
// to be labelled with the version that candidate is a pre-release of. Tags from
// upstream that are not merged in yet must not raise the base, which is why the
// candidates are read with --merged while the rest is read unconditionally.
//
// The suffix counts up while the base is unchanged and restarts at 1 once a
// newer base is tagged.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

const plusPrefix = "-plus."

// The pre-release markers upstream syncthing has actually used: rc.1, rc1,
// beta.1, beta1.
var preRelease = regexp.MustCompile(`^(rc|beta)[.-]?[0-9]+$`)

func main() {
	// Every tag the checkout has, plus the subset the built commit contains.
	all, err := git("tag", "-l")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	merged, err := git("tag", "-l", "--merged")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	var base [3]int
	haveBase := false
	var lastPlus [3]int
	lastPlusN := 0
	havePlus := false

	note := func(v [3]int) {
		if !haveBase || less(base, v) {
			base, haveBase = v, true
		}
	}

	consider := func(name string, reachable bool) {
		if !strings.HasPrefix(name, "v") {
			return
		}
		rest := name[1:]

		if i := strings.Index(rest, plusPrefix); i >= 0 {
			n, err := strconv.Atoi(rest[i+len(plusPrefix):])
			v, ok := triplet(rest[:i])
			if err != nil || !ok || n < 0 {
				return
			}
			note(v)
			if !havePlus || plusLess(lastPlus, lastPlusN, v, n) {
				lastPlus, lastPlusN, havePlus = v, n, true
			}
			return
		}

		i := strings.Index(rest, "-")
		if i < 0 {
			if v, ok := triplet(rest); ok {
				note(v)
			}
			return
		}
		// An unreachable pre-release is not a base; any other suffix (the old
		// four-part versions, -debian) never is.
		if !reachable || !preRelease.MatchString(rest[i+1:]) {
			return
		}
		if v, ok := triplet(rest[:i]); ok {
			note(v)
		}
	}

	for _, line := range strings.Split(all, "\n") {
		consider(strings.TrimSpace(line), false)
	}
	for _, line := range strings.Split(merged, "\n") {
		consider(strings.TrimSpace(line), true)
	}

	if !haveBase {
		fmt.Fprintln(os.Stderr, "no version tag found")
		os.Exit(1)
	}

	if !havePlus || lastPlus != base {
		fmt.Printf("v%d.%d.%d-plus.1\n", base[0], base[1], base[2])
		return
	}
	fmt.Printf("v%d.%d.%d-plus.%d\n", base[0], base[1], base[2], lastPlusN+1)
}

func git(args ...string) (string, error) {
	out, err := exec.Command("git", args...).Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func triplet(s string) ([3]int, bool) {
	parts := strings.Split(s, ".")
	var v [3]int
	if len(parts) != 3 {
		return v, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return v, false
		}
		v[i] = n
	}
	return v, true
}

func less(a, b [3]int) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

func plusLess(lb [3]int, ln int, vb [3]int, vn int) bool {
	if less(lb, vb) {
		return true
	}
	if less(vb, lb) {
		return false
	}
	return ln < vn
}
