#!/usr/bin/env pwsh
# Author: full-bars (GitHub), onlyinthe707 / "mesocyclone" (Discord)
# Based on: Ar Rakin, Ryan Mello (original)
# urnet-tools -- URnetwork provider manager (also acts as an installation script)
# GitHub: <https://github.com/full-bars/urnetwork-3.23-fix>

param(
    [String]$Version = "latest",
    [String]$Destination = "",

    [Switch]$NoRestartDownload = $false,
    [Switch]$NoCleanup = $false,
    [Switch]$NonInteractive = $false,
    [Switch]$AddToStartup = $false
);

$Bold = ""
$Reset = ""

if ($PSStyle) {
    $Bold = $PSStyle.Bold
    $Reset = $PSStyle.Reset
}

if ($Version -contains "/" -or $Version -contains "\") {
    Write-Error "Version must not contain a forward-slash or backslash"
    exit 1
}

$OS = ""

if ($IsLinux) {
    $OS = "linux"
}
else {
    $OS = "windows"
}

if ($OS -ne "windows") {
    Write-Host "Note: This script is supposed to be used on Windows systems, support for other platforms only exist for the ease of development of the script itself."
}

if (-not $Destination) {
    if ($OS -eq "linux") {
	$Destination = Join-Path -Path $env:HOME -ChildPath ".local/share/urnetwork"
    }
    else {
	$Destination = Join-Path -Path $env:LOCALAPPDATA -ChildPath "urnetwork\provider"
    }
}

if ($OS -eq "linux") {
    $env:TEMP = "/tmp"
}

$Arch = switch ($OS) {
    "windows" {
	switch ((Get-CimInstance Win32_Processor).Architecture) {
	    9 { "amd64" }
	    12 { "arm64" }
	    default { "unsupported" }
	}
    }
    default {
	switch ((uname -m)) {
	    "x86_64" { "amd64" }
	    "aarch64" { "arm64" }
	    default { "unsupported" }
	}
    }
}

if ($Arch -eq "unsupported") {
    Write-Error "Unsupported architecture: $Arch"
    exit 1
}

function Print-Settings {
    Write-Host "Installation options:"
    Write-Host ""
    Write-Host "Version:      $Version"
    Write-Host "Destination:  $Destination"
    Write-Host "OS:           $OS"
    Write-Host "Architecture: $Arch"
    Write-Host ""
}

function Download-File {
    param(
	[String]$URL,
	[String]$Destination
    );

    Write-Host "Downloading $URL => $Destination"

    if ($OS -ne "linux") {
	try {
	    Start-BitsTransfer -Source $URL -Destination $Destination

	    if ($?) {
		return
	    }
	}
	catch {}

	Write-Host "Download via BITS failed. Falling back to using a normal web request"
    }
    
    Invoke-WebRequest -Uri $URL -OutFile $Destination
}

function Get-Path {
    return [Environment]::GetEnvironmentVariable("PATH", [System.EnvironmentVariableTarget]::User)
}

function Set-Path {
    param (
        [Parameter(Mandatory = $true)]
        [String]$Value
    )

    [Environment]::SetEnvironmentVariable("PATH", $Value, [System.EnvironmentVariableTarget]::User)
}

# Move a file. A virus scan can hold a new file for a moment, so a refused move
# is tried again for a few seconds.
function Move-WithRetry {
    param(
        [String]$Source,
        [String]$Target
    );

    for ($Try = 1; ; $Try++) {
        try {
            Move-Item -LiteralPath $Source -Destination $Target -ErrorAction Stop
            return
        }
        catch {
            if ($Try -ge 5) { throw }
        }
        Start-Sleep -Seconds 1
    }
}

