package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"time"
)

const (
	// A full proxy table has at most 65,535 identities. Allow 1 KiB per
	// identity, including JSON overhead, while bounding untrusted state files.
	udpStateMaxEntries = 65535
	udpStateMaxBytes   = 64 << 20
)

type udpPersistEntry struct {
	Key     string          `json:"key"`
	Status  proxyUDPStatus  `json:"status"`
	At      time.Time       `json:"at"`
	TCPExit string          `json:"tcp_exit,omitempty"`
	UDPExit string          `json:"udp_exit,omitempty"`
	IPv6    proxyIPv6Result `json:"ipv6,omitempty"`
	// ScanUDPAt and ScanIPv6At are the capability scan stages this identity
	// finished, so a scan resumed after a restart measures only the rest.
	ScanUDPAt  time.Time `json:"scan_udp_at,omitempty"`
	ScanIPv6At time.Time `json:"scan_ipv6_at,omitempty"`
	// restored marks an entry this store read from the file and no measurement
	// of this process has replaced since. It is unexported, so encoding the
	// entry writes the same bytes as before and the file format is unchanged.
	restored bool
}

type udpPersistFile struct {
	Version      int               `json:"version"`
	Entries      []udpPersistEntry `json:"entries"`
	ScanStart    time.Time         `json:"scan_start,omitempty"`
	ScanComplete bool              `json:"scan_complete,omitempty"`
	Direct       *udpPersistEntry  `json:"direct,omitempty"`
}

func udpPersistKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func retainPersistEntry(entry udpPersistEntry, now, scanStart time.Time, scanComplete bool) bool {
	return retainPersistEntryAt(entry, now, now, scanStart, scanComplete)
}

func retainPersistEntryAt(entry udpPersistEntry, now, scanNow, scanStart time.Time, scanComplete bool) bool {
	if entry.At.After(now) {
		return false
	}
	if entry.At.IsZero() && entry.Status != proxyUDPUnknown {
		return false
	}
	if !entry.At.IsZero() && now.Sub(entry.At) < proxyUDPTTL(entry.Status) {
		return true
	}
	if entry.IPv6.retain(now) {
		return true
	}
	if !scanComplete && !scanStart.IsZero() && !scanStart.After(scanNow) && scanNow.Sub(scanStart) < proxyScanMaxWall {
		if !entry.ScanUDPAt.IsZero() && !entry.ScanUDPAt.Before(scanStart) && !entry.ScanUDPAt.After(scanNow) {
			return true
		}
		if !entry.ScanIPv6At.IsZero() && !entry.ScanIPv6At.Before(scanStart) && !entry.ScanIPv6At.After(scanNow) {
			return true
		}
	}
	return false
}

func (e udpPersistEntry) latestActivityAt() time.Time {
	latest := e.At.Round(0)
	for _, t := range []time.Time{e.IPv6.At, e.ScanUDPAt, e.ScanIPv6At} {
		t = t.Round(0)
		if t.After(latest) {
			latest = t
		}
	}
	return latest
}

// enablePersistence loads a bounded snapshot before the store is used.
func (self *proxyUDPCheckStore) enablePersistence(path string, now time.Time) {
	self.mu.Lock()
	defer self.mu.Unlock()
	self.persistPath = path
	self.persisted = make(map[string]udpPersistEntry)
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, udpStateMaxBytes+1))
	if err != nil || len(b) > udpStateMaxBytes {
		return
	}
	var state udpPersistFile
	if json.Unmarshal(b, &state) != nil || (state.Version != 1 && state.Version != 2) || len(state.Entries) > udpStateMaxEntries {
		return
	}
	self.scanStart = state.ScanStart.Round(0)
	self.scanComplete = state.ScanComplete
	if self.scanStart.After(now) || (!self.scanStart.IsZero() && now.Sub(self.scanStart) >= proxyScanMaxWall) {
		self.scanStart = time.Time{}
		self.scanComplete = false
	}
	if d := state.Direct; d != nil && d.Status >= proxyUDPUnknown && d.Status <= proxyUDPExitMismatch && !d.At.IsZero() && !d.At.After(now) && d.IPv6.valid(now) {
		if net.ParseIP(d.TCPExit) == nil {
			d.TCPExit = ""
		}
		if net.ParseIP(d.UDPExit) == nil {
			d.UDPExit = ""
		}
		copyOf := *d
		self.direct = &copyOf
	}
	for _, entry := range state.Entries {
		if !entry.IPv6.valid(now) {
			entry.IPv6 = proxyIPv6Result{}
		}
		if entry.ScanUDPAt.After(now) {
			entry.ScanUDPAt = time.Time{}
		}
		if entry.ScanIPv6At.After(now) {
			entry.ScanIPv6At = time.Time{}
		}
		key, err := hex.DecodeString(entry.Key)
		if err != nil || len(key) != sha256.Size || entry.Status < proxyUDPUnknown || entry.Status > proxyUDPExitMismatch || !retainPersistEntry(entry, now, self.scanStart, self.scanComplete) || (entry.TCPExit != "" && net.ParseIP(entry.TCPExit) == nil) || (entry.UDPExit != "" && net.ParseIP(entry.UDPExit) == nil) {
			continue
		}
		// the record came from the file: mark it so the gate baselines it
		// instead of counting it as a measurement of this process
		entry.restored = true
		self.persisted[entry.Key] = entry
	}
}

