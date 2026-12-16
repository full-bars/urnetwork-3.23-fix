package urnettools

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// The share archive is the one file `urnet-tools diag --share` writes
// for sending to someone else. It is built from the local bundle by
// redacting every text file: tokens, keys, passwords (including proxy
// user names and passwords), webhook URLs and client ids are removed,
// and this server's own public addresses and host name are replaced
// with stable stand-ins. Proxy addresses stay visible, host and port,
// in both the local bundle and the share archive (owner decision,
// 2026-12-15: finding a problem with one proxy needs the address).
// The heap and CPU profiles are left out entirely: they are binary
// dumps of process memory and no text scrubber can make them safe.

const diagShareMaxFile = 16 << 20

var (
	diagProxyHostAtRe  = regexp.MustCompile(`@([A-Za-z0-9._-]+):\d+`)
	diagProxyHostV6Re  = regexp.MustCompile(`@\[([0-9a-fA-F:]+)\]:\d+`)
	diagProxyLineRe    = regexp.MustCompile(`(?i)prox[^\n]*?([A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+|\d{1,3}(?:\.\d{1,3}){3}|\[[0-9a-fA-F:]+\]):\d+`)
	diagShareSkipNames = map[string]bool{
		"heap.pb.gz": true,
		"cpu.pb.gz":  true,
	}
)

// diagProxyHosts extracts proxy host names and addresses from bundle
// text: the host part of userinfo URLs and bare credential forms, and
// host:port pairs on lines that talk about proxies. These are the
// addresses that must survive redaction, even when one happens to
// equal this server's own address.
func diagProxyHosts(text string) map[string]bool {
	out := map[string]bool{}
	for _, m := range diagProxyHostAtRe.FindAllStringSubmatch(text, -1) {
		out[m[1]] = true
	}
	for _, m := range diagProxyHostV6Re.FindAllStringSubmatch(text, -1) {
		out["["+m[1]+"]"] = true
	}
	for _, m := range diagProxyLineRe.FindAllStringSubmatch(text, -1) {
		out[m[1]] = true
	}
	return out
}

// diagServerReplacements maps this server's own identifying strings to
// stable stand-ins. Proxy hosts are never replaced. IP stand-ins are
// numbered in sorted order so the same address always gets the same
// stand-in within one archive.
func diagServerReplacements(proxyHosts map[string]bool) map[string]string {
	repl := map[string]string{}
	add := func(value, standin string) {
		if value == "" || proxyHosts[value] {
			return
		}
		repl[value] = standin
	}
	add(osHostname(), "this-host")
	if home, err := os.UserHomeDir(); err == nil && home != "" && home != "/" {
		add(home, "/home/this-user")
	}
	var ips []string
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
				continue
			}
			s := ip.String()
			if !proxyHosts[s] {
				ips = append(ips, s)
			}
		}
	}
	sort.Strings(ips)
	for i, ip := range ips {
		repl[ip] = fmt.Sprintf("server-ip-%d", i+1)
	}
	return repl
}

func diagRedactShareText(text string, repl map[string]string) string {
	s := diagScrubText(text)
	keys := make([]string, 0, len(repl))
	for k := range repl {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return len(keys[i]) > len(keys[j]) })
	for _, k := range keys {
		s = strings.ReplaceAll(s, k, repl[k])
	}
	return s
}

// buildShareArchive writes <bundle>-share.tar.gz next to the bundle
// directory and returns its path. The archive is written to a temp
// file and renamed into place, 0600 throughout.
func buildShareArchive(bundleDir string) (string, error) {
	abs, err := filepath.Abs(bundleDir)
	if err != nil {
		return "", err
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return "", fmt.Errorf("share archive: cannot read bundle %s: %w", bundleDir, err)
	}
	var names []string
	texts := map[string]string{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if diagShareSkipNames[name] || strings.HasSuffix(name, "-share.tar.gz") || strings.HasSuffix(name, ".tmp") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(abs, name))
		if err != nil {
			return "", fmt.Errorf("share archive: cannot read %s: %w", name, err)
		}
		if len(data) > diagShareMaxFile {
			data = data[:diagShareMaxFile]
		}
		names = append(names, name)
		texts[name] = string(data)
	}
	sort.Strings(names)

	var combined strings.Builder
	for _, n := range names {
		combined.WriteString(texts[n])
		combined.WriteString("\n")
	}
	repl := diagServerReplacements(diagProxyHosts(combined.String()))

	parent := filepath.Dir(abs)
	target := filepath.Join(parent, filepath.Base(abs)+"-share.tar.gz")
	tmp, err := os.CreateTemp(parent, ".diag-share-*.tmp")
	if err != nil {
		return "", fmt.Errorf("share archive: cannot create temp file in %s: %w", parent, err)
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		tmp.Close()
		if !ok {
			os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return "", err
	}
	gz := gzip.NewWriter(tmp)
	tw := tar.NewWriter(gz)
	writeEntry := func(name, body string) error {
		hdr := &tar.Header{Name: name, Mode: 0o600, Size: int64(len(body)), ModTime: time.Now().UTC()}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		_, err := io.WriteString(tw, body)
		return err
	}
	notes := "This is a redacted copy of a provider diagnostic bundle, made by `urnet-tools diag --share`.\n\n" +
		"Removed: tokens, keys, passwords (including proxy user names and passwords), webhook URLs and client ids.\n" +
		"Replaced: this server's own addresses and host name (this-host, server-ip-1, ...), so the server cannot be located from this copy.\n" +
		"Kept on purpose: proxy addresses, host and port, in the local bundle and here. They are needed to find a problem with one proxy.\n" +
		"Left out: heap.pb.gz and cpu.pb.gz. They are binary dumps of process memory; no text redaction can make them safe to share. Ask for a deep capture locally if they are needed.\n"
	if err := writeEntry("SHARE-NOTES.txt", notes); err != nil {
		return "", err
	}
	for _, n := range names {
		if err := writeEntry(n, diagRedactShareText(texts[n], repl)); err != nil {
			return "", fmt.Errorf("share archive: writing %s: %w", n, err)
		}
	}
	if err := tw.Close(); err != nil {
		return "", err
	}
	if err := gz.Close(); err != nil {
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmpName, target); err != nil {
		return "", fmt.Errorf("share archive: cannot place %s: %w", target, err)
	}
	ok = true
	return target, nil
}