# Put a new file in place of an installed one. Windows does not delete or
# overwrite a running program, but it can rename it. The old file is therefore
# renamed first, and it gets its name back if the new one cannot be put in place.
# The restore is in "finally" so that it also runs after Ctrl+C.
# Returns $true when a running program still uses the old file.
function Install-File {
    param(
        [String]$Source,
        [String]$Target
    );

    $Length = (Get-Item -LiteralPath $Source -ErrorAction Stop).Length
    $Old = $null
    if (Test-Path -LiteralPath $Target) {
        # Remove what earlier updates left. A file that is still in use stays.
        foreach ($Left in @(Get-ChildItem -LiteralPath (Split-Path -Parent $Target) -Filter "$(Split-Path -Leaf $Target).old*")) {
            Remove-Item -LiteralPath $Left.FullName -Force -ErrorAction SilentlyContinue
        }
        $Old = "$Target.old"
        if (Test-Path -LiteralPath $Old) {
            $Old = "$Target.old-" + [guid]::NewGuid().ToString("N")
        }
        Move-WithRetry -Source $Target -Target $Old
    }
    $Done = $false
    try {
        Move-WithRetry -Source $Source -Target $Target
        if ((Get-Item -LiteralPath $Target -ErrorAction Stop).Length -ne $Length) {
            throw "$Target is not complete."
        }
        $Done = $true
    }
    finally {
        if (-not $Done -and $Old) {
            Remove-Item -LiteralPath $Target -Force -ErrorAction SilentlyContinue
            try { Move-WithRetry -Source $Old -Target $Target } catch {}
            if (Test-Path -LiteralPath $Old) {
                Write-Host "Could not install $Target. The old file is at $Old. Rename it back by hand."
            }
            else {
                Write-Host "Could not install $Target. The old file is back in place."
            }
        }
    }
    if (-not $Old) { return $false }
    Remove-Item -LiteralPath $Old -Force -ErrorAction SilentlyContinue
    return (Test-Path -LiteralPath $Old)
}

Print-Settings

$GithubURLBase = "https://api.github.com/repos/full-bars/urnetwork-3.23-fix"

if ($Version -eq "latest") {
    $GithubURL = "$GithubURLBase/releases/latest"
}
else {
    $GithubURL = "$GithubURLBase/releases/tags/$Version"
}

$ReleaseInfo = $null
try {
    $ReleaseInfo = Invoke-RestMethod -Uri "$GithubURL"
}
catch {}

$ReleaseVersion = $null
$ReleaseDate = $null
$DownloadURL = $null
$FileName = $null

if ($ReleaseInfo) {
    $ReleaseVersion = $ReleaseInfo.tag_name
    $ReleaseDate = $ReleaseInfo.published_at
    $OSArchAssetName = "urnetwork-provider-$ReleaseVersion-$OS-$Arch.tar.gz"
    $ReleaseAsset = $ReleaseInfo.assets | Where-Object { $_.name -eq $OSArchAssetName }
    if (-not $ReleaseAsset) {
        $ReleaseAsset = $ReleaseInfo.assets | Where-Object { $_.name -eq "urnetwork-provider-$ReleaseVersion.tar.gz" }
    }
    if (-not $ReleaseAsset) {
        $ReleaseAsset = $ReleaseInfo.assets | Where-Object { $_.name -match "^urnetwork-provider-.*\-${OS}-${Arch}\.tar\.gz$" } | Select-Object -First 1
    }
    if ($ReleaseAsset) {
        $MirrorURL = $ReleaseAsset.browser_download_url
        $FileName = $ReleaseAsset.name
        $DownloadURL = "https://dl.fullbars.xyz/releases/download/$ReleaseVersion/$FileName"
    }
}

# GitHub API failed, was rate-limited, or the release has no matching asset:
# for an explicit version we already know the tag; for "latest" fall back to
# the dl.fullbars.xyz Worker, which mirrors GitHub's latest-release tag at
# the edge. Either way, construct the download URL directly — the release
# tarball layout is fixed (urnetwork-provider-<tag>.tar.gz).
if (-not $DownloadURL) {
    if ($Version -ne "latest") {
        $ReleaseVersion = $Version
    }
    else {
        Write-Warning "GitHub API unavailable, trying dl.fullbars.xyz fallback..."
        try {
            $ReleaseVersion = (Invoke-RestMethod -Uri "https://dl.fullbars.xyz/latest-version").Trim()
        }
        catch {}
    }

    if (-not $ReleaseVersion) {
        Write-Error "Failed to fetch release information from GitHub API. Are you sure the version exists and your internet connection is working?"
        exit 1
    }

    $FileName = "urnetwork-provider-$ReleaseVersion.tar.gz"
    $DownloadURL = "https://dl.fullbars.xyz/releases/download/$ReleaseVersion/$FileName"
    $MirrorURL = "https://github.com/full-bars/urnetwork-3.23-fix/releases/download/$ReleaseVersion/$FileName"
}

