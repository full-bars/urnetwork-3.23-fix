package connect

import (
	"bytes"
	"encoding/binary"
	"testing"

	utls "github.com/refraction-networking/utls"

	"github.com/urnetwork/connect/fingerprint"
)

func trustAnchorsIndexes(spec *utls.ClientHelloSpec) (indexes []int) {
	for i, extension := range spec.Extensions {
		if generic, ok := extension.(*utls.GenericExtension); ok && generic.Id == 0xca34 {
			indexes = append(indexes, i)
		}
	}
	return
}

// The Chrome hello carries the trust anchors extension once, with the captured
// payload, at a random place between the opening and the closing grease, and
// each spec owns its copy of the bytes.
func TestChromeHelloCarriesTheTrustAnchorsExtension(t *testing.T) {
	golden, err := fingerprint.LoadGolden(fingerprint.GoldenChrome158)
	if err != nil {
		t.Fatal(err)
	}
	want := golden.Fingerprint.ExtensionPayloads[0xca34]
	if len(want) == 0 {
		t.Fatal("the golden holds no trust anchors payload")
	}
	if !bytes.Equal(want, chromeTrustAnchorsPayload()) {
		t.Fatal("the payload in the hello differs from the golden's")
	}
	// the list is framed by its own two-byte length
	if int(binary.BigEndian.Uint16(want)) != len(want)-2 {
		t.Fatalf("the payload's list length %d does not frame its %d bytes", binary.BigEndian.Uint16(want), len(want)-2)
	}

	positions := map[int]bool{}
	var first *utls.ClientHelloSpec
	for range 400 {
		spec, err := chromeClientHelloSpec([]string{"h2", "http/1.1"})
		if err != nil {
			t.Fatal(err)
		}
		indexes := trustAnchorsIndexes(spec)
		if len(indexes) != 1 {
			t.Fatalf("the spec has %d trust anchors extensions, want 1", len(indexes))
		}
		i, n := indexes[0], len(spec.Extensions)
		// [grease, ..., grease, pre_shared_key]
		if _, ok := spec.Extensions[0].(*utls.UtlsGREASEExtension); !ok {
			t.Fatal("the list does not open with grease")
		}
		if _, ok := spec.Extensions[n-2].(*utls.UtlsGREASEExtension); !ok {
			t.Fatal("the list does not close with grease before the pre_shared_key")
		}
		if _, ok := spec.Extensions[n-1].(*utls.UtlsPreSharedKeyExtension); !ok {
			t.Fatal("the list does not end with the pre_shared_key")
		}
		if i < 1 || n-3 < i {
			t.Fatalf("the extension is at %d of %d, outside the opening and closing grease", i, n)
		}
		positions[i] = true
		generic := spec.Extensions[i].(*utls.GenericExtension)
		if !bytes.Equal(generic.Data, want) {
			t.Fatal("the extension payload differs from the golden's")
		}
		if first == nil {
			first = spec
			continue
		}
	}
	if len(positions) < 8 {
		t.Fatalf("the extension took %d positions in 400 specs, want it to vary", len(positions))
	}

	// a spec's payload is its own: changing one does not change the next
	a, _ := chromeClientHelloSpec([]string{"http/1.1"})
	b, _ := chromeClientHelloSpec([]string{"http/1.1"})
	a.Extensions[trustAnchorsIndexes(a)[0]].(*utls.GenericExtension).Data[2] ^= 0xff
	if !bytes.Equal(b.Extensions[trustAnchorsIndexes(b)[0]].(*utls.GenericExtension).Data, want) {
		t.Fatal("two specs share one payload")
	}
	if !bytes.Equal(chromeTrustAnchorsPayload(), want) {
		t.Fatal("a spec changed the shared source of the payload")
	}
}
