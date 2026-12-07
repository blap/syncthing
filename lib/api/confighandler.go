// Copyright (C) 2020 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/julienschmidt/httprouter"

	"github.com/syncthing/syncthing/internal/slogutil"
	"github.com/syncthing/syncthing/lib/config"
	"github.com/syncthing/syncthing/lib/protocol"
	"github.com/syncthing/syncthing/lib/structutil"
)

type configMuxBuilder struct {
	*httprouter.Router

	id  protocol.DeviceID
	cfg config.Wrapper
}

func (c *configMuxBuilder) registerConfig(path string) {
	c.HandlerFunc(http.MethodGet, path, func(w http.ResponseWriter, _ *http.Request) {
		sendJSON(w, c.cfg.RawCopy())
	})

	c.HandlerFunc(http.MethodPut, path, func(w http.ResponseWriter, r *http.Request) {
		c.adjustConfig(w, r)
	})
}

func (c *configMuxBuilder) registerConfigDeprecated(path string) {
	c.HandlerFunc(http.MethodGet, path, func(w http.ResponseWriter, _ *http.Request) {
		sendJSON(w, c.cfg.RawCopy())
	})

	c.HandlerFunc(http.MethodPost, path, func(w http.ResponseWriter, r *http.Request) {
		c.adjustConfig(w, r)
	})
}

func (c *configMuxBuilder) registerConfigInsync(path string) {
	c.HandlerFunc(http.MethodGet, path, func(w http.ResponseWriter, _ *http.Request) {
		sendJSON(w, struct {
			ConfigInSync bool `json:"configInSync"`
		}{
			ConfigInSync: !c.cfg.RequiresRestart(),
		})
	})
}

func (c *configMuxBuilder) registerConfigRequiresRestart(path string) {
	c.HandlerFunc(http.MethodGet, path, func(w http.ResponseWriter, _ *http.Request) {
		sendJSON(w, struct {
			RequiresRestart bool `json:"requiresRestart"`
		}{
			RequiresRestart: c.cfg.RequiresRestart(),
		})
	})
}