function Get-AvailableBytes([string]$Path) {
    try {
        $FullPath = [IO.Path]::GetFullPath($Path)
        if (-not ('UrWin32Volume' -as [type])) {
            Add-Type -TypeDefinition @"
using System;
using System.Runtime.InteropServices;
using System.Text;
public static class UrWin32Volume {
    [DllImport("kernel32.dll", CharSet = CharSet.Unicode, SetLastError = true)]
    public static extern bool GetVolumePathName(string lpszFileName, StringBuilder lpszVolumePathName, uint cchBufferLength);
    [DllImport("kernel32.dll", CharSet = CharSet.Unicode, SetLastError = true)]
    public static extern bool GetDiskFreeSpaceEx(string lpDirectoryName, out ulong lpFreeBytesAvailable, out ulong lpTotalNumberOfBytes, out ulong lpTotalNumberOfFreeBytes);
}
"@ -ErrorAction Stop
        }
        $VolBuf = [Text.StringBuilder]::new(1024)
        $QueryPath = if ([UrWin32Volume]::GetVolumePathName($FullPath, $VolBuf, [uint32]$VolBuf.Capacity)) {
            $VolBuf.ToString()
        } else {
            $FullPath
        }
        [uint64]$Free = 0
        [uint64]$Total = 0
        [uint64]$TotalFree = 0
        if ([UrWin32Volume]::GetDiskFreeSpaceEx($QueryPath, [ref]$Free, [ref]$Total, [ref]$TotalFree)) {
            return [int64]$Free
        }
        $Root = [IO.Path]::GetPathRoot($FullPath)
        return [IO.DriveInfo]::new($Root).AvailableFreeSpace
    } catch {
        Write-Warning "Cannot measure free space at $Path"
        return $null
    }
}

function Get-DownloadBytes {
    if ($ReleaseAsset.size -match '^[1-9][0-9]{0,14}$') { return [long]$ReleaseAsset.size }
    foreach ($Url in @($DownloadURL, $MirrorURL)) {
        try {
            $Response = Invoke-WebRequest -UseBasicParsing -Method Head -Uri $Url -ErrorAction Stop
            $Length = [string]$Response.Headers['Content-Length']
            if ($Length -match '^[1-9][0-9]{0,14}$') { return [long]$Length }
        } catch { continue }
    }
    throw "Cannot determine download size for $FileName from metadata or Content-Length"
}