// cachedEntryLocked restores a persisted identity on first use.
func (self *proxyUDPCheckStore) cachedEntryLocked(key string) *proxyUDPCheckEntry {
	if entry := self.entries[key]; entry != nil {
		return entry
	}
	if saved, ok := self.persisted[udpPersistKey(key)]; ok {
		// the saved tcp exit is reuse material for the next probe, not part of
		// the check: a failed check that never recorded an exit must not report
		// one after a restart
		// a successful or mismatched check recorded its tcp exit, so the restored
		// result keeps it visible; a failed check never recorded one and must not
		// report the exit kept for reuse
		recordedExit := ""
		if saved.Status == proxyUDPOK || saved.Status == proxyUDPExitMismatch {
			recordedExit = saved.TCPExit
		}
		entry := &proxyUDPCheckEntry{ipv6: saved.IPv6, ipv6Restored: saved.restored && !saved.IPv6.At.IsZero(), at: saved.At, tcpExit: saved.TCPExit, result: proxyUDPResult{Status: saved.Status, TCPExit: recordedExit, UDPExit: saved.UDPExit}, scanUDPAt: saved.ScanUDPAt, scanIPv6At: saved.ScanIPv6At}
		self.entries[key] = entry
		return entry
	}
	return nil
}

// udpPersistDelay is how long the background writer waits before it writes, so
// a burst of completed checks costs one file write instead of one each.
var udpPersistDelay = 2 * time.Second

type udpPersistExtras struct {
	ScanStart    time.Time
	ScanComplete bool
	Direct       *udpPersistEntry
}

// udpPersistWriteFile writes the state file. It is a variable so a test can
// observe or hold a write.
var udpPersistWriteFile = writeUDPPersistFile

// udpPersistNow returns the current clock used to prune scan progress during
// background persistence writes. It is a seam so tests can advance or roll back
// wall time without sleeping.
var udpPersistNow = time.Now

// persistLocked records a completed result and schedules one background write.
// It only touches memory: the check path and the flow path hold self.mu, so they
// must never wait for a disk. The file holds results, never raw identities or
// errors.
func (self *proxyUDPCheckStore) persistLocked(key string, entry *proxyUDPCheckEntry, now time.Time) error {
	if self.persistPath == "" {
		return nil
	}
	if self.persisted == nil {
		self.persisted = make(map[string]udpPersistEntry)
	}
	tcpExit, udpExit := entry.tcpExit, entry.result.UDPExit
	if net.ParseIP(tcpExit) == nil {
		tcpExit = ""
	}
	if net.ParseIP(udpExit) == nil {
		udpExit = ""
	}
	hash := udpPersistKey(key)
	self.persisted[hash] = udpPersistEntry{Key: hash, Status: entry.result.Status, At: entry.at, TCPExit: tcpExit, UDPExit: udpExit, IPv6: entry.ipv6, ScanUDPAt: entry.scanUDPAt, ScanIPv6At: entry.scanIPv6At, restored: entry.ipv6Restored}
	self.markPersistenceDirtyLocked(now)
	return nil
}

