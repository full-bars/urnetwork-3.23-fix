//go:build windows

package main

// readProcessCPUSeconds is zero on Windows, so the snapshot omits the field.
func readProcessCPUSeconds() float64 { return 0 }
