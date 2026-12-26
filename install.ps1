# turbo — terminal download accelerator (Windows installer):
#   irm https://raw.githubusercontent.com/Nth-std/turbo/main/install.ps1 | iex
$ErrorActionPreference = "Stop"

$repo = if ($env:TURBO_REPO) { $env:TURBO_REPO } else { "Nth-std/turbo" }
$arch = if ($env:PROCESSOR_ARCHITECTURE -eq "ARM64") { "arm64" } else { "amd64" }
$asset = "turbo-windows-$arch.zip"
$url = "https://github.com/$repo/releases/latest/download/$asset"
$tmp = Join-Path ([IO.Path]::GetTempPath()) ("turbo-" + [Guid]::NewGuid().ToString())
New-Item -ItemType Directory -Path $tmp | Out-Null

Write-Host "==> downloading $url"
Invoke-WebRequest -UseBasicParsing -Uri $url -OutFile (Join-Path $tmp "turbo.zip")
Expand-Archive -Path (Join-Path $tmp "turbo.zip") -DestinationPath $tmp -Force
$dest = if ($env:TURBO_PREFIX) { $env:TURBO_PREFIX } else { Join-Path $env:LOCALAPPDATA "Programs\turbo" }
New-Item -ItemType Directory -Force -Path $dest | Out-Null
Copy-Item (Join-Path $tmp "turbo.exe") (Join-Path $dest "turbo.exe") -Force

$userPath = [Environment]::GetEnvironmentVariable("Path", "User")
if (($userPath -split ";") -notcontains $dest) {
    [Environment]::SetEnvironmentVariable("Path", "$userPath;$dest", "User")
    Write-Host "==> added $dest to user PATH (reopen your terminal)"
}
Write-Host "==> installed to $dest\turbo.exe"
& (Join-Path $dest "turbo.exe") version
Remove-Item $tmp -Recurse -Force

Write-Host ""
Write-Host "optional next steps:"
Write-Host "  turbo install-shims   # accelerate curl/wget for your shell and agents"
Write-Host "  turbo serve           # daemon: cache (instant repeats) + download queue"
