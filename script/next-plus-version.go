// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

//go:build ignore
// +build ignore

// Prints the tag for the next plus release, e.g. v2.2.0-plus.2.
//
// The plus suffix counts up while the upstream base version is unchanged.
// Once a newer upstream release is tagged, the suffix restarts at 1 with
// that new base.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

const plusPrefix = "-plus."

func main() {
	out, err := exec.Command("git", "tag", "-l").Output()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	var upstream [3]int
	var lastPlus [3]int
	lastPlusN := 0
	haveUpstream, havePlus := false, false

	for _, line := range strings.Split(string(out), "\n") {
		name := strings.TrimSpace(line)
		if !strings.HasPrefix(name, "v") {
			continue
		}
		rest := name[1:]

		if i := strings.Index(rest, plusPrefix); i >= 0 {
			n, err := strconv.Atoi(rest[i+len(plusPrefix):])
			v, ok := triplet(rest[:i])
			if err != nil || !ok || n < 0 {
				continue
			}
			if !havePlus || plusLess(lastPlus, lastPlusN, v, n) {
				lastPlus, lastPlusN, havePlus = v, n, true
			}
			continue
		}

		// Prereleases and anything else with a suffix are not a base version.
		if strings.Contains(rest, "-") {
			continue
		}
		if v, ok := triplet(rest); ok && (!haveUpstream || less(upstream, v)) {
			upstream, haveUpstream = v, true
		}
	}

	if !haveUpstream {
		fmt.Fprintln(os.Stderr, "no upstream version tag found")
		os.Exit(1)
	}

	if !havePlus || lastPlus != upstream {
		fmt.Printf("v%d.%d.%d-plus.1\n", upstream[0], upstream[1], upstream[2])
		return
	}
	fmt.Printf("v%d.%d.%d-plus.%d\n", upstream[0], upstream[1], upstream[2], lastPlusN+1)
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
