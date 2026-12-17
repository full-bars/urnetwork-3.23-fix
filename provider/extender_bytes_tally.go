package main

import (
	"encoding/json"
	"errors"
	"os"
	"sync"
	"time"

	"github.com/urnetwork/connect/extender"
)

// extender_bytes_tally.go keeps the bytes this extender relayed on each carrier
// over the provider's lifetime, split by IP family, across restarts and reboots.
//
// The serving core counts bytes in memory and starts again at zero with every
// provider process. This tally reads those cumulative counters on the same tick
// as the request tally and adds what is new to a saved total. It counts relayed
// bytes only, the same figure the status shows as "relayed". Nothing records who
// the bytes belonged to.

const extenderBytesTallyFileName = "extender_bytes_tally.json"

// extenderBytesLifetime is what one carrier has relayed since the tally began.
// The totals can be larger than the family sums, because a connection with no
// known family counts only in the totals.
type extenderBytesLifetime struct {
	IngressBytes   uint64 `json:"ingress_bytes"`
	EgressBytes    uint64 `json:"egress_bytes"`
	IngressBytesV4 uint64 `json:"ingress_bytes_v4,omitempty"`
	IngressBytesV6 uint64 `json:"ingress_bytes_v6,omitempty"`
	EgressBytesV4  uint64 `json:"egress_bytes_v4,omitempty"`
	EgressBytesV6  uint64 `json:"egress_bytes_v6,omitempty"`
}

type extenderBytesTallyFile struct {
	// SinceUnix is when the tally first saw the extender, in unix seconds.
	SinceUnix int64                            `json:"since_unix"`
	Carriers  map[string]extenderBytesLifetime `json:"carriers"`
}

type extenderBytesTally struct {
	// saveMu is held for the whole of Save, from the snapshot to the write, so a
	// second save cannot finish first and then be overwritten by an older one.
	saveMu sync.Mutex
	mu     sync.Mutex
	path   string
	now    func() time.Time

	sinceUnix int64
	carriers  map[string]extenderBytesLifetime

	// the cumulative reading last taken from the running role, in this process
	last  map[string]extenderBytesLifetime
	dirty bool
	// gen counts the changes to the totals. Save keeps the tally dirty when
	// the totals changed while it was writing.
	gen uint64
	// unread is true while the saved file exists but could not be read. Save
	// then reads it again first and adds what was counted since, so the saved
	// totals are never replaced by a count that began at zero.
	unread bool
	// afterSnapshot runs in Save between taking the snapshot and writing it,
	// so a test can change the totals at that point. It is nil otherwise.
	afterSnapshot func()
}

func newExtenderBytesTally(path string) *extenderBytesTally {
	return &extenderBytesTally{
		path:     path,
		now:      time.Now,
		carriers: map[string]extenderBytesLifetime{},
		last:     map[string]extenderBytesLifetime{},
	}
}

func extenderBytesLifetimeOf(stats extender.ExtenderCarrierByteStats) extenderBytesLifetime {
	return extenderBytesLifetime{
		IngressBytes:   stats.IngressBytes,
		EgressBytes:    stats.EgressBytes,
		IngressBytesV4: stats.IngressBytesV4,
		IngressBytesV6: stats.IngressBytesV6,
		EgressBytesV4:  stats.EgressBytesV4,
		EgressBytesV6:  stats.EgressBytesV6,
	}
}

// lower reports whether any counter went down since the last reading, which
// means the counters restarted from zero.
func (c extenderBytesLifetime) lower(than extenderBytesLifetime) bool {
	return c.IngressBytes < than.IngressBytes || c.EgressBytes < than.EgressBytes ||
		c.IngressBytesV4 < than.IngressBytesV4 || c.IngressBytesV6 < than.IngressBytesV6 ||
		c.EgressBytesV4 < than.EgressBytesV4 || c.EgressBytesV6 < than.EgressBytesV6
}

func (c extenderBytesLifetime) minus(o extenderBytesLifetime) extenderBytesLifetime {
	return extenderBytesLifetime{
		IngressBytes:   c.IngressBytes - o.IngressBytes,
		EgressBytes:    c.EgressBytes - o.EgressBytes,
		IngressBytesV4: c.IngressBytesV4 - o.IngressBytesV4,
		IngressBytesV6: c.IngressBytesV6 - o.IngressBytesV6,
		EgressBytesV4:  c.EgressBytesV4 - o.EgressBytesV4,
		EgressBytesV6:  c.EgressBytesV6 - o.EgressBytesV6,
	}
}

func (c extenderBytesLifetime) plus(o extenderBytesLifetime) extenderBytesLifetime {
	return extenderBytesLifetime{
		IngressBytes:   c.IngressBytes + o.IngressBytes,
		EgressBytes:    c.EgressBytes + o.EgressBytes,
		IngressBytesV4: c.IngressBytesV4 + o.IngressBytesV4,
		IngressBytesV6: c.IngressBytesV6 + o.IngressBytesV6,
		EgressBytesV4:  c.EgressBytesV4 + o.EgressBytesV4,
		EgressBytesV6:  c.EgressBytesV6 + o.EgressBytesV6,
	}
}

