package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"sync/atomic"
	"time"

	"github.com/urnetwork/connect"
)

const (
	proxyListCheckEvery  = 15 * time.Second
	proxyListRemindEvery = 5 * time.Minute
)

// ProxyListDamage describes a saved proxy list that cannot be used.
type ProxyListDamage struct {
	Path string `json:"path"`
	// Off is set when the provider started without the saved proxies. When it
	// is not set, the proxies loaded before the damage are still running.
	Off bool `json:"off"`
}

var proxyListDamage atomic.Pointer[ProxyListDamage]

// proxyListWatch warns while the saved proxy list is damaged.
type proxyListWatch struct {
	path     string
	off      bool
	load     func() error
	reload   func()
	log      func(string, ...any)
	damaged  bool
	remindAt time.Time
}

// check reads the list once. It logs a warning when the damage appears and
// every proxyListRemindEvery after that, and one line when it is repaired.
func (w *proxyListWatch) check(now time.Time) {
	err := w.load()
	if err == nil {
		if !w.damaged {
			return
		}
		w.damaged, w.off = false, false
		proxyListDamage.Store(nil)
		if _, statErr := os.Stat(w.path); errors.Is(statErr, fs.ErrNotExist) {
			w.log("[proxy] the damaged proxy list %s was removed. There are no saved proxies now.\n", w.path)
		} else {
			w.log("[proxy] the proxy list %s is readable again. Loading the saved proxies.\n", w.path)
		}
		// nothing else notices a file repaired by hand
		w.reload()
		return
	}
	if w.damaged && now.Before(w.remindAt) {
		return
	}
	w.damaged = true
	w.remindAt = now.Add(proxyListRemindEvery)
	proxyListDamage.Store(&ProxyListDamage{Path: w.path, Off: w.off})
	effect := "Running proxies are unchanged, but saved changes are not applied and a restart starts with the saved proxies OFF."
	if w.off {
		effect = "The saved proxies are OFF."
	}
	w.log("[proxy] WARNING: the proxy list %s cannot be used. %s Repair the file, or move it away and add your proxies again. Cause: %v\n", w.path, effect, err)
}

// startProxyListWatch checks at once, so the warning is part of startup, then
// keeps checking until ctx ends. off says the startup load failed.
func startProxyListWatch(ctx context.Context, path string, off bool) {
	w := &proxyListWatch{
		path: path,
		off:  off,
		load: func() error {
			_, err := readProxyConfigAt(path)
			return err
		},
		reload: triggerProxyReload,
		log:    tlog,
	}
	w.check(time.Now())
	go connect.HandleError(func() {
		ticker := time.NewTicker(proxyListCheckEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				w.check(now)
			}
		}
	})
}