// markPersistenceDirtyLocked schedules the background write. The caller holds
// self.mu. Scan state and the direct result share the file with proxy results.
func (self *proxyUDPCheckStore) markPersistenceDirtyLocked(now time.Time) {
	if self.persistPath == "" {
		return
	}
	self.persistDirty = true
	if now.After(self.persistNow) {
		self.persistNow = now
	}
	if self.persistKick == nil {
		self.persistKick = make(chan struct{}, 1)
	}
	if !self.persistWriting {
		self.persistWriting = true
		self.persistDone = make(chan struct{})
		go self.persistWriter()
	}
}

// scanGeneration returns the start of the current scan generation and whether
// it was already complete. A recent partial generation keeps its marker so
// another invocation resumes with unchecked identities. A completed or expired
// generation is replaced by the next call. The caller holds no locks.
func (self *proxyUDPCheckStore) scanGeneration(now time.Time) (time.Time, bool) {
	self.mu.Lock()
	defer self.mu.Unlock()
	wasFuture := self.scanStart.After(now)
	if self.scanStart.IsZero() || self.scanComplete || wasFuture || now.Sub(self.scanStart) >= proxyScanMaxWall {
		if wasFuture {
			for _, entry := range self.entries {
				if entry != nil {
					entry.scanUDPAt = time.Time{}
					entry.scanIPv6At = time.Time{}
				}
			}
			for hash, saved := range self.persisted {
				saved.ScanUDPAt = time.Time{}
				saved.ScanIPv6At = time.Time{}
				self.persisted[hash] = saved
			}
		}
		self.scanStart = now.Round(0)
		self.scanComplete = false
		self.markPersistenceDirtyLocked(now)
	}
	return self.scanStart.Round(0), self.scanComplete
}

// markScanComplete closes the current generation. Later invocations start a
// fresh one instead of reusing its marker.
func (self *proxyUDPCheckStore) markScanComplete() {
	self.mu.Lock()
	defer self.mu.Unlock()
	if self.scanStart.IsZero() {
		return
	}
	self.scanComplete = true
	self.markPersistenceDirtyLocked(time.Now())
}

// scanEntryFor copies the stage stamps the scan selects candidates by while the
// store lock is held, so the scan never reads a live entry.
func (self *proxyUDPCheckStore) scanEntryFor(key string) (scanEntryState, bool) {
	self.mu.Lock()
	defer self.mu.Unlock()
	entry := self.cachedEntryLocked(key)
	if entry == nil {
		return scanEntryState{}, false
	}
	return scanEntryState{udpAt: entry.scanUDPAt, ipv6At: entry.scanIPv6At}, true
}

// recordDirect stores the native identity's display-only result under a
// reserved field. It never becomes an ordinary proxy entry.
func (self *proxyUDPCheckStore) recordDirect(result proxyUDPResult, ipv6 proxyIPv6Result, now time.Time) {
	tcpExit, udpExit := result.TCPExit, result.UDPExit
	if net.ParseIP(tcpExit) == nil {
		tcpExit = ""
	}
	if net.ParseIP(udpExit) == nil {
		udpExit = ""
	}
	entry := udpPersistEntry{Key: "direct", Status: result.Status, At: now, TCPExit: tcpExit, UDPExit: udpExit, IPv6: ipv6}
	self.mu.Lock()
	defer self.mu.Unlock()
	copyOf := entry
	self.direct = &copyOf
	self.markPersistenceDirtyLocked(now)
}

// directResult returns the persisted native result. The bool is false when no
// direct measurement has been stored yet.
func (self *proxyUDPCheckStore) directResult() (proxyUDPResult, proxyIPv6Result, bool) {
	self.mu.Lock()
	defer self.mu.Unlock()
	if self.direct == nil {
		return proxyUDPResult{}, proxyIPv6Result{}, false
	}
	d := self.direct
	return proxyUDPResult{Status: d.Status, TCPExit: d.TCPExit, UDPExit: d.UDPExit, CheckedAt: d.At}, d.IPv6, true
}

