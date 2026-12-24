// Command checkrelease verifies a published release the way the updaters do:
// the signature under the built-in public keys, then the signed list against
// the asset digests the release reports. scripts/post-tag-check.sh runs it.
//
//	checkrelease <tag> <SHA256SUMS> <SHA256SUMS.sig> <assets>
//
// <assets> has one "name<TAB>sha256:<hex>" line for each release asset.
package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/urnetwork/connect/internal/releasesignature"
)

func check(manifest, signature []byte, tag string, assets map[string]string, keys []string) error {
	listed := map[string]bool{}
	for _, line := range strings.Split(string(manifest), "\n") {
		if _, name, ok := strings.Cut(line, "  "); ok {
			listed[name] = true
		}
	}
	tarball := "urnetwork-provider-" + tag + ".tar.gz"
	if !listed[tarball] {
		return fmt.Errorf("SHA256SUMS does not name %s", tarball)
	}
	for name := range listed {
		digest, ok := strings.CutPrefix(assets[name], "sha256:")
		if !ok {
			return fmt.Errorf("%s is in SHA256SUMS, but the release has no asset of that name with a sha256 digest", name)
		}
		if _, err := releasesignature.Verify(manifest, signature, name, digest, keys, true); err != nil {
			return err
		}
	}
	for name := range assets {
		updaterAsset := strings.HasPrefix(name, "urnetwork-provider-") ||
			strings.HasPrefix(name, "urnet-tools-") || strings.HasPrefix(name, "urnet-docker-")
		if updaterAsset && !listed[name] {
			return fmt.Errorf("release asset %s is not in SHA256SUMS", name)
		}
	}
	return nil
}

func run(args []string) error {
	if len(args) != 4 {
		return fmt.Errorf("usage: checkrelease <tag> <SHA256SUMS> <SHA256SUMS.sig> <assets>")
	}
	var files [3][]byte
	for i, path := range args[1:] {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files[i] = data
	}
	assets := map[string]string{}
	for _, line := range strings.Split(string(files[2]), "\n") {
		if name, digest, ok := strings.Cut(line, "\t"); ok {
			assets[name] = digest
		}
	}
	return check(files[0], files[1], args[0], assets, releasesignature.PublicKeys)
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "FAIL:", err)
		os.Exit(1)
	}
}
