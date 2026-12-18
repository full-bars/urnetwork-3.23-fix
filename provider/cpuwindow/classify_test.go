package cpuwindow

import "testing"

func TestClassify(t *testing.T) {
	tests := []struct {
		stack []string
		want  Class
	}{
		{nil, Other}, {[]string{"runtime.schedule"}, Other}, {[]string{"crypto/aes.encryptBlock"}, Other},
		{[]string{"crypto/tls.(*Conn).Write", "runtime.gcAssistAlloc"}, GC},
		{[]string{"x.PlatformTransport).runH3", "x.PlatformTransport).runH1"}, H3},
		{[]string{"x.PlatformTransport).runH3", "crypto/tls.(*Conn).Write"}, TLS},
	}
	for _, tt := range tests {
		if got := Classify(tt.stack); got != tt.want {
			t.Errorf("Classify(%v) = %v, want %v", tt.stack, got, tt.want)
		}
	}
}
