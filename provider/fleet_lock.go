package main

import "sync"

// fleetLockGate serializes lock attempts for lock files inside this process.
// Windows needs one because LockFileEx orders handles across processes but
// not reliably within one; Unix flock already conflicts between descriptors,
// so its gates are nil. A gate must key by lock path: a held lock may take
// another lock on a different file (the fleet pin lock around a fleet store
// save), and those must not wait on each other.
type fleetLockGate interface {
	tryLock(lockPath string) bool
	unlock(lockPath string)
}

// pathLockGate keeps one mutex per lock path.
type pathLockGate struct {
	mu     sync.Mutex
	byPath map[string]*sync.Mutex
}

func newPathLockGate() *pathLockGate {
	return &pathLockGate{byPath: map[string]*sync.Mutex{}}
}

func (self *pathLockGate) mutex(lockPath string) *sync.Mutex {
	self.mu.Lock()
	defer self.mu.Unlock()
	mu := self.byPath[lockPath]
	if mu == nil {
		mu = &sync.Mutex{}
		self.byPath[lockPath] = mu
	}
	return mu
}

func (self *pathLockGate) tryLock(lockPath string) bool {
	return self.mutex(lockPath).TryLock()
}

func (self *pathLockGate) unlock(lockPath string) {
	self.mutex(lockPath).Unlock()
}

// tryFileLockWithGate makes one non-blocking exclusive lock attempt on
// lockPath. gate is this process's serialization for that path, nil when the
// OS lock alone separates descriptors of one process. osTry returns the OS
// unlock, whether the OS lock was acquired, and an error; false with a nil
// error means another process holds it.
func tryFileLockWithGate(gate fleetLockGate, lockPath string, osTry func(lockPath string) (func(), bool, error)) (func(), error) {
	if gate != nil && !gate.tryLock(lockPath) {
		return nil, nil
	}
	osUnlock, acquired, err := osTry(lockPath)
	if err != nil || !acquired {
		if gate != nil {
			gate.unlock(lockPath)
		}
		return nil, err
	}
	return func() {
		osUnlock()
		if gate != nil {
			gate.unlock(lockPath)
		}
	}, nil
}
