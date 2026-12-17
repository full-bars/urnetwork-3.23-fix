package main

import "testing"

// The reading is never negative, and CPU time only goes up while the process
// runs.
func TestReadProcessCPUSecondsDoesNotGoBack(t *testing.T) {
	first := readProcessCPUSeconds()
	if first < 0 {
		t.Fatalf("negative cpu seconds: %v", first)
	}
	x := 0
	for i := 0; i < 3_000_000; i++ {
		x += i % 7
	}
	_ = x
	if second := readProcessCPUSeconds(); second < first {
		t.Fatalf("cpu seconds went back: %v then %v", first, second)
	}
}

// The resource collector fills the field on platforms that can read it.
func TestCollectResourcesCarriesCPUSeconds(t *testing.T) {
	r := collectResources()
	if r.CPUSeconds < 0 {
		t.Fatalf("negative cpu seconds: %v", r.CPUSeconds)
	}
	if r.CPUSeconds > 0 && r.CPUAtUnixMilli == 0 {
		t.Fatal("the cpu figure carries no read time")
	}
}
