package main

import (
	"io"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// pipeDrain tracks how far the log pipe reader has got.
type pipeDrain struct {
	// mu makes taking bytes from the pipe and counting them one step, so a
	// snapshot cannot fall between the two.
	mu   sync.Mutex
	read uint64        // bytes taken from the pipe, guarded by mu
	done atomic.Uint64 // bytes written, counted and mirrored
}

// readFrom is one Read of the pipe. It parks in the runtime poller without the
// lock while the pipe is empty.
func (d *pipeDrain) readFrom(conn syscall.RawConn, buf []byte) (int, error) {
	var n int
	var readErr error
	err := conn.Read(func(fd uintptr) bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		n, readErr = unix.Read(int(fd), buf)
		if n > 0 {
			d.read += uint64(n)
		}
		return readErr != unix.EAGAIN && readErr != unix.EINTR
	})
	switch {
	case err != nil:
		return 0, err
	case readErr != nil:
		return 0, readErr
	case n == 0:
		return 0, io.EOF
	}
	return n, nil
}

// snapshot returns the byte count the reader reaches once it has handled
// everything that is in the pipe or in its hands now.
func (d *pipeDrain) snapshot(pending func() int) uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.read + uint64(pending())
}

// wait blocks until the reader has handled everything that was in the pipe at
// the call, or until timeout. Lines written after the call are not waited for,
// so a busy log cannot hold up the exit.
func (d *pipeDrain) wait(pending func() int, timeout time.Duration) {
	target := d.snapshot(pending)
	deadline := time.Now().Add(timeout)
	for d.done.Load() < target && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
}

// pipePending returns the bytes waiting in the pipe. It goes through
// SyscallConn because Fd would put the reader in blocking mode.
func pipePending(r *os.File) int {
	conn, err := r.SyscallConn()
	if err != nil {
		return 0
	}
	n := 0
	_ = conn.Control(func(fd uintptr) {
		if v, err := unix.IoctlGetInt(int(fd), unix.TIOCINQ); err == nil {
			n = v
		}
	})
	return n
}
