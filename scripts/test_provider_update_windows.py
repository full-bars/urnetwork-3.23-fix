#!/usr/bin/env python3
"""Run the file swap of the Windows installer in Windows PowerShell.

The section between the download and the PATH setup is taken from the installer
as it is. It runs in a private temporary folder with small stand-in files.
"""
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[1]
INSTALLER = ROOT / "scripts/Provider_Install_Win32.ps1"
# File locks and running programs behave this way on Windows only.
POWERSHELL = shutil.which("powershell.exe")

PREPARE = r'''
$Root = Join-Path ([IO.Path]::GetTempPath()) ("provider-swap-" + [guid]::NewGuid())
$Destination = Join-Path $Root 'provider'
$ExtractPath = Join-Path $Root 'work'
$null = New-Item -ItemType Directory $Destination, $ExtractPath
$env:APPDATA = Join-Path $Root 'appdata'
$OS = 'windows'; $Arch = 'amd64'; $BinarySuffix = '.exe'
$Version = 'v2'; $ReleaseVersion = 'v2'; $ReleaseDate = 'today'; $ReleaseInfo = $null
$BinaryPath = Join-Path $ExtractPath 'provider.exe'
$Provider = Join-Path $Destination 'urnetwork.exe'
$Tool = Join-Path $Destination 'urnet-tools.exe'
$NewTool = Join-Path $ExtractPath 'urnet-tools.exe'
$script:Locks = @(); $Running = @()
function Lock-File([string]$Path, [string]$Share) { $script:Locks += [IO.File]::Open($Path, 'Open', 'Read', $Share) }
function Start-Old {
    Copy-Item "$env:WINDIR\System32\PING.EXE" $Provider
    $Started = Start-Process $Provider -ArgumentList '-n','60','127.0.0.1' -WindowStyle Hidden -PassThru
    Start-Sleep 1
    return $Started
}
Set-Content $BinaryPath 'new provider'
Set-Content $NewTool 'new tool'
Set-Content $Provider 'old provider'
Set-Content $Tool 'old tool'
Set-Content (Join-Path $Destination 'version') 'v1'
'''

REPORT = r'''
    Write-Host 'REACHED_END'
} catch {
    Write-Host "STOPPED: $_"
} finally {
    foreach ($Lock in $script:Locks) { $Lock.Close() }
    foreach ($Name in 'urnetwork.exe', 'urnet-tools.exe', 'version') {
        $Path = Join-Path $Destination $Name
        $Text = 'missing'
        if (Test-Path $Path) {
            $Text = 'program'
            if ((Get-Item $Path).Length -lt 100) { $Text = (Get-Content $Path -Raw).Trim() }
        }
        Write-Host "FILE ${Name}: $Text"
    }
    Write-Host "OLD_FILES: $(@(Get-ChildItem $Destination -Filter '*.old*').Count)"
    foreach ($One in $Running) { Stop-Process -Id $One.Id -Force; $One.WaitForExit() }
    # A virus scan can hold a file for a moment, so the cleanup is tried again.
    foreach ($Try in 1..20) {
        Remove-Item -LiteralPath $Root -Recurse -Force -ErrorAction SilentlyContinue
        if (-not (Test-Path -LiteralPath $Root)) { break }
        Start-Sleep -Milliseconds 250
    }
}
'''


