package connect

import (
	"errors"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
)

func TestPacketTranslationWriteErrorTextHidesDestination(t *testing.T) {
	client := &net.UDPAddr{IP: net.ParseIP("203.0.113.9"), Port: 4242}
	cases := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "socket errno",
			err:  &net.OpError{Op: "write", Net: "udp", Addr: client, Err: os.NewSyscallError("sendto", syscall.ECONNREFUSED)},
			want: syscall.ECONNREFUSED.Error(),
		},
		{"closed socket", &net.OpError{Op: "write", Net: "udp", Addr: client, Err: net.ErrClosed}, net.ErrClosed.Error()},
		{"plain text with address", errors.New("write to 203.0.113.9:4242 failed"), "write failed"},
		{"nil", nil, ""},
	}
	for _, c := range cases {
		if got := packetTranslationWriteErrorText(c.err); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	for _, c := range cases {
		got := packetTranslationWriteErrorText(c.err)
		if strings.Contains(got, "203.0.113.9") || strings.Contains(got, "4242") {
			t.Errorf("%s: text names the destination: %q", c.name, got)
		}
	}
}