$AdvisoryFreeBytes = 1GB
$BinarySuffix = if ($OS -eq "windows") { ".exe" } else { "" }
$Override = if ($env:TEMP) { $env:TEMP } else { $env:TMP }
if ($Override) {
    $Candidates = @($Override)
} else {
    $Candidates = @($env:ProgramData, (Split-Path -Parent $Destination), [IO.Path]::GetTempPath()) |
        Where-Object { $_ } | Select-Object -Unique
}
$Cache = $null
if ($NoRestartDownload) {
    foreach ($Candidate in $Candidates) {
        $CandidateCache = Join-Path $Candidate $FileName
        if (Test-Path -LiteralPath $CandidateCache -PathType Leaf) {
            $Cache = $CandidateCache
            break
        }
    }
}
$Reuse = $null -ne $Cache
if (-not $Reuse) { $Compressed = Get-DownloadBytes }
$ExtractPath = $null
$Complete = $false
$Deferred = @()
try {
    :passes foreach ($Pass in 'measured', 'unknown') {
        if ($Pass -eq 'unknown') { $Candidates = $Deferred }
        foreach ($Base in $Candidates) {
            if (-not (Test-Path -LiteralPath $Base -PathType Container)) {
                Write-Warning "$Base is missing or inaccessible (download requires $Compressed bytes)"
                continue
            }
            $Trial = Join-Path $Base ("urnetwork-install-" + [guid]::NewGuid())
            try {
                $null = New-Item -ItemType Directory -Path $Trial -ErrorAction Stop
            } catch {
                Write-Warning "$Base is not writable (download requires $Compressed bytes)"
                continue
            }
            $ExtractPath = $Trial
            $Selected = $false
            try {
                if ($Reuse) {
                    $FilePath = $Cache
                } else {
                    $Before = Get-AvailableBytes $ExtractPath
                    if ($null -eq $Before -and $Pass -eq 'measured') {
                        $Deferred += $Base
                        continue
                    }
                    if ($null -ne $Before -and $Before -lt $Compressed) {
                        Write-Warning "$Base has $Before bytes available, download requires $Compressed bytes"
                        continue
                    }
                    $FilePath = Join-Path $ExtractPath 'provider.tar.gz'
                    try { Download-File -URL $DownloadURL -Destination $FilePath }
                    catch {
                        Write-Warning "Primary download failed, trying GitHub mirror..."
                        Download-File -URL $MirrorURL -Destination $FilePath
                    }
                }

                $Expected = if ($ReleaseAsset) { "$($ReleaseAsset.digest)" -replace '^sha256:', '' } else { '' }
                if ($Expected) {
                    $Actual = (Get-FileHash -Path $FilePath -Algorithm SHA256).Hash
                    if ($Actual -ne $Expected) {
                        throw "SHA-256 digest mismatch for the provider archive: expected $Expected, got $Actual. Nothing was installed."
                    }
                } else {
                    Write-Warning "No sha256 digest for the provider archive; continuing without verification"
                }

                $Listing = tar -tzvf $FilePath
                if ($LASTEXITCODE -ne 0) { throw "Cannot inspect $FilePath" }
                $Members = @{}
                [long]$Required = 0
                foreach ($Line in $Listing) {
                    if ($Line -notmatch '^-') { continue }
                    $Fields = $Line -split '\s+'
                    $Name = $Fields[-1] -replace '^\./', ''
                    if ($Name -cnotin @("provider$BinarySuffix", "$OS/$Arch/provider$BinarySuffix",
                                       "urnet-tools.exe", "$OS/$Arch/urnet-tools.exe")) { continue }
                    $Leaf = ($Name -split '/')[-1]
                    # GNU tar combines owner/group. Windows bsdtar lists both separately.
                    $Size = if ($Fields[1] -match '/') { $Fields[2] } else { $Fields[4] }
                    if ($Members.ContainsKey($Leaf) -or $Size -notmatch '^[0-9]+$') {
                        throw "Invalid or duplicate $Name in $FilePath"
                    }
                    $Required += [long]$Size
                    $Members[$Leaf] = $Fields[-1]
                }
                if (-not $Members.ContainsKey("provider$BinarySuffix")) {
                    throw "Missing provider for $OS/$Arch in $FilePath"
                }
                $Free = Get-AvailableBytes $ExtractPath
                if ($null -eq $Free -and $Pass -eq 'measured') {
                    $Deferred += $Base
                    continue
                }
                if ($null -ne $Free -and $Free -lt $Required) {
                    Write-Warning "$Base has $Free bytes available, extraction requires $Required bytes"
                    continue
                }
                if (-not $Reuse -and $null -ne $Before -and $Before -lt $AdvisoryFreeBytes) {
                    Write-Warning "Low space at $Base ($Before bytes before download, below 1 GiB), continuing"
                }
                $Names = @($Members.Values)
                tar -xzf $FilePath -C $ExtractPath @Names
                if ($LASTEXITCODE -ne 0) { throw "Failed to extract $FilePath into $ExtractPath" }
                $BinaryPath = Join-Path $ExtractPath $Members["provider$BinarySuffix"]
                if (-not (Test-Path -LiteralPath $BinaryPath -PathType Leaf) -or
                    (Get-Item -LiteralPath $BinaryPath).Length -eq 0) { throw "Invalid provider at $BinaryPath" }
                if ($NoCleanup -and -not $Reuse) {
                    $PublishCache = Join-Path $Base $FileName
                    Move-Item -LiteralPath $FilePath -Destination $PublishCache -Force
                } elseif (-not $NoCleanup -and -not $Reuse) {
                    Remove-Item -LiteralPath $FilePath -Force
                }
                $Selected = $true
                break passes
            } finally {
                if (-not $Selected) {
                    Remove-Item -LiteralPath $ExtractPath -Recurse -Force
                    $ExtractPath = $null
                }
            }
        }
    }
    if (-not $ExtractPath) {
        throw "No usable work directory. Set TEMP or TMP to a writable volume with enough space. TEMP takes precedence and the first nonempty override is binding."
    }

# The release tarballs name the binary provider<.exe> (both the flat per-arch
# tarball and the nested universal one), but the fork installs it under the
# stable documented name urnetwork<.exe> -- every consumer (the install
# quickstart, urnet-tools process discovery, the uninstaller, docs/README)
# assumes that name. Rename on install so the on-disk contract never changes.
$InstalledBinaryPath = Join-Path $Destination -ChildPath "urnetwork$BinarySuffix"
$VersionFile = Join-Path $Destination -ChildPath "version"
$InstallDateFile = Join-Path $Destination -ChildPath "date"

if (-not (Test-Path $Destination)) {
    New-Item -Path $Destination -ItemType Directory
}

Write-Host "Installing $BinaryPath => $InstalledBinaryPath"
$ProviderInUse = Install-File -Source $BinaryPath -Target $InstalledBinaryPath

# Create a provider.cmd shim so `provider` resolves in PowerShell and cmd
# without needing admin rights for symlinks. Because it invokes urnetwork.exe
# in the same directory, it survives future updates automatically.
if ($OS -eq "windows") {
    $ProviderShimMarker = "rem urnetwork-provider-shim"
    $ProviderExePath = Join-Path $Destination -ChildPath "provider.exe"
    $ProviderShimPath = Join-Path $Destination -ChildPath "provider.cmd"
    if (Test-Path $ProviderExePath) {
        Write-Warning "$ProviderExePath already exists; leaving it alone and not creating provider.cmd"
    }
    else {
        $WriteShim = $true
        if (Test-Path $ProviderShimPath) {
            $ExistingShim = Get-Content -Path $ProviderShimPath -Raw -ErrorAction SilentlyContinue
            if (-not $ExistingShim -or ($ExistingShim -notmatch [regex]::Escape($ProviderShimMarker))) {
                Write-Warning "$ProviderShimPath exists and is not an urnetwork shim; leaving it alone"
                $WriteShim = $false
            }
        }
        if ($WriteShim) {
            $ProviderShimContent = "@echo off`r`n$ProviderShimMarker`r`n`"%~dp0urnetwork.exe`" %*`r`n"
            Set-Content -Path $ProviderShimPath -Value $ProviderShimContent -Encoding Ascii -NoNewline
        }
    }
}

$InstalledToolsBinaryPath = Join-Path $Destination -ChildPath "urnet-tools.exe"

# The tool is a Go binary shipped as a standalone release asset
# (urnet-tools-windows-<arch>, v3.23.0-fix.28+). Digest-verified
# against the release API. The Go tool is self-updating
# (`urnet-tools update` refreshes its own binary).
$ToolGoInstalled = $false
$ToolAssetName = "urnet-tools-windows-$Arch"
$ToolAsset = $null
$ToolDigest = ""
if ($ReleaseInfo) {
    $ToolAsset = $ReleaseInfo.assets | Where-Object { $_.name -eq $ToolAssetName }
    if ($ToolAsset) {
        $ToolDigest = $ToolAsset.digest
    }
}

# Helper: tear down legacy PS1 updater and clean up Startup .lnk.
# Called after urnet-tools.exe is installed from any source.
$CleanupStaleUpdater = {
    # Remove any stale PS1 scripts from previous installs.
    $StalePs1 = Join-Path $Destination -ChildPath "urnet-tools.ps1"
    if (Test-Path $StalePs1) { Remove-Item -Path $StalePs1 -Force }
    $StaleUpdaterPs1 = Join-Path $Destination -ChildPath "urnetwork-updater.ps1"
    if (Test-Path $StaleUpdaterPs1) { Remove-Item -Path $StaleUpdaterPs1 -Force }

    # Read PID file and terminate legacy background updater.
    $StalePid = Join-Path $Destination -ChildPath "urnetwork-updater.pid"
    if (Test-Path $StalePid) {
        try {
            $OldPid = ([string](Get-Content -Path $StalePid -Raw)).Trim()
            if ($OldPid -match '^\d+$' -and [int]$OldPid -ne $PID) {
                $proc = Get-CimInstance Win32_Process -Filter "ProcessId = $OldPid" -ErrorAction SilentlyContinue
                if ($proc -and $proc.CommandLine -match 'urnetwork-updater') {
                    Write-Host "Terminating stale updater process (PID $OldPid, Name: $($proc.Name))"
                    Stop-Process -Id ([int]$OldPid) -Force -ErrorAction SilentlyContinue
                }
            }
        } catch {}
        Remove-Item -Path $StalePid -Force -ErrorAction SilentlyContinue
    }

    # Remove the legacy Startup .lnk files — the Go tool uses Task
    # Scheduler (schtasks /on logon) instead.
    $StartupPath = Join-Path -Path $env:APPDATA -ChildPath "Microsoft\Windows\Start Menu\Programs\Startup"
    $OldLnk = Join-Path -Path $StartupPath -ChildPath "urnetwork.lnk"
    if (Test-Path $OldLnk) { Remove-Item -Path $OldLnk -Force -ErrorAction SilentlyContinue }
    $UpdateLnk = Join-Path -Path $StartupPath -ChildPath "urnetwork-update.lnk"
    if (Test-Path $UpdateLnk) { Remove-Item -Path $UpdateLnk -Force -ErrorAction SilentlyContinue }
}

# STEP 1: Check if urnet-tools.exe was already bundled inside the
# extracted provider tarball (v3.23.0-fix.30+). This is the
# preferred path — no extra download required.
$ExtractedTool = Join-Path $ExtractPath -ChildPath "urnet-tools.exe"
if (-not (Test-Path $ExtractedTool)) {
    # Some tarballs nest binaries under <os>/<arch>/.
    $NestedTool = Join-Path $ExtractPath -ChildPath "$OS/$Arch/urnet-tools.exe"
    if (Test-Path $NestedTool) {
        $ExtractedTool = $NestedTool
    }
}

if (Test-Path $ExtractedTool) {
    Write-Host "Found urnet-tools.exe in extracted tarball ($ExtractedTool)"
    $null = Install-File -Source $ExtractedTool -Target $InstalledToolsBinaryPath
    $ToolGoInstalled = $true
    & $CleanupStaleUpdater
}

# STEP 2: Fallback — download standalone urnet-tools asset from
# dl.fullbars.xyz with GitHub releases mirror.
if (-not $ToolGoInstalled -and $ToolAsset -and $ToolDigest) {
    $ToolDownloadURL = "https://dl.fullbars.xyz/releases/download/$ReleaseVersion/$ToolAssetName"
    $ToolMirrorURL = "https://github.com/full-bars/urnetwork-3.23-fix/releases/download/$ReleaseVersion/$ToolAssetName"
    $ToolTemp = Join-Path $ExtractPath $ToolAssetName
    Write-Host "Installing Go urnet-tools binary ($ToolAssetName) via download..."
    try {
        try {
            Download-File -URL $ToolDownloadURL -Destination $ToolTemp
        } catch {
            Write-Warning "Primary tool download failed, trying GitHub mirror..."
            Download-File -URL $ToolMirrorURL -Destination $ToolTemp
        }
        $ActualHash = (Get-FileHash -Path $ToolTemp -Algorithm SHA256).Hash.ToLower()
        $ExpectedHash = $ToolDigest.ToLower()
        if ($ExpectedHash -like "sha256:*") {
            $ExpectedHash = $ExpectedHash.Substring(7)
        }
        if ($ActualHash -eq $ExpectedHash) {
            $null = Install-File -Source $ToolTemp -Target $InstalledToolsBinaryPath
            $ToolGoInstalled = $true
            & $CleanupStaleUpdater
        }
        else {
            Write-Error "Go urnet-tools digest mismatch (got $ActualHash); cannot install"
            Remove-Item -Path $ToolTemp -Force -ErrorAction SilentlyContinue
        }
    }
    catch {
        Write-Error "Failed to install Go urnet-tools: $($_.Exception.Message)"
        Remove-Item -Path $ToolTemp -Force -ErrorAction SilentlyContinue
    }
}

if (-not $ToolGoInstalled) {
    Write-Error "Failed to install Go urnet-tools binary. The provider requires urnet-tools.exe (Go binary) to manage lifecycle on Windows. Please download it manually from the release page."
    exit 1
}

Set-Content $VersionFile $ReleaseVersion
Set-Content $InstallDateFile $ReleaseDate

if ($ProviderInUse) {
    Write-Warning "The running provider keeps the old version until you restart it. Run: urnet-tools restart"
}

if ($Version -eq "latest") {
    Write-Host "Running: urnet-tools auto-update weekly"
    & $InstalledToolsBinaryPath auto-update weekly
    if (-not $?) {
        Write-Warning "auto-update enable failed (exit $LASTEXITCODE); continuing install"
    }
}
else {
    Write-Host "Not enabling auto update since a version other than 'latest' was installed."
}

if ($OS -eq "windows") {
    $CurrentPath = Get-Path
    $CurrentPathSplitted = $CurrentPath.Split(";")

    if (-not ($CurrentPathSplitted -contains $Destination)) {
	Write-Host "Adding $Destination to %PATH%"
    
	$Colon = ";";

	if ($CurrentPath -match ";$") {
            $Colon = "";
	}

	$NewPath = "$CurrentPath$Colon$Destination;"
	Set-Path -Value $NewPath

	if (-not $?) {
            Write-Error "Failed to update %PATH%"
            exit 1
	}
    }
}
else {
    Write-Host "Not updating `$PATH variable automatically -- leaving that on you"
    Write-Host "Add the following path to your `$PATH: $Destination"
}

    $Complete = $true
} finally {
    if ($ExtractPath -and (-not $Complete -or -not $NoCleanup)) {
        Remove-Item -LiteralPath $ExtractPath -Recurse -Force
    }
}

Write-Host "Installation complete! Restart your terminal or command-line for the changes to take effect."

Write-Host "$($Bold)Start in foreground:$($Reset) urnetwork provide"
Write-Host "$($Bold)Start in background:$($Reset) urnet-tools start"
Write-Host "$($Bold)Authenticate:$($Reset)        urnetwork auth"
Write-Host "$($Bold)More help:$($Reset)           urnetwork --help"

if (-not $NonInteractive) {
    $DataDir = ""

    if ($OS -eq "windows") {
	$DataDir = "$env:HOMEDRIVE$env:HOMEPATH\.urnetwork"
    }
    else {
	$DataDir = "$env:HOME/.urnetwork"
    }
    
    if (Test-Path $DataDir) {
	Write-Host "Found data directory at $DataDir"
	Write-Host "Skipping authentication"
    }
    else {
	$Answer = Read-Host "Would you like to authenticate to URnetwork now? [Y/n]"

	if ($Answer.ToLower() -eq "y") {
	    Write-Host "Authenticating now"

	    while ($true) {
		& $InstalledBinaryPath auth

		if ($?) {
		    break
		}

		Write-Host "Trying again"
	    }
	}
    }
}

if ($OS -eq "windows") {
    $Answer = "n"
    
    if ($AddToStartup) {
	$Answer = "y"
    }
    elseif (-not $NonInteractive) {
	$Answer = Read-Host "Do you want to add this service to startup? [Y/n]"
    }
    
    if ($Answer.ToLower() -eq "y") {
	# Use the Go tool's schtasks onlogon task for auto-start.
	if ($ToolGoInstalled -and (Test-Path $InstalledToolsBinaryPath)) {
	    Write-Host "Enabling auto-start via Task Scheduler (urnet-tools auto-start on)"
	    & $InstalledToolsBinaryPath auto-start on
	    if (-not $?) {
		Write-Warning "auto-start enable failed (exit $LASTEXITCODE)"
	    }
	}
    }
}
