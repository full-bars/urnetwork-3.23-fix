package urnettools

import (
	"encoding/binary"
	"strings"
	"testing"
)

const autoStartTaskXML = `<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <Triggers><LogonTrigger><Enabled>true</Enabled></LogonTrigger></Triggers>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>true</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>true</StopIfGoingOnBatteries>
    <AllowHardTerminate>true</AllowHardTerminate>
    <ExecutionTimeLimit>PT72H</ExecutionTimeLimit>
    <Priority>7</Priority>
  </Settings>
  <Actions Context="Author"><Exec><Command>urnet-tools.exe</Command><Arguments>provide</Arguments></Exec></Actions>
</Task>`

// schtasks /create /sc onlogon leaves the 72-hour execution limit, the battery
// restrictions and no restart rule, so a laptop provider stops on battery and
// a crashed provider stays down until the next logon.
func TestPatchAutoStartTaskXML(t *testing.T) {
	patched, err := patchAutoStartTaskXML(autoStartTaskXML)
	if err != nil {
		t.Fatalf("patchAutoStartTaskXML: %v", err)
	}
	for _, want := range []string{
		"<ExecutionTimeLimit>PT0S</ExecutionTimeLimit>",
		"<DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>",
		"<StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>",
		"<RestartOnFailure><Interval>PT1M</Interval><Count>999</Count></RestartOnFailure>",
	} {
		if !strings.Contains(patched, want) {
			t.Fatalf("patched xml is missing %s:\n%s", want, patched)
		}
	}
	if strings.Contains(patched, "PT72H") {
		t.Fatalf("patched xml still has the 72-hour limit:\n%s", patched)
	}
	if strings.Index(patched, "<RestartOnFailure>") < strings.Index(patched, "</Priority>") {
		t.Fatalf("RestartOnFailure is not after Priority:\n%s", patched)
	}

	// A second pass must not change anything.
	again, err := patchAutoStartTaskXML(patched)
	if err != nil {
		t.Fatalf("second patch: %v", err)
	}
	if again != patched {
		t.Fatalf("patch is not idempotent:\n%s\n---\n%s", patched, again)
	}

	if _, err := patchAutoStartTaskXML("<Task></Task>"); err == nil {
		t.Fatal("a task xml with no Settings block was accepted")
	}
}

// schtasks /query /xml prints UTF-16 with a BOM; the patched file has to go
// back in the same encoding or the import fails.
func TestDecodeTaskXMLRoundTrip(t *testing.T) {
	raw := append([]byte{0xFF, 0xFE}, encodeUTF16(autoStartTaskXML, binary.LittleEndian)...)
	text, encode := decodeTaskXML(raw)
	if text != autoStartTaskXML {
		t.Fatalf("decoded xml differs:\n%s", text)
	}
	back := encode(text)
	if len(back) < 2 || back[0] != 0xFF || back[1] != 0xFE {
		t.Fatal("encoded xml lost its UTF-16LE BOM")
	}
	if got := decodeUTF16(back[2:], binary.LittleEndian); got != autoStartTaskXML {
		t.Fatalf("round trip differs:\n%s", got)
	}

	// Piped schtasks /query /xml output often lacks a BOM even though the XML
	// header still declares encoding="UTF-16". Encoding back must always emit
	// UTF-16LE with a BOM and a matching UTF-16 header so schtasks /create /xml
	// accepts the file.
	plain := []byte(autoStartTaskXML)
	text, encode = decodeTaskXML(plain)
	if text != autoStartTaskXML {
		t.Fatalf("plain decoded xml differs:\n%s", text)
	}
	back = encode(text)
	if len(back) < 2 || back[0] != 0xFF || back[1] != 0xFE {
		t.Fatalf("plain input was not encoded as UTF-16LE with BOM (first bytes = %x)", back[:min(len(back), 4)])
	}
	if got := decodeUTF16(back[2:], binary.LittleEndian); got != autoStartTaskXML {
		t.Fatalf("plain round trip differs:\n%s", got)
	}

	utf8Declared := strings.Replace(autoStartTaskXML, `encoding="UTF-16"`, `encoding="UTF-8"`, 1)
	text, encode = decodeTaskXML([]byte(utf8Declared))
	back = encode(text)
	if len(back) < 2 || back[0] != 0xFF || back[1] != 0xFE {
		t.Fatal("UTF-8 declared input was not encoded as UTF-16LE with BOM")
	}
	if got := decodeUTF16(back[2:], binary.LittleEndian); !strings.Contains(got, `encoding="UTF-16"`) {
		t.Fatalf("encoded header does not match UTF-16:\n%s", got)
	}
}
