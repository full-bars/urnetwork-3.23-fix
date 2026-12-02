package main

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/glog"
)

// captureOutput must not race with a goroutine that logs while it runs. The
// message pool stats logger is such a goroutine in this test binary.
func TestCaptureOutputDoesNotRaceWithBackgroundLogger(t *testing.T) {
	if !stderrFDRedirectSupported {
		t.Skip("stderr descriptor redirect is not supported here")
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				glog.Infof("background logger line")
				time.Sleep(50 * time.Microsecond)
			}
		}
	}()
	defer func() {
		close(stop)
		wg.Wait()
	}()

	for i := 0; i < 50; i++ {
		out := captureOutput(t, func() {
			time.Sleep(200 * time.Microsecond)
		})
		if strings.Contains(out, "\x00") {
			t.Fatal("unexpected output")
		}
	}
}
