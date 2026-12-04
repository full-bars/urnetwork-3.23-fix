//go:build wasm

package connect

import (
	"fmt"
	"os"
	"sync"
)

const metricsStoreLockSuffix = ".lock"

// Wasm has no flock. Serialize writers within this Go instance.
var metricsStoreWasmMu sync.Mutex

func tryMetricsStoreLock(path string) (func(), error) {
	if !metricsStoreWasmMu.TryLock() {
		return nil, errMetricsCountersBusy
	}
	f, err := os.OpenFile(path+metricsStoreLockSuffix, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		metricsStoreWasmMu.Unlock()
		return nil, fmt.Errorf("open metrics store lock: %w", err)
	}
	return func() {
		_ = f.Close()
		metricsStoreWasmMu.Unlock()
	}, nil
}