func (c extenderBytesLifetime) zero() bool {
	return c == extenderBytesLifetime{}
}

// Observe folds the running role's cumulative per-carrier readings into the
// lifetime totals. The first reading of a carrier is its baseline: whatever it
// already counted is new to the tally. A reading with any counter lower than the
// last means the counters restarted, so it is a new baseline and counts in full.
func (t *extenderBytesTally) Observe(readings map[string]extender.ExtenderCarrierByteStats) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(readings) == 0 {
		return
	}
	if t.sinceUnix == 0 {
		t.sinceUnix = t.now().Unix()
		t.dirty = true
		t.gen++
	}
	for carrier, stats := range readings {
		current := extenderBytesLifetimeOf(stats)
		delta := current
		if previous, ok := t.last[carrier]; ok && !current.lower(previous) {
			delta = current.minus(previous)
		}
		t.last[carrier] = current
		if delta.zero() {
			continue
		}
		t.carriers[carrier] = t.carriers[carrier].plus(delta)
		t.dirty = true
		t.gen++
	}
}

// Rebase forgets the last readings: the role was replaced and its counters
// start from zero again.
func (t *extenderBytesTally) Rebase() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.last = map[string]extenderBytesLifetime{}
}

// Lifetime returns a copy of the saved totals and when the tally began.
func (t *extenderBytesTally) Lifetime() (since time.Time, carriers map[string]extenderBytesLifetime) {
	t.mu.Lock()
	defer t.mu.Unlock()
	carriers = make(map[string]extenderBytesLifetime, len(t.carriers))
	for carrier, total := range t.carriers {
		carriers[carrier] = total
	}
	if t.sinceUnix != 0 {
		since = time.Unix(t.sinceUnix, 0)
	}
	return since, carriers
}

// Load reads the saved totals. A missing file is an empty tally.
func (t *extenderBytesTally) Load() error {
	b, err := os.ReadFile(t.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.mu.Lock()
		t.unread = true
		t.mu.Unlock()
		return err
	}
	var file extenderBytesTallyFile
	if err := json.Unmarshal(b, &file); err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.unread = false
	t.sinceUnix = file.SinceUnix
	t.carriers = map[string]extenderBytesLifetime{}
	for carrier, total := range file.Carriers {
		t.carriers[carrier] = total
	}
	return nil
}

// recoverUnread reads the saved file again after a failed Load and adds the
// bytes counted since to its totals. A file that is still unreadable leaves
// everything as it is. A file with bad contents is replaced, as a first start.
func (t *extenderBytesTally) recoverUnread() error {
	b, err := os.ReadFile(t.path)
	var file extenderBytesTallyFile
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	case json.Unmarshal(b, &file) != nil:
		file = extenderBytesTallyFile{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	merged := make(map[string]extenderBytesLifetime, len(file.Carriers)+len(t.carriers))
	for carrier, total := range file.Carriers {
		merged[carrier] = total
	}
	for carrier, add := range t.carriers {
		m := merged[carrier]
		m.IngressBytes += add.IngressBytes
		m.EgressBytes += add.EgressBytes
		m.IngressBytesV4 += add.IngressBytesV4
		m.IngressBytesV6 += add.IngressBytesV6
		m.EgressBytesV4 += add.EgressBytesV4
		m.EgressBytesV6 += add.EgressBytesV6
		merged[carrier] = m
	}
	t.carriers = merged
	if file.SinceUnix != 0 && (t.sinceUnix == 0 || file.SinceUnix < t.sinceUnix) {
		t.sinceUnix = file.SinceUnix
	}
	t.unread = false
	t.dirty = true
	t.gen++
	return nil
}

// Save writes the totals if they changed since the last save. While the saved
// file could not be read it writes nothing, and tries to read it on every call.
func (t *extenderBytesTally) Save() error {
	t.saveMu.Lock()
	defer t.saveMu.Unlock()
	t.mu.Lock()
	unread := t.unread
	t.mu.Unlock()
	if unread {
		if err := t.recoverUnread(); err != nil {
			return err
		}
	}
	t.mu.Lock()
	if !t.dirty {
		t.mu.Unlock()
		return nil
	}
	savedGen := t.gen
	file := extenderBytesTallyFile{SinceUnix: t.sinceUnix, Carriers: make(map[string]extenderBytesLifetime, len(t.carriers))}
	for carrier, total := range t.carriers {
		file.Carriers[carrier] = total
	}
	hook := t.afterSnapshot
	t.mu.Unlock()
	if hook != nil {
		hook()
	}
	b, err := json.Marshal(file)
	if err != nil {
		return err
	}
	if err := atomicWriteFile(t.path, b, 0600); err != nil {
		return err
	}
	t.mu.Lock()
	if t.gen == savedGen {
		t.dirty = false
	}
	t.mu.Unlock()
	return nil
}