func (c *configMuxBuilder) registerFolders(path string) {
	c.HandlerFunc(http.MethodGet, path, func(w http.ResponseWriter, _ *http.Request) {
		sendJSON(w, c.cfg.FolderList())
	})

	c.HandlerFunc(http.MethodPut, path, func(w http.ResponseWriter, r *http.Request) {
		data, err := unmarshalToRawMessages(r.Body)
		if err != nil {
			if errors.Is(err, errTooManyElements) {
				http.Error(w, "too many folders (limit 10000)", http.StatusBadRequest)
			} else {
				http.Error(w, err.Error(), http.StatusBadRequest)
			}
			return
		}
		if len(data) > maxConfigListElements {
			// Reject before the make below: a 1 MiB body of ~210k nulls
			// would otherwise allocate a ~94 MB slice of
			// FolderConfigurations (448 B each) before validation.
			http.Error(w, "too many folders (limit 10000)", http.StatusBadRequest)
			return
		}
		folders := make([]config.FolderConfiguration, len(data))
		defaultFolder := c.cfg.DefaultFolder()
		for i, bs := range data {
			folders[i] = defaultFolder.Copy()
			if err := json.Unmarshal(bs, &folders[i]); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
		waiter, err := c.cfg.Modify(func(cfg *config.Configuration) {
			cfg.SetFolders(folders)
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		c.finish(w, waiter)
	})

	c.HandlerFunc(http.MethodPost, path, func(w http.ResponseWriter, r *http.Request) {
		c.adjustFolder(w, r, c.cfg.DefaultFolder(), false)
	})
}

func (c *configMuxBuilder) registerDevices(path string) {
	c.HandlerFunc(http.MethodGet, path, func(w http.ResponseWriter, _ *http.Request) {
		sendJSON(w, c.cfg.DeviceList())
	})

	c.HandlerFunc(http.MethodPut, path, func(w http.ResponseWriter, r *http.Request) {
		data, err := unmarshalToRawMessages(r.Body)
		if err != nil {
			if errors.Is(err, errTooManyElements) {
				http.Error(w, "too many devices (limit 10000)", http.StatusBadRequest)
			} else {
				http.Error(w, err.Error(), http.StatusBadRequest)
			}
			return
		}
		if len(data) > maxConfigListElements {
			// Reject before the make below: a 1 MiB body of ~210k nulls
			// would otherwise allocate a ~58 MB slice of
			// DeviceConfigurations (280 B each) before validation.
			http.Error(w, "too many devices (limit 10000)", http.StatusBadRequest)
			return
		}
		devices := make([]config.DeviceConfiguration, len(data))
		defaultDevice := c.cfg.DefaultDevice()
		for i, bs := range data {
			devices[i] = defaultDevice.Copy()
			if err := json.Unmarshal(bs, &devices[i]); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
		waiter, err := c.cfg.Modify(func(cfg *config.Configuration) {
			cfg.SetDevices(devices)
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		c.finish(w, waiter)
	})

	c.HandlerFunc(http.MethodPost, path, func(w http.ResponseWriter, r *http.Request) {
		c.adjustDevice(w, r, c.cfg.DefaultDevice(), false)
	})
}

func (c *configMuxBuilder) registerFolder(path string) {
	c.Handle(http.MethodGet, path, func(w http.ResponseWriter, _ *http.Request, p httprouter.Params) {
		folder, ok := c.cfg.Folder(p.ByName("id"))
		if !ok {
			http.Error(w, "No folder with given ID", http.StatusNotFound)
			return
		}
		sendJSON(w, folder)
	})

	c.Handle(http.MethodPut, path, func(w http.ResponseWriter, r *http.Request, p httprouter.Params) {
		c.adjustFolder(w, r, c.cfg.DefaultFolder(), false)
	})

	c.Handle(http.MethodPatch, path, func(w http.ResponseWriter, r *http.Request, p httprouter.Params) {
		folder, ok := c.cfg.Folder(p.ByName("id"))
		if !ok {
			http.Error(w, "No folder with given ID", http.StatusNotFound)
			return
		}
		c.adjustFolder(w, r, folder, false)
	})

	c.Handle(http.MethodDelete, path, func(w http.ResponseWriter, _ *http.Request, p httprouter.Params) {
		waiter, err := c.cfg.RemoveFolder(p.ByName("id"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		c.finish(w, waiter)
	})
}

func (c *configMuxBuilder) registerDevice(path string) {
	deviceFromParams := func(w http.ResponseWriter, p httprouter.Params) (config.DeviceConfiguration, bool) {
		id, err := protocol.DeviceIDFromString(p.ByName("id"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return config.DeviceConfiguration{}, false
		}
		device, ok := c.cfg.Device(id)
		if !ok {
			http.Error(w, "No device with given ID", http.StatusNotFound)
			return config.DeviceConfiguration{}, false
		}
		return device, true
	}

	c.Handle(http.MethodGet, path, func(w http.ResponseWriter, _ *http.Request, p httprouter.Params) {
		if device, ok := deviceFromParams(w, p); ok {
			sendJSON(w, device)
		}
	})

	c.Handle(http.MethodPut, path, func(w http.ResponseWriter, r *http.Request, p httprouter.Params) {
		c.adjustDevice(w, r, c.cfg.DefaultDevice(), false)
	})

	c.Handle(http.MethodPatch, path, func(w http.ResponseWriter, r *http.Request, p httprouter.Params) {
		if device, ok := deviceFromParams(w, p); ok {
			c.adjustDevice(w, r, device, false)
		}
	})

	c.Handle(http.MethodDelete, path, func(w http.ResponseWriter, _ *http.Request, p httprouter.Params) {
		id, err := protocol.DeviceIDFromString(p.ByName("id"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		waiter, err := c.cfg.RemoveDevice(id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		c.finish(w, waiter)
	})
}

func (c *configMuxBuilder) registerDefaultFolder(path string) {
	c.HandlerFunc(http.MethodGet, path, func(w http.ResponseWriter, _ *http.Request) {
		sendJSON(w, c.cfg.DefaultFolder())
	})

	c.HandlerFunc(http.MethodPut, path, func(w http.ResponseWriter, r *http.Request) {
		var cfg config.FolderConfiguration
		structutil.SetDefaults(&cfg)
		c.adjustFolder(w, r, cfg, true)
	})

	c.HandlerFunc(http.MethodPatch, path, func(w http.ResponseWriter, r *http.Request) {
		c.adjustFolder(w, r, c.cfg.DefaultFolder(), true)
	})
}

func (c *configMuxBuilder) registerDefaultDevice(path string) {
	c.HandlerFunc(http.MethodGet, path, func(w http.ResponseWriter, _ *http.Request) {
		sendJSON(w, c.cfg.DefaultDevice())
	})

	c.HandlerFunc(http.MethodPut, path, func(w http.ResponseWriter, r *http.Request) {
		var cfg config.DeviceConfiguration
		structutil.SetDefaults(&cfg)
		c.adjustDevice(w, r, cfg, true)
	})

	c.HandlerFunc(http.MethodPatch, path, func(w http.ResponseWriter, r *http.Request) {
		c.adjustDevice(w, r, c.cfg.DefaultDevice(), true)
	})
}

func (c *configMuxBuilder) registerDefaultIgnores(path string) {
	c.HandlerFunc(http.MethodGet, path, func(w http.ResponseWriter, _ *http.Request) {
		sendJSON(w, c.cfg.DefaultIgnores())
	})

	c.HandlerFunc(http.MethodPut, path, func(w http.ResponseWriter, r *http.Request) {
		var ignores config.Ignores
		if err := unmarshalTo(r.Body, &ignores); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		waiter, err := c.cfg.Modify(func(cfg *config.Configuration) {
			cfg.Defaults.Ignores = ignores
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		c.finish(w, waiter)
	})
}

func (c *configMuxBuilder) registerOptions(path string) {
	c.HandlerFunc(http.MethodGet, path, func(w http.ResponseWriter, _ *http.Request) {
		sendJSON(w, c.cfg.Options())
	})

	c.HandlerFunc(http.MethodPut, path, func(w http.ResponseWriter, r *http.Request) {
		var cfg config.OptionsConfiguration
		structutil.SetDefaults(&cfg)
		c.adjustOptions(w, r, cfg)
	})

	c.HandlerFunc(http.MethodPatch, path, func(w http.ResponseWriter, r *http.Request) {
		c.adjustOptions(w, r, c.cfg.Options())
	})
}

func (c *configMuxBuilder) registerLDAP(path string) {
	c.HandlerFunc(http.MethodGet, path, func(w http.ResponseWriter, _ *http.Request) {
		sendJSON(w, c.cfg.LDAP())
	})

	c.HandlerFunc(http.MethodPut, path, func(w http.ResponseWriter, r *http.Request) {
		var cfg config.LDAPConfiguration
		structutil.SetDefaults(&cfg)
		c.adjustLDAP(w, r, cfg)
	})

	c.HandlerFunc(http.MethodPatch, path, func(w http.ResponseWriter, r *http.Request) {
		c.adjustLDAP(w, r, c.cfg.LDAP())
	})
}

func (c *configMuxBuilder) registerGUI(path string) {
	c.HandlerFunc(http.MethodGet, path, func(w http.ResponseWriter, _ *http.Request) {
		sendJSON(w, c.cfg.GUI())
	})

	c.HandlerFunc(http.MethodPut, path, func(w http.ResponseWriter, r *http.Request) {
		var cfg config.GUIConfiguration
		structutil.SetDefaults(&cfg)
		c.adjustGUI(w, r, cfg)
	})

	c.HandlerFunc(http.MethodPatch, path, func(w http.ResponseWriter, r *http.Request) {
		c.adjustGUI(w, r, c.cfg.GUI())
	})
}

func (c *configMuxBuilder) adjustConfig(w http.ResponseWriter, r *http.Request) {
	// Bounded read (see maxRequestBodySize): the config body used to be
	// read in full by config.ReadJSON with no limit.
	bs, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodySize+1))
	r.Body.Close()
	if err != nil {
		slog.Error("Failed to read posted config", slogutil.Error(err))
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if len(bs) > maxRequestBodySize {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}
	// Count the folders, devices and per-folder devices before
	// decoding the whole config: config.ReadJSON allocates a full
	// FolderConfiguration (448 B) / DeviceConfiguration (280 B) per
	// element, so a 1 MiB body of ~200k nulls would transiently
	// allocate ~677 MB before validation rejects it, and the old
	// pre-scan below (Unmarshal into []json.RawMessage) cost ~31 MB
	// itself. The scan walks the raw bytes once, counts the elements
	// of the "folders", "devices" and "remoteIgnoredDevices" arrays
	// and of the "devices" array nested in each folder, stops at the
	// 10001st element of any of them, and allocates nothing. Keys are
	// decoded as they close, resolving \u escapes, so e.g.
	// "fold\u0065rs" is recognised as "folders". Strings with escapes
	// and nested structures are skipped, so a "[" or "," inside a
	// string never counts. Anything malformed is left for ReadJSON
	// below to reject.
	const (
		scanOther = iota
		scanTopObject
		scanFoldersArray
		scanTopDevicesArray
		scanFolderObject
		scanNestedDevicesArray
	)
	depth := 0
	inString := false
	escaped := false
	var prevAt [4]byte // last significant byte at depths 1..3
	keyStart, keyDepth := -1, -1
	var keyBuf [32]byte // decoded bytes of the last key string
	keyLen := -1        // decoded length of the last key string, -1 if it cannot match a target
	var role [5]uint8   // role of the container at each depth (1..4)
	var cnt [5]int      // element count (commas + 1) of a counted array
	tooManyRole := uint8(scanOther)
scan:
	for i := 0; i < len(bs); i++ {
		c := bs[i]
		if inString {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
				if keyDepth == depth && keyStart >= 0 {
					// Decode the key, resolving \u escapes so
					// that e.g. "fold\u0065rs" matches "folders".
					// Only \u escapes decoding to ASCII can yield
					// a letter of a target key; any other escape,
					// non-ASCII byte, or overlong key can never
					// match (keyLen -1).
					keyLen = 0
					for j := keyStart; j < i && keyLen >= 0; {
						c2 := bs[j]
						if c2 != '\\' {
							if c2 >= 0x80 || keyLen >= len(keyBuf) {
								keyLen = -1
								break
							}
							keyBuf[keyLen] = c2
							keyLen++
							j++
							continue
						}
						if j+5 >= i || bs[j+1] != 'u' {
							keyLen = -1
							break
						}
						code := 0
						okHex := true
						for k := 0; k < 4; k++ {
							h := bs[j+2+k]
							code <<= 4
							switch {
							case h >= '0' && h <= '9':
								code |= int(h - '0')
							case h >= 'a' && h <= 'f':
								code |= int(h-'a') + 10
							case h >= 'A' && h <= 'F':
								code |= int(h-'A') + 10
							default:
								okHex = false
							}
						}
						if !okHex || code >= 0x80 || keyLen >= len(keyBuf) {
							keyLen = -1
							break
						}
						keyBuf[keyLen] = byte(code)
						keyLen++
						j += 6
					}
				}
			}
			continue
		}
		switch c {
		case ' ', '\t', '\n', '\r':
			// insignificant whitespace
		case '"':
			inString = true
			if depth >= 1 && depth <= 3 && (prevAt[depth] == '{' || prevAt[depth] == ',') {
				keyStart = i + 1
				keyDepth = depth
			} else {
				keyDepth = -1
			}
			keyLen = -1
		case '{', '[':
			depth++
			if depth >= 1 && depth <= 3 {
				prevAt[depth] = c
			}
			if depth <= 4 {
				if c == '[' {
					switch {
					case depth == 2 && keyDepth == 1 && keyLen >= 0 && bytes.Equal(keyBuf[:keyLen], []byte("folders")):
						role[depth] = scanFoldersArray
						cnt[depth] = 1
					case depth == 2 && keyDepth == 1 && keyLen >= 0 && (bytes.Equal(keyBuf[:keyLen], []byte("devices")) || bytes.Equal(keyBuf[:keyLen], []byte("remoteIgnoredDevices"))):
						role[depth] = scanTopDevicesArray
						cnt[depth] = 1
					case depth == 4 && role[3] == scanFolderObject && keyDepth == 3 && keyLen >= 0 && bytes.Equal(keyBuf[:keyLen], []byte("devices")):
						role[depth] = scanNestedDevicesArray
						cnt[depth] = 1
					default:
						role[depth] = scanOther
					}
				} else {
					switch {
					case depth == 1:
						role[depth] = scanTopObject
					case depth == 3 && role[2] == scanFoldersArray:
						role[depth] = scanFolderObject
					default:
						role[depth] = scanOther
					}
				}
			}
		case '}', ']':
			depth--
			if depth < 0 {
				depth = 0
			}
			if depth >= 1 && depth <= 3 {
				prevAt[depth] = c
			}
		case ',':
			if depth >= 1 && depth <= 3 {
				prevAt[depth] = c
			}
			if depth == 2 || depth == 4 {
				switch role[depth] {
				case scanFoldersArray, scanTopDevicesArray, scanNestedDevicesArray:
					cnt[depth]++
					if cnt[depth] > maxConfigListElements {
						tooManyRole = role[depth]
						break scan
					}
				}
			}
		default:
			if depth >= 1 && depth <= 3 {
				prevAt[depth] = c
			}
		}
	}
	if tooManyRole == scanNestedDevicesArray {
		http.Error(w, "too many devices in folder (limit 10000)", http.StatusBadRequest)
		return
	}
	if tooManyRole != scanOther {
		http.Error(w, "too many folders or devices (limit 10000)", http.StatusBadRequest)
		return
	}
	to, err := config.ReadJSON(bytes.NewReader(bs), c.id)
	if err != nil {
		slog.Error("Failed to decode posted config", slogutil.Error(err))
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var errMsg string
	var status int
	waiter, err := c.cfg.Modify(func(cfg *config.Configuration) {
		if err := c.postAdjustGui(&cfg.GUI, &to.GUI); err != nil {
			errMsg = err.Error()
			status = http.StatusInternalServerError
			return
		}
		*cfg = to
	})
	if errMsg != "" {
		http.Error(w, errMsg, status)
	} else if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	c.finish(w, waiter)
}

func (c *configMuxBuilder) adjustFolder(w http.ResponseWriter, r *http.Request, folder config.FolderConfiguration, defaults bool) {
	if err := unmarshalTo(r.Body, &folder); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	waiter, err := c.cfg.Modify(func(cfg *config.Configuration) {
		if defaults {
			cfg.Defaults.Folder = folder
		} else {
			cfg.SetFolder(folder)
		}
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	c.finish(w, waiter)
}

func (c *configMuxBuilder) adjustDevice(w http.ResponseWriter, r *http.Request, device config.DeviceConfiguration, defaults bool) {
	if err := unmarshalTo(r.Body, &device); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	waiter, err := c.cfg.Modify(func(cfg *config.Configuration) {
		if defaults {
			cfg.Defaults.Device = device
		} else {
			cfg.SetDevice(device)
		}
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	c.finish(w, waiter)
}

func (c *configMuxBuilder) adjustOptions(w http.ResponseWriter, r *http.Request, opts config.OptionsConfiguration) {
	if err := unmarshalTo(r.Body, &opts); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	waiter, err := c.cfg.Modify(func(cfg *config.Configuration) {
		cfg.Options = opts
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	c.finish(w, waiter)
}

func (c *configMuxBuilder) adjustGUI(w http.ResponseWriter, r *http.Request, gui config.GUIConfiguration) {
	err := unmarshalTo(r.Body, &gui)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var errMsg string
	var status int
	waiter, err := c.cfg.Modify(func(cfg *config.Configuration) {
		if err := c.postAdjustGui(&cfg.GUI, &gui); err != nil {
			errMsg = err.Error()
			status = http.StatusInternalServerError
			return
		}
		cfg.GUI = gui
	})
	if errMsg != "" {
		http.Error(w, errMsg, status)
	} else if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	c.finish(w, waiter)
}

func (c *configMuxBuilder) postAdjustGui(from *config.GUIConfiguration, to *config.GUIConfiguration) error {
	if to.Password != from.Password {
		if err := to.SetPassword(to.Password); err != nil {
			slog.Error("Failed to hash password", slogutil.Error(err))
			return err
		}
	}
	return nil
}

func (c *configMuxBuilder) adjustLDAP(w http.ResponseWriter, r *http.Request, ldap config.LDAPConfiguration) {
	if err := unmarshalTo(r.Body, &ldap); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	waiter, err := c.cfg.Modify(func(cfg *config.Configuration) {
		cfg.LDAP = ldap
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	c.finish(w, waiter)
}

// maxConfigListElements caps the number of folders/devices a single
// config PUT may carry, and the number of devices inside one folder.
// 10000 is 10-100x above any real configuration; the cap exists to bound
// the transient allocation of decoding a 1 MiB body (see the call sites).
const maxConfigListElements = 10000

// errTooManyElements is returned by unmarshalToRawMessages when the body
// holds more than maxConfigListElements elements; the callers translate
// it into their specific message.
var errTooManyElements = errors.New("too many elements (limit 10000)")

// Unmarshals the content of the given body and stores it in to (i.e. to must be a pointer).
func unmarshalTo(body io.ReadCloser, to any) error {
	// Bounded read (see maxRequestBodySize): an unbounded body used to
	// be allocated in full. Reading one byte past the limit detects an
	// oversized body instead of silently truncating it.
	bs, err := io.ReadAll(io.LimitReader(body, maxRequestBodySize+1))
	body.Close()
	if err != nil {
		return err
	}
	if len(bs) > maxRequestBodySize {
		return errors.New("request body too large")
	}
	return json.Unmarshal(bs, to)
}

func unmarshalToRawMessages(body io.ReadCloser) ([]json.RawMessage, error) {
	// Bounded read (see maxRequestBodySize): an unbounded body used to
	// be allocated in full. Reading one byte past the limit detects an
	// oversized body instead of silently truncating it.
	bs, err := io.ReadAll(io.LimitReader(body, maxRequestBodySize+1))
	body.Close()
	if err != nil {
		return nil, err
	}
	if len(bs) > maxRequestBodySize {
		return nil, errors.New("request body too large")
	}
	// Count the elements of the top-level array before parsing it:
	// unmarshalling into []json.RawMessage allocates ~140 B per
	// element (~30 MB for a 1 MiB body of ~200k nulls) before the
	// length check in the caller could reject it. The scan stops at
	// the 10001st element and allocates nothing; it only counts when
	// the body is a JSON array (anything else is left for Unmarshal
	// to reject below). Strings with escapes and nested structures
	// are skipped, so a "[" or "," inside a string never counts.
	i := 0
	for i < len(bs) && (bs[i] == ' ' || bs[i] == '\t' || bs[i] == '\n' || bs[i] == '\r') {
		i++
	}
	if i < len(bs) && bs[i] == '[' {
		depth := 0
		inString := false
		escaped := false
		commas := 0
	scan:
		for ; i < len(bs); i++ {
			c := bs[i]
			if inString {
				if escaped {
					escaped = false
				} else if c == '\\' {
					escaped = true
				} else if c == '"' {
					inString = false
				}
				continue
			}
			switch c {
			case '"':
				inString = true
			case '[', '{':
				depth++
			case ']', '}':
				depth--
				if depth == 0 {
					break scan
				}
			case ',':
				if depth == 1 {
					commas++
					if commas >= maxConfigListElements {
						return nil, errTooManyElements
					}
				}
			}
		}
	}
	var data []json.RawMessage
	if err := json.Unmarshal(bs, &data); err != nil {
		return nil, err
	}
	return data, nil
}

func (c *configMuxBuilder) finish(w http.ResponseWriter, waiter config.Waiter) {
	waiter.Wait()
	if err := c.cfg.Save(); err != nil {
		slog.Error("Failed to save config", slogutil.Error(err))
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}
