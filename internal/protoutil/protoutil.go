// Copyright (C) 2025 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package protoutil

import (
	"google.golang.org/protobuf/proto"
)

// MarshalTo marshals pb into buf, which the caller must have sized to
// proto.Size(pb) beforehand. A buffer too small to hold the message is
// caught by the reallocation check below and panics, as is a zero-length
// buffer for a non-empty message.
func MarshalTo(buf []byte, pb proto.Message) (int, error) {
	opts := proto.MarshalOptions{}
	bs, err := opts.MarshalAppend(buf[:0], pb)
	if err != nil {
		return 0, err
	}
	if len(bs) == 0 {
		// The message marshals to nothing; nothing was written and there
		// is no buffer to check.
		return 0, nil
	}
	if len(buf) == 0 || &buf[0] != &bs[0] {
		panic("can't happen: slice was reallocated")
	}
	return len(bs), nil
}
