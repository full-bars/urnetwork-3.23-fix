package urnettools

import (
	"bytes"
	"os"
	"testing"
)

func TestProcessAliveWithStateInName(t *testing.T) {
	const comm = "/proc/self/comm"
	original, err := os.ReadFile(comm)
	if err != nil {
		t.Skip(err)
	}
	if err := os.WriteFile(comm, []byte("worker Z ) one"), 0); err != nil {
		t.Skip(err)
	}
	defer func() {
		if err := os.WriteFile(comm, bytes.TrimSuffix(original, []byte("\n")), 0); err != nil {
			t.Error(err)
		}
	}()
	if !processAlive(os.Getpid()) {
		t.Error("stop mistook a live process for a zombie")
	}
	if !processAliveStrict(os.Getpid()) {
		t.Error("uninstall mistook a live process for a zombie")
	}
}
