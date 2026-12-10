package connect

// h1_upgrade_settings_test.go -- the bounds of a client's h1+ upgrade
// (H1UpgradeSettings). The defaults are the capability probe the upgrade has
// always had; a caller that needs the platform's own answer, as a test on a
// loaded machine does, takes no probe and waits the answer out.

import (
	"bufio"
	"context"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// The defaults are the probe's five seconds, a new instance on every call. The
// platform transport's defaults carry their own instance, and a dial whose
// context carries no settings takes the defaults.
func TestDefaultH1UpgradeSettingsAreTheProbe(t *testing.T) {
	settings := DefaultH1UpgradeSettings()
	if settings.Timeout != 5*time.Second {
		t.Fatalf("default h1+ upgrade timeout = %s, want 5s", settings.Timeout)
	}
	if DefaultH1UpgradeSettings() == settings {
		t.Fatal("the h1+ upgrade defaults returned a shared instance")
	}
	transportSettings := DefaultPlatformTransportSettings()
	if transportSettings.H1Upgrade == nil || *transportSettings.H1Upgrade != *settings {
		t.Fatalf("platform transport h1+ upgrade = %+v, want %+v", transportSettings.H1Upgrade, settings)
	}
	if DefaultPlatformTransportSettings().H1Upgrade == transportSettings.H1Upgrade {
		t.Fatal("the platform transport defaults share their h1+ upgrade settings")
	}
	for _, ctx := range []context.Context{
		context.Background(),
		withH1UpgradeSettings(context.Background(), nil),
	} {
		if got := h1UpgradeSettingsFromContext(ctx); *got != *settings {
			t.Fatalf("a dial whose context carries no h1+ upgrade settings takes %+v, want %+v", got, settings)
		}
	}
	carried := &H1UpgradeSettings{}
	if got := h1UpgradeSettingsFromContext(withH1UpgradeSettings(context.Background(), carried)); got != carried {
		t.Fatalf("the dial's context carried %+v, want the settings it was given", got)
	}
}

// newH1UpgradeSettingsPeer answers the h1+ upgrade after answerDelay, and stays
// open after the answer. Zero answers at once.
func newH1UpgradeSettingsPeer(t *testing.T, answerDelay time.Duration) (address string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				reader := bufio.NewReader(conn)
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					if strings.TrimRight(line, "\r\n") == "" {
						break
					}
				}
				if 0 < answerDelay {
					time.Sleep(answerDelay)
				}
				if _, err := conn.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + H1FramerProtocol + "\r\n\r\n")); err != nil {
					return
				}
				// hold the socket the dial now reads
				buf := make([]byte, 1)
				for {
					if _, err := conn.Read(buf); err != nil {
						return
					}
				}
			}()
		}
	}()
	u := url.URL{Scheme: "ws", Host: listener.Addr().String(), Path: "/"}
	return u.String()
}

// The default probe gives up an answer its platform is slow to send, as it
// always has; without the probe the dial waits the answer out and takes the
// h1+ connection. Both are decided by the dial's context settings alone.
func TestH1UpgradeProbeGivesUpASlowAnswerAndNoProbeWaits(t *testing.T) {
	if !H1PlusAvailable() {
		t.Skip("h1+ is not available here")
	}
	const answerDelay = 600 * time.Millisecond
	address := newH1UpgradeSettingsPeer(t, answerDelay)
	dialer := &websocket.Dialer{
		HandshakeTimeout: 300 * time.Millisecond,
		NetDialContext:   (&net.Dialer{}).DialContext,
	}
	for _, item := range []struct {
		name     string
		settings *H1UpgradeSettings
		ok       bool
	}{
		// the probe's wait is half the handshake timeout, 150 ms
		{name: "defaults give up", settings: nil, ok: false},
		{name: "no probe waits", settings: &H1UpgradeSettings{}, ok: true},
	} {
		t.Run(item.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ctx = withH1UpgradeSettings(ctx, item.settings)
			conn, err := DialFramedUpgrade(ctx, address, nil, dialer, H1FramerProtocol)
			if item.ok {
				if err != nil {
					t.Fatalf("no probe: dial: %v", err)
				}
				conn.Close()
				return
			}
			if err == nil {
				conn.Close()
				t.Fatal("the default probe waited out an answer past its wait")
			}
		})
	}
}
