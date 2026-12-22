package connect

import (
	"testing"
	"time"
)

func TestSendSequenceIdleTimeoutByClass(t *testing.T) {
	settings := DefaultSendBufferSettings()
	peerId := NewId()

	if got := settings.sequenceIdleTimeout(ControlId, sequenceTlsRoleClient, 0); got != 120*time.Second {
		t.Fatalf("control idle timeout = %v, want 120s", got)
	}
	if got := settings.sequenceIdleTimeout(ControlId, sequenceTlsRoleServer, 0); got != 120*time.Second {
		t.Fatalf("control server-role idle timeout = %v, want 120s", got)
	}
	if got := settings.sequenceIdleTimeout(peerId, sequenceTlsRoleClient, 1); got != 120*time.Second {
		t.Fatalf("client data lane idle timeout = %v, want 120s", got)
	}
	if got := settings.sequenceIdleTimeout(peerId, sequenceTlsRoleServer, 1); got != 120*time.Second {
		t.Fatalf("server data lane idle timeout = %v, want 120s", got)
	}
	if got := settings.sequenceIdleTimeout(peerId, sequenceTlsRoleServer, 0); got != 120*time.Second {
		t.Fatalf("server lane zero idle timeout = %v, want 120s", got)
	}
	if got := settings.sequenceIdleTimeout(peerId, sequenceTlsRoleClient, 0); got != 300*time.Second {
		t.Fatalf("client lane zero idle timeout = %v, want 300s", got)
	}

	// Non-positive class timeout falls back to IdleTimeout.
	fallback := *settings
	fallback.ControlIdleTimeout = 0
	fallback.DataLaneIdleTimeout = -time.Second
	fallback.ServerIdleTimeout = 0
	if got := fallback.sequenceIdleTimeout(ControlId, sequenceTlsRoleClient, 0); got != 300*time.Second {
		t.Fatalf("zero control timeout = %v, want 300s", got)
	}
	if got := fallback.sequenceIdleTimeout(peerId, sequenceTlsRoleClient, 1); got != 300*time.Second {
		t.Fatalf("negative data lane timeout = %v, want 300s", got)
	}
	if got := fallback.sequenceIdleTimeout(peerId, sequenceTlsRoleServer, 0); got != 300*time.Second {
		t.Fatalf("zero server timeout = %v, want 300s", got)
	}

	// IdleTimeout caps every class when shortened below a class default.
	capped := *settings
	capped.IdleTimeout = 45 * time.Second
	if got := capped.sequenceIdleTimeout(ControlId, sequenceTlsRoleClient, 0); got != 45*time.Second {
		t.Fatalf("capped control timeout = %v, want 45s", got)
	}
	if got := capped.sequenceIdleTimeout(peerId, sequenceTlsRoleServer, 0); got != 45*time.Second {
		t.Fatalf("capped server timeout = %v, want 45s", got)
	}
	if got := capped.sequenceIdleTimeout(peerId, sequenceTlsRoleClient, 0); got != 45*time.Second {
		t.Fatalf("capped client timeout = %v, want 45s", got)
	}
}