@unittest.skipUnless(POWERSHELL, "Windows PowerShell is unavailable")
class WindowsUpdateTest(unittest.TestCase):
    def swap(self, setup=""):
        source = INSTALLER.read_text(encoding="utf-8")
        functions = source[source.index("function Print-Settings"):source.index("\nPrint-Settings\n")]
        section = source[source.index("$InstalledBinaryPath = Join-Path"):source.index('if ($Version -eq "latest") {\n    Write-Host "Running')]
        program = functions + PREPARE + "try {\n" + setup + "\n" + section + REPORT
        with tempfile.TemporaryDirectory() as directory:
            script = Path(directory) / "swap.ps1"
            script.write_text(program, encoding="utf-8-sig")
            path = str(script)
            if shutil.which("wslpath"):
                path = subprocess.check_output(["wslpath", "-w", path], text=True).strip()
            # Under WSL a Windows program sometimes does not start at all.
            for _ in range(3):
                result = subprocess.run(
                    [POWERSHELL, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", path],
                    capture_output=True, timeout=120)
                out = (result.stdout + result.stderr).decode("utf-8", "replace").replace("\r\n", "\n")
                if "FILE version: " in out:
                    break
        return out

    def assert_files(self, out, provider, tool, version):
        self.assertIn("FILE urnetwork.exe: %s\n" % provider, out, out)
        self.assertIn("FILE urnet-tools.exe: %s\n" % tool, out, out)
        self.assertIn("FILE version: %s\n" % version, out, out)

    def test_update_replaces_both_files(self):
        out = self.swap()
        self.assert_files(out, "new provider", "new tool", "v2")
        self.assertIn("REACHED_END", out)
        self.assertIn("OLD_FILES: 0", out, out)
        self.assertNotIn("until you restart it", out)

    def test_first_install(self):
        out = self.swap("Remove-Item $Provider, $Tool")
        self.assert_files(out, "new provider", "new tool", "v2")
        self.assertIn("REACHED_END", out)

    def test_running_provider_is_replaced_and_restart_is_named(self):
        out = self.swap("$Running += Start-Old")
        self.assert_files(out, "new provider", "new tool", "v2")
        self.assertIn("until you restart it", out, out)

    def test_second_update_while_the_first_provider_still_runs(self):
        out = self.swap("$Running += Start-Old\nMove-Item $Provider \"$Provider.old\"\nSet-Content $Provider 'old provider'")
        self.assert_files(out, "new provider", "new tool", "v2")
        self.assertIn("REACHED_END", out, out)

    def test_file_that_is_busy_for_a_moment_is_tried_again(self):
        # The first move of each file is refused, as a virus scan can cause.
        out = self.swap(r'''
$script:Refused = @{}
function Move-Item {
    [CmdletBinding()] param($Path, $LiteralPath, $Destination, [switch]$Force)
    $From = "$Path$LiteralPath"
    if (-not $script:Refused[$From]) { $script:Refused[$From] = $true; Write-Error "busy: $From"; return }
    Microsoft.PowerShell.Management\Move-Item -LiteralPath $From -Destination $Destination -Force:$Force
}
''')
        self.assert_files(out, "new provider", "new tool", "v2")
        self.assertIn("REACHED_END", out, out)

    def test_locked_new_provider_keeps_the_old_one(self):
        out = self.swap("Lock-File $BinaryPath 'None'")
        self.assert_files(out, "old provider", "old tool", "v1")
        self.assertNotIn("REACHED_END", out)

    def test_locked_new_tool_keeps_the_old_one(self):
        out = self.swap("Lock-File $NewTool 'None'")
        self.assertIn("FILE urnet-tools.exe: old tool\n", out, out)
        self.assertIn("FILE version: v1\n", out, out)
        self.assertNotIn("REACHED_END", out)

    def test_locked_downloaded_tool_keeps_the_old_one(self):
        # The digest check can read the file, but the move is refused.
        out = self.swap(r'''
$Digest = (Get-FileHash $NewTool -Algorithm SHA256).Hash
$script:ToolSource = Join-Path $Root 'asset'
Move-Item $NewTool $script:ToolSource
$ReleaseInfo = [pscustomobject]@{ assets = @([pscustomobject]@{ name = 'urnet-tools-windows-amd64'; digest = "sha256:$Digest" }) }
function Download-File { param([String]$URL, [String]$Destination) Copy-Item $script:ToolSource $Destination; Lock-File $Destination 'Read' }
''')
        self.assertIn("FILE urnet-tools.exe: old tool\n", out, out)
        self.assertIn("FILE version: v1\n", out, out)
        self.assertNotIn("REACHED_END", out)

    def test_old_file_that_cannot_be_moved_is_left_in_place(self):
        out = self.swap("Lock-File $Provider 'Read'")
        self.assert_files(out, "old provider", "old tool", "v1")
        self.assertNotIn("REACHED_END", out)


if __name__ == "__main__":
    unittest.main(verbosity=2)
