package main

import (
	"bytes"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// procCache is the TTL-guarded cache for the per-process resource reads. The
// collector rebuilds at most once a second, so a short TTL still gives every
// second a fresh value while letting two rebuilds inside one window share the
// reads.
var procCache struct {
	mu      sync.Mutex
	at      time.Time
	threads uint64
	tasks   uint64
	swapU   uint64
	swapT   uint64
	hasSwap bool
}

const procCacheTTL = time.Second

func readProcResources(r *SnapshotResources) {
	if data, err := os.ReadFile("/proc/self/statm"); err == nil {
		// statm: size resident shared text lib data dt, all in pages.
		if f := strings.Fields(string(data)); len(f) >= 2 {
			if pages, err := strconv.ParseUint(f[1], 10, 64); err == nil {
				r.RSSBytes = pages * uint64(os.Getpagesize())
			}
		}
	}
	if n := countOpenFDs(); n > 0 {
		r.OpenFDs = n
	}
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl); err == nil && rl.Cur != 0 && uint64(rl.Cur) != math.MaxUint64 {
		r.FDLimit = uint64(rl.Cur)
	}
	threads, tasks, swapU, swapT, hasSwap := readCachedProcess()
	r.Threads, r.TasksMax, r.SwapTotalBytes = threads, tasks, swapT
	if hasSwap {
		r.SwapUsedBytes = &swapU
	}
}

// countOpenFDs counts the entries in /proc/self/fd with raw getdents64 into a
// fixed stack buffer. os.ReadDir allocates a DirEntry per descriptor —
// thousands of allocations on a busy provider, paid on every 10 s sample —
// while this allocates nothing. It returns 0 when the directory cannot be
// opened, which the caller reads as "unknown" exactly as a failed ReadDir
// did. The listing includes the descriptor opened here, so one is subtracted.
func countOpenFDs() uint64 {
	fd, err := syscall.Open("/proc/self/fd", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return 0
	}
	defer syscall.Close(fd)
	// linux_dirent64: ino 8, off 8, reclen 2, type 1, name... (offset 19).
	// d_reclen is native-endian kernel data: decoding it as little-endian
	// breaks the count entirely on big-endian Linux such as s390x.
	var buf [8192]byte
	var count uint64
	for {
		n, _, errno := syscall.Syscall(syscall.SYS_GETDENTS64, uintptr(fd), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		if errno != 0 || n == 0 {
			break
		}
		if n > uintptr(len(buf)) {
			break
		}
		count += countDirentsIn(buf[:n], binary.NativeEndian)
	}
	if count > 0 {
		count--
	}
	return count
}

// countDirentsIn counts the named entries (excluding "." and "..") in one
// getdents64 buffer, decoding d_reclen with the given byte order. Callers
// pass binary.NativeEndian; the parameter lets tests prove both orders
// decode correctly, since a mismatched order stops the scan at the first
// record.
func countDirentsIn(b []byte, order binary.ByteOrder) uint64 {
	var count uint64
	for len(b) >= 19 {
		reclen := int(order.Uint16(b[16:18]))
		if reclen < 19 || reclen > len(b) {
			break
		}
		name := b[19:reclen]
		if i := bytes.IndexByte(name, 0); i >= 0 {
			name = name[:i]
		}
		if !(len(name) == 1 && name[0] == '.') && !(len(name) == 2 && name[0] == '.' && name[1] == '.') {
			count++
		}
		b = b[reclen:]
	}
	return count
}

// readCachedProcess serves the cached figures within the TTL.
func readCachedProcess() (threads, tasks, swapU, swapT uint64, hasSwap bool) {
	now := time.Now()
	procCache.mu.Lock()
	defer procCache.mu.Unlock()
	if !procCache.at.IsZero() && now.Sub(procCache.at) < procCacheTTL {
		return procCache.threads, procCache.tasks, procCache.swapU, procCache.swapT, procCache.hasSwap
	}
	procCache.threads = readThreads()
	procCache.tasks = readCgroupPidsMax()
	procCache.swapU, procCache.swapT, procCache.hasSwap = readSwap()
	procCache.at = now
	return procCache.threads, procCache.tasks, procCache.swapU, procCache.swapT, procCache.hasSwap
}

// readThreads reads the thread count from /proc/self/status.
func readThreads() uint64 {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "Threads:" {
			if v, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
				return v
			}
		}
	}
	return 0
}

// readCgroupPidsMax reads the cgroup pids.max for the current process.
func readCgroupPidsMax() uint64 {
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return 0
	}
	return pidsMaxForMembership(string(data), "/sys/fs/cgroup", "/sys/fs/cgroup/pids")
}

func pidsMaxForMembership(data, unifiedRoot, pidsRoot string) uint64 {
	var limit uint64
	for _, line := range strings.Split(data, "\n") {
		cgroupPath := pidsCgroupPath(line)
		if cgroupPath == "" {
			continue
		}
		fields := strings.SplitN(line, ":", 3)
		root := unifiedRoot
		if fields[1] != "" {
			root = pidsRoot
		}
		v := pidsMaxWithin(root, cgroupPath)
		if v > 0 && (limit == 0 || v < limit) {
			limit = v
		}
	}
	return limit
}

// pidsMaxWithin includes the limits enforced by ancestor cgroups.
func pidsMaxWithin(root, group string) uint64 {
	root = filepath.Clean(root)
	dir := filepath.Join(root, strings.TrimPrefix(filepath.Clean("/"+group), "/"))
	var limit uint64
	for {
		if raw, err := os.ReadFile(filepath.Join(dir, "pids.max")); err == nil {
			if v, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64); err == nil && v > 0 && (limit == 0 || v < limit) {
				limit = v
			}
		}
		if dir == root {
			break
		}
		dir = filepath.Dir(dir)
	}
	return limit
}

func pidsCgroupPath(line string) string {
	fields := strings.SplitN(line, ":", 3)
	if len(fields) != 3 || (fields[1] != "" && !strings.Contains(","+fields[1]+",", ",pids,")) {
		return ""
	}
	return fields[2]
}

// readSwap reads swap total and used from /proc/meminfo. SwapFree is absent on
// some kernels (no swap); then used stays zero and the caller draws no gauge.
func readSwap() (used, total uint64, ok bool) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0, false
	}
	var free uint64
	var haveFree, haveTotal bool
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "SwapTotal:":
			if v, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
				total, haveTotal = v*1024, true
			}
		case "SwapFree:":
			if v, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
				free, haveFree = v*1024, true
			}
		}
	}
	if !haveTotal || !haveFree {
		return 0, 0, false
	}
	used = 0
	if total > free {
		used = total - free
	}
	return used, total, true
}
