package urnettools

import (
	"bytes"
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
	text, encode, err := decodeTaskXML(raw)
	if err != nil {
		t.Fatalf("decode BOM xml: %v", err)
	}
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
	text, encode, err = decodeTaskXML(plain)
	if err != nil {
		t.Fatalf("decode plain xml: %v", err)
	}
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
	text, encode, err = decodeTaskXML([]byte(utf8Declared))
	if err != nil {
		t.Fatalf("decode UTF-8 declared xml: %v", err)
	}
	back = encode(text)
	if len(back) < 2 || back[0] != 0xFF || back[1] != 0xFE {
		t.Fatal("UTF-8 declared input was not encoded as UTF-16LE with BOM")
	}
	if got := decodeUTF16(back[2:], binary.LittleEndian); !strings.Contains(got, `encoding="UTF-16"`) {
		t.Fatalf("encoded header does not match UTF-16:\n%s", got)
	}
}

// A non-ASCII path printed from schtasks in an OEM or ANSI code page is not
// valid UTF-8. Without a BOM it cannot be decoded safely; refusing it keeps
// the existing task instead of writing back U+FFFD into the command.
func TestDecodeTaskXMLRefusesInvalidUTF8WithoutBOM(t *testing.T) {
	for _, b := range []byte{0x82, 0xE9} {
		raw := []byte(`<?xml version="1.0" encoding="UTF-16"?><Task><Settings></Settings><Actions><Exec><Command>C:\Users\Jos` + string([]byte{b}) + `\provider.exe</Command></Exec></Actions></Task>`)
		if _, _, err := decodeTaskXML(raw); err == nil {
			t.Fatalf("byte %#x without BOM decoded as valid text, want an error", b)
		}
	}
	// A BOM-less non-ASCII stream has no knowable encoding: CP936 and CP866
	// byte sequences are also valid UTF-8, so it is refused instead of guessed.
	raw := []byte(`<?xml version="1.0" encoding="UTF-16"?><Task><Settings></Settings><Actions><Exec><Command>C:\Users\José\provider.exe</Command></Exec></Actions></Task>`)
	if text, _, err := decodeTaskXML(raw); err == nil {
		t.Fatalf("BOM-less non-ASCII decoded as %q, want an encoding refusal", text)
	}
	// With a UTF-8 BOM the same text is known UTF-8 and keeps José intact.
	withBOM := append([]byte{0xEF, 0xBB, 0xBF}, raw...)
	if text, _, err := decodeTaskXML(withBOM); err != nil || !strings.Contains(text, "José") {
		t.Fatalf("UTF-8 BOM xml decoded as (%q, %v), want José preserved", text, err)
	}
}

