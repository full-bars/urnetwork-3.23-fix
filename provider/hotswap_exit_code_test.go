package main

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"
)

// main waits only so long for the drain and then exits by itself. When the
// successor died, that exit must fail too, or a supervisor that restarts on
// failure leaves the host without a provider.
func TestMainExitFailsAfterTheHotswapCandidateDied(t *testing.T) {
	for _, test := range []struct {
		name string
		dies bool
		want int
	}{
		{"candidate died", true, 1},
		{"candidate lives", false, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			withTempHome(t)
			ResetHotSwapStateForTest()
			oldExit := exitFunc
			exited := make(chan int, 1)
			exitFunc = func(code int) { exited <- code }
			t.Cleanup(func() {
				waitForHotswapDrain(time.Minute)
				ResetHotSwapStateForTest()
				exitFunc = oldExit
			})

			session := &HotswapParentSession{}
			drainCtx, endDrain := context.WithCancel(context.Background())
			defer endDrain()
			if test.dies {
				// a process that ends at once: this test binary with no test
				session.childCmd = exec.Command(os.Args[0], "-test.run=^$")
				if err := session.childCmd.Start(); err != nil {
					t.Fatal(err)
				}
			} else {
				endDrain()
			}
			// main starts its own shutdown at this cancel
			mainCode := make(chan int, 1)
			handoffDrainParent(drainCtx, func() { mainCode <- shutdownExitCode() }, session, os.Getpid(), true)
			for _, exit := range []struct {
				name string
				code chan int
			}{{"main", mainCode}, {"drain", exited}} {
				select {
				case code := <-exit.code:
					if code != test.want {
						t.Errorf("%s exit code = %d, want %d", exit.name, code, test.want)
					}
				case <-time.After(30 * time.Second):
					t.Fatalf("no %s exit code", exit.name)
				}
			}
		})
	}
}
