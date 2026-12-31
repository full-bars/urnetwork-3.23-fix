package urnettools

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
)

// providerStateFile is the provider's own record of every setting changed over
// the control socket, in the same state dir as its control socket and the
// override queue. The provider is its only writer. Newer builds write a v2
// envelope ({"version":2,"values":{...},"meta":{...}}); older ones wrote a flat
// key/value map.
const providerStateFile = "provider_state.json"

// readStoredControlValue returns value for key from the provider's persisted
// control state, when that state holds it. It is read-only and takes no lock:
// the provider replaces the file with a rename, so a reader sees either the
// whole old file or the whole new one. It reads through the pinned state
// directory handle, which refuses a symlink, a FIFO or anything else that is not
// a regular file, checked on the opened descriptor.
//
// This answers the question a stopped provider cannot: `urnet-tools get` used
// to look only at the socket, the queue and the legacy files, so a value set
// live and already persisted read as "not set, using startup default" while
// the next start would use exactly that value.
//
// An empty value counts as not set: the set path refuses empty values, so one
// here would be a leftover, not a setting.
func readStoredControlValue(p Provider, key string) (string, bool, error) {
	if p.StateDir == "" || key == "" {
		return "", false, nil
	}
	data, err := readProviderFile(p, providerStateFile, maxProviderStateReadBytes)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("read %s: %w", providerStateFile, err)
	}
	if key == "connection_region" && len(data) == 0 {
		return "", false, fmt.Errorf("invalid provider state")
	}
	if len(data) == 0 {
		return "", false, nil
	}
	var envelope struct {
		Version int               `json:"version"`
		Values  map[string]string `json:"values"`
	}
	if err := json.Unmarshal(data, &envelope); err == nil && envelope.Version > 0 {
		if key == "connection_region" && envelope.Values == nil {
			return "", false, fmt.Errorf("missing settings map")
		}
		v, ok := envelope.Values[key]
		return v, ok && (v != "" || key == "connection_region"), nil
	}
	var flat map[string]string
	if err := json.Unmarshal(data, &flat); err != nil {
		return "", false, fmt.Errorf("parse %s: %w", providerStateFile, err)
	}
	if key == "connection_region" && flat == nil {
		return "", false, fmt.Errorf("invalid settings map")
	}
	v, ok := flat[key]
	return v, ok && (v != "" || key == "connection_region"), nil
}

// readProviderFile returns the bytes of one file in p's state directory.
func readProviderFile(p Provider, name string, max int64) ([]byte, error) {
	h, err := openProviderStateDir(p)
	if err != nil {
		return nil, err
	}
	defer h.Close()
	return h.readFile(name, max)
}

// overrideSourceLabel names, in the words an operator reads, where a value
// that `get` reported came from. The socket is the live answer, so it needs no
// label; a queued or stored value must be told apart from one in effect now.
func overrideSourceLabel(source string) string {
	switch source {
	case "pending":
		return "queued"
	case "stored":
		return "stored"
	default:
		return ""
	}
}
