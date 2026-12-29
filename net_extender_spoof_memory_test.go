package connect

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"runtime"
	"testing"
	"testing/fstest"
)

// What the spoof lists cost at a device's start and on every dial (A10). The
// global list is decoded once per process, at the first dial a device
// constructs, and each dial then draws one outer name from the list in force.
// The decode used to keep a string per line, a map of the domains and a copy
// of the plain text beside the packed list it built from them, and every draw
// copied the whole list into a new []string first: about 860 KB for the
// first decode of the bundled list and 57 KB for each dial's draw. The decode
// now allocates about 160 KB, 73 KB of it the list kept, and a draw nothing.

// The bytes allocated by f over its runs, divided by the runs. Read in a fresh
// process (allocationsInFreshProcess), so no other test's goroutines count.
func spoofAllocatedBytesPerRun(runs int, f func()) uint64 {
	var before runtime.MemStats
	var after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range runs {
		f()
	}
	runtime.ReadMemStats(&after)
	return (after.TotalAlloc - before.TotalAlloc) / uint64(runs)
}

// A synthetic list of domainCount names, each of nameByteCount bytes or so.
func testSpoofMemoryDomains(prefix string, domainCount int) []string {
	spoofDomains := make([]string, 0, domainCount)
	for i := range domainCount {
		spoofDomains = append(spoofDomains, fmt.Sprintf("%s-%05d.synthetic-%02d.example", prefix, i, i%37))
	}
	return spoofDomains
}

// The first decode of a country's list, from its resource to the list a dial
// draws from, allocates no more than the resource bounds: the decompressor's
// own cost over the stream in the two passes the decode reads it in, the
// domains' bytes once (the text kept), and 20 bytes a domain (its offset and
// at most four 4-byte table slots), with 4 KiB for the decode's fixed
// buffers and the country's entry. Before, it held the resource whole, the
// plain text twice, a string header per line, a map entry per domain and the
// domains three times more, about five times that bound.
func TestSpoofDomainListFirstDecodeAllocatesWithinItsBound(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	spoofDomains := testSpoofMemoryDomains("decode", 4000)
	resource, err := EncodeSpoofDomainsResource(spoofDomains)
	if err != nil {
		t.Fatal(err)
	}
	textByteCount := 0
	for _, spoofDomain := range spoofDomains {
		textByteCount += len(spoofDomain)
	}

	compressed := make([]byte, len(resource)-extenderSpoofMaskByteCount)
	for i := range compressed {
		compressed[i] = resource[extenderSpoofMaskByteCount+i] ^ resource[i%extenderSpoofMaskByteCount]
	}
	compressedReader := bytes.NewReader(compressed)
	chunk := make([]byte, 512)
	gzipByteCount := spoofAllocatedBytesPerRun(1, func() {
		readAll := func(reader io.Reader) {
			for {
				if _, err := reader.Read(chunk); err != nil {
					if !errors.Is(err, io.EOF) {
						t.Fatal(err)
					}
					return
				}
			}
		}
		compressedReader.Reset(compressed)
		gzipReader, err := gzip.NewReader(compressedReader)
		if err != nil {
			t.Fatal(err)
		}
		readAll(gzipReader)
		compressedReader.Reset(compressed)
		if err := gzipReader.Reset(compressedReader); err != nil {
			t.Fatal(err)
		}
		readAll(gzipReader)
	})

	defer setSpoofCountryResourcesForTest(fstest.MapFS{
		SpoofResourcePath("aa"): &fstest.MapFile{Data: resource},
	})()
	var countryCode string
	decodeByteCount := spoofAllocatedBytesPerRun(1, func() {
		_, countryCode = spoofDomainsForCountry("aa")
	})
	if countryCode != "aa" {
		t.Fatalf("the country list answered for %q", countryCode)
	}
	maxDecodeByteCount := gzipByteCount + uint64(textByteCount) + uint64(20*len(spoofDomains)) + 4*1024
	t.Logf(
		"first decode of %d names (%d text bytes, a %d-byte resource): %d bytes allocated, bound %d (decompressor %d)",
		len(spoofDomains), textByteCount, len(resource), decodeByteCount, maxDecodeByteCount, gzipByteCount,
	)
	if maxDecodeByteCount < decodeByteCount {
		t.Fatalf("the first decode allocated %d bytes, more than its bound of %d", decodeByteCount, maxDecodeByteCount)
	}
	if decoded := SpoofDomainsForCountry("aa"); len(decoded) != len(spoofDomains) || decoded[0] != spoofDomains[0] || decoded[len(decoded)-1] != spoofDomains[len(spoofDomains)-1] {
		t.Fatalf("the country list decoded to %d names", len(decoded))
	}
}
