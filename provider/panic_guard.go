package main

import "runtime/debug"

// reportRecoveredPanic records a panic recovered in place, with the recovering
// goroutine's stack.
func reportRecoveredPanic(name string, cause any) {
	importantLogf("[panic] recovered in %s: %v\n%s\n", name, cause, debug.Stack())
}