// persistWriter writes the state file until nothing is left to write, then
// exits. At most one runs per store.
func (self *proxyUDPCheckStore) persistWriter() {
	for {
		timer := time.NewTimer(udpPersistDelay)
		select {
		case <-timer.C:
		case <-self.persistKick:
			timer.Stop()
		}
		self.mu.Lock()
		self.persistDirty = false
		now, scanNow, path := self.persistNow, udpPersistNow(), self.persistPath
		list := make([]udpPersistEntry, 0, len(self.persisted))
		snapshot := make(map[string]udpPersistEntry, len(self.persisted))
		extras := udpPersistExtras{ScanStart: self.scanStart.Round(0), ScanComplete: self.scanComplete, Direct: self.direct}
		for hash, saved := range self.persisted {
			if !retainPersistEntryAt(saved, now, scanNow, self.scanStart, self.scanComplete) {
				delete(self.persisted, hash)
				continue
			}
			list = append(list, saved)
			snapshot[hash] = saved
		}
		self.mu.Unlock()

		dropped, err := udpPersistWriteFile(path, list, extras)
		self.mu.Lock()
		// Entries beyond the file limits are forgotten after every attempt, also a
		// failed one, so a write that keeps failing cannot hold them in memory. A
		// newer result for the same key stays.
		for _, hash := range dropped {
			if saved, ok := snapshot[hash]; ok && self.persisted[hash] == saved {
				delete(self.persisted, hash)
			}
		}
		if err != nil {
			self.persistDirty = true
			if !self.persistFailed {
				tlog("[proxy][udp] could not persist probe state\n")
			}
			self.persistFailed = true
		} else {
			self.persistFailed = false
		}
		if !self.persistDirty {
			self.persistWriting = false
			close(self.persistDone)
			self.persistDone = nil
			self.mu.Unlock()
			return
		}
		self.mu.Unlock()
	}
}

// flushPersist writes any pending state now and waits for the writer to finish.
func (self *proxyUDPCheckStore) flushPersist() {
	self.mu.Lock()
	done := self.persistDone
	if done != nil {
		select {
		case self.persistKick <- struct{}{}:
		default:
		}
	}
	self.mu.Unlock()
	if done != nil {
		<-done
	}
}

func (self *proxyUDPCheckStore) flushPersistWithin(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		self.flushPersist()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// writeUDPPersistFile sorts the entries newest first, keeps the newest ones
// within the entry and byte limits, and replaces the file atomically. It
// returns the keys it dropped so the caller can forget them too.
func writeUDPPersistFile(path string, list []udpPersistEntry, extras udpPersistExtras) (dropped []string, err error) {
	sort.Slice(list, func(i, j int) bool {
		ai, aj := list[i].latestActivityAt(), list[j].latestActivityAt()
		if ai.Equal(aj) {
			return list[i].Key < list[j].Key
		}
		return ai.After(aj)
	})
	if len(list) > udpStateMaxEntries {
		for _, d := range list[udpStateMaxEntries:] {
			dropped = append(dropped, d.Key)
		}
		list = list[:udpStateMaxEntries]
	}
	// The encoded size of the file is the size of the empty file plus each
	// entry and one comma between entries. Sum it once and cut the list at the
	// last entry that fits, instead of encoding the whole list again per entry.
	base, err := json.Marshal(udpPersistFile{Version: 2, Entries: []udpPersistEntry{}, ScanStart: extras.ScanStart.Round(0), ScanComplete: extras.ScanComplete, Direct: extras.Direct})
	if err != nil {
		return dropped, err
	}
	size := len(base)
	fit := 0
	for i := range list {
		e, err := json.Marshal(list[i])
		if err != nil {
			return dropped, err
		}
		next := size + len(e)
		if i > 0 {
			next++
		}
		if next > udpStateMaxBytes {
			break
		}
		size = next
		fit = i + 1
	}
	for _, d := range list[fit:] {
		dropped = append(dropped, d.Key)
	}
	list = list[:fit]
	b, err := json.Marshal(udpPersistFile{Version: 2, Entries: list, ScanStart: extras.ScanStart.Round(0), ScanComplete: extras.ScanComplete, Direct: extras.Direct})
	if err != nil {
		return dropped, err
	}
	if len(b) > udpStateMaxBytes {
		return dropped, io.ErrShortBuffer
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return dropped, err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".udp-state-*.tmp")
	if err != nil {
		return dropped, err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(b); err != nil {
		f.Close()
		return dropped, err
	}
	if err := f.Close(); err != nil {
		return dropped, err
	}
	return dropped, os.Rename(f.Name(), path)
}