// A BOM-less schtasks stream in a Chinese (CP936) or Russian (CP866) OEM code
// page can be valid UTF-8 that decodes to different characters, and CP1252
// bytes are not valid UTF-8 at all. Without a BOM none of the encodings can
// be known, so every one of them is refused and the existing task stays put.
func TestDecodeTaskXMLRejectsBOMlessOEMCodepageInput(t *testing.T) {
	const head = `<?xml version="1.0" encoding="UTF-16"?><Task><Settings></Settings><Actions><Exec><Command>C:\Users\`
	const tail = `\AppData\Local\urnetwork\provider.exe</Command></Exec></Actions></Task>`
	cases := []struct {
		name string
		user []byte
	}{
		{"cp936_xiao", []byte{0xD0, 0xA1}},              // 小: valid UTF-8 for С (U+0421)
		{"cp936_zheng", []byte{0xD6, 0xA3}},             // 郑: valid UTF-8 for U+05A3
		{"cp936_wei", []byte{0xCE, 0xB0}},               // 伟: valid UTF-8 for ΰ (U+03B0)
		{"cp866_sad", []byte{0xE1, 0xA0, 0xA4}},         // сад: valid UTF-8 for U+1824
		{"cp866_tom", []byte{0xE2, 0xAE, 0xAC}},         // том: valid UTF-8 for U+2BAC
		{"cp1252_jose", []byte{0x4A, 0x6F, 0x73, 0xE9}}, // José: invalid UTF-8
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := append([]byte(head), tc.user...)
			raw = append(raw, []byte(tail)...)
			if text, _, err := decodeTaskXML(raw); err == nil {
				t.Fatalf("BOM-less OEM input decoded as %q, want a refusal", text)
			}
		})
	}
}

// UTF-16 with a BOM is a known encoding and decodes non-ASCII paths exactly in
// both byte orders.
func TestDecodeTaskXMLUTF16BOM(t *testing.T) {
	xml := strings.Replace(autoStartTaskXML, `<Command>urnet-tools.exe</Command>`, `<Command>C:\Users\小\provider.exe</Command>`, 1)
	for name, tc := range map[string]struct {
		raw   []byte
		order binary.ByteOrder
	}{
		"utf16le": {append([]byte{0xFF, 0xFE}, encodeUTF16(xml, binary.LittleEndian)...), binary.LittleEndian},
		"utf16be": {append([]byte{0xFE, 0xFF}, encodeUTF16(xml, binary.BigEndian)...), binary.BigEndian},
	} {
		t.Run(name, func(t *testing.T) {
			text, encode, err := decodeTaskXML(tc.raw)
			if err != nil {
				t.Fatalf("decode UTF-16 xml: %v", err)
			}
			if text != xml {
				t.Fatalf("decoded xml differs:\n%s", text)
			}
			back := encode(text)
			if !bytes.HasPrefix(back, []byte{0xFF, 0xFE, '<', 0x00, '?', 0x00}) {
				t.Fatalf("encoded xml must start with one UTF-16LE BOM then <?xml, got % x", back[:min(len(back), 8)])
			}
			if got := decodeUTF16(back[2:], binary.LittleEndian); got != xml {
				t.Fatalf("round trip differs:\n%s", got)
			}
		})
	}
}

// A UTF-8 BOM is consumed once: it must not survive into the patched UTF-16LE
// file as a second BOM. A second BOM is refused rather than doubled.
func TestDecodeTaskXMLUTF8BOMHandledOnce(t *testing.T) {
	xml := strings.Replace(autoStartTaskXML, `<Command>urnet-tools.exe</Command>`, `<Command>C:\Users\小\provider.exe</Command>`, 1)
	raw := append([]byte{0xEF, 0xBB, 0xBF}, []byte(xml)...)
	text, encode, err := decodeTaskXML(raw)
	if err != nil {
		t.Fatalf("decode UTF-8 BOM xml: %v", err)
	}
	if text != xml {
		t.Fatalf("UTF-8 BOM not stripped once:\n%s", text)
	}
	out := encode(text)
	if !bytes.HasPrefix(out, []byte{0xFF, 0xFE, '<', 0x00, '?', 0x00}) {
		t.Fatalf("encoded xml must start with one UTF-16LE BOM then <?xml, got % x", out[:min(len(out), 8)])
	}
	if got := decodeUTF16(out[2:], binary.LittleEndian); got != xml {
		t.Fatalf("round trip differs:\n%s", got)
	}
	if _, _, err := decodeTaskXML(append([]byte{0xEF, 0xBB, 0xBF}, raw...)); err == nil {
		t.Fatal("double UTF-8 BOM accepted")
	}
	doubleUTF16 := append([]byte{0xFF, 0xFE, 0xFF, 0xFE}, encodeUTF16(xml, binary.LittleEndian)...)
	if _, _, err := decodeTaskXML(doubleUTF16); err == nil {
		t.Fatal("double UTF-16LE BOM accepted")
	}
}

func TestValidateTaskCommandRefusesLossyCharacters(t *testing.T) {
	valid := `<Task><Actions><Exec><Command>C:\Users\José\provider.exe</Command></Exec></Actions></Task>`
	if err := validateTaskCommand(valid, `C:\Users\José\provider.exe`); err != nil {
		t.Fatalf("valid command rejected: %v", err)
	}
	for name, bad := range map[string]string{
		"question":    `<Task><Command>C:\Users\Jos?\provider.exe</Command></Task>`,
		"replacement": `<Task><Command>C:\Users\Jos` + "\uFFFD" + `\provider.exe</Command></Task>`,
	} {
		if err := validateTaskCommand(bad, `C:\Users\José\provider.exe`); err == nil {
			t.Fatalf("%s: lossy command accepted", name)
		}
	}
	if err := validateTaskCommand(`<Task><Settings></Settings></Task>`, `C:\x\provider.exe`); err == nil {
		t.Fatal("task without a Command block accepted")
	}
}

// The task command must be the binary the task was created for. A wrong code
// page decode can change the path without producing ? or U+FFFD (CP936 and
// CP866 collisions), so a mismatch is refused and the existing task stays.
func TestValidateTaskCommandMatchesExpectedBinary(t *testing.T) {
	mismatch := []struct {
		name, command, expected string
	}{
		{"cp936_xiao", `C:\Users\С\provider.exe`, `C:\Users\小\provider.exe`},
		{"cp866_sad", `C:\Users\ᠤ\provider.exe`, `C:\Users\сад\provider.exe`},
		{"other_binary", `C:\Users\José\urnet-tools.exe`, `C:\Users\José\provider.exe`},
	}
	for _, tc := range mismatch {
		text := `<Task><Actions><Exec><Command>` + tc.command + `</Command></Exec></Actions></Task>`
		if err := validateTaskCommand(text, tc.expected); err == nil {
			t.Fatalf("%s: command %q accepted against expected %q", tc.name, tc.command, tc.expected)
		}
	}
	matches := []struct {
		name, text, expected string
	}{
		{"plain", `<Task><Command>C:\Users\José\provider.exe</Command></Task>`, `C:\Users\José\provider.exe`},
		{"quoted", `<Task><Command>&quot;C:\Users\José\provider.exe&quot;</Command></Task>`, `C:\Users\José\provider.exe`},
		{"trimmed", `<Task><Command> C:\Users\José\provider.exe </Command></Task>`, `C:\Users\José\provider.exe`},
		{"escaped_amp", `<Task><Command>C:\Users\A&amp;B\provider.exe</Command></Task>`, `C:\Users\A&B\provider.exe`},
		{"case_insensitive", `<Task><Command>c:\users\josé\provider.exe</Command></Task>`, `C:\Users\José\provider.exe`},
		{"no_expected", `<Task><Command>C:\Users\other\provider.exe</Command></Task>`, ``},
	}
	for _, tc := range matches {
		if err := validateTaskCommand(tc.text, tc.expected); err != nil {
			t.Fatalf("%s: valid command rejected: %v", tc.name, err)
		}
	}
}
