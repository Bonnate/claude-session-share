#requires -Version 5.1
# Builds dist\ (Windows exe, mac arm64/intel, launcher, USAGE.txt), ..\ClaudeSessionMove.zip and ..\ClaudeSessionMove.exe
$ErrorActionPreference = 'Stop'
$go = 'C:\Program Files\Go\bin\go.exe'
if (-not (Test-Path $go)) { $go = (Get-Command go).Source }
$here = Split-Path -Parent $MyInvocation.MyCommand.Path
$dist = Join-Path $here 'dist'
$zip  = Join-Path (Split-Path -Parent $here) 'ClaudeSessionMove.zip'
$utf8 = New-Object System.Text.UTF8Encoding($false)
Push-Location $here
try {
  if (Test-Path $dist) { Remove-Item -LiteralPath $dist -Recurse -Force }
  New-Item -ItemType Directory -Force -Path $dist | Out-Null

  & $go vet ./...;  if ($LASTEXITCODE) { throw 'go vet failed' }
  & $go test ./...; if ($LASTEXITCODE) { throw 'go test failed' }

  $env:CGO_ENABLED = '0'
  $targets = @(
    @{ os = 'windows'; arch = 'amd64'; out = 'ClaudeSessionMove.exe';       flags = '-s -w -H windowsgui' },
    @{ os = 'darwin';  arch = 'arm64'; out = 'ClaudeSessionMove-mac-arm64'; flags = '-s -w' },
    @{ os = 'darwin';  arch = 'amd64'; out = 'ClaudeSessionMove-mac-intel'; flags = '-s -w' }
  )
  foreach ($t in $targets) {
    $env:GOOS = $t.os; $env:GOARCH = $t.arch
    & $go build -trimpath -ldflags $t.flags -o (Join-Path $dist $t.out) .
    if ($LASTEXITCODE) { throw "build failed: $($t.out)" }
    Write-Host "built $($t.out)"
  }
  Remove-Item Env:GOOS, Env:GOARCH

  $cmd = @'
#!/bin/bash
cd "$(dirname "$0")" || exit 1
case "$(uname -m)" in
  arm64) BIN=ClaudeSessionMove-mac-arm64 ;;
  *)     BIN=ClaudeSessionMove-mac-intel ;;
esac
xattr -d com.apple.quarantine ClaudeSessionMove-mac-arm64 ClaudeSessionMove-mac-intel ClaudeSessionMove.command 2>/dev/null
chmod +x ClaudeSessionMove-mac-arm64 ClaudeSessionMove-mac-intel 2>/dev/null
nohup "./$BIN" >/dev/null 2>&1 &
disown 2>/dev/null
exit 0
'@
  [System.IO.File]::WriteAllText((Join-Path $dist 'ClaudeSessionMove.command'), ($cmd -replace "`r`n", "`n"), $utf8)

  $help = @'
Claude Session Move

Windows
 1. Double-click ClaudeSessionMove.exe
 2. A browser window opens. Closing it or pressing Quit also ends the program

Mac
 1. Double-click ClaudeSessionMove.command
 2. If blocked, right-click > Open
 3. Permission error: run chmod +x ClaudeSessionMove.command in Terminal, then try again

Safeguards
 - A session id that To already has with different content is not overwritten. The default is to import it as a new session (title ends with (imported)). Overwrite is chosen per row, and only when From is newer
 - A session of the logged-in account that changed within the last 10 minutes is not touched
 - Remove from From: only after the To copy is verified
 - Move house: review the list to be removed and type its count; sessions active within 24 hours must be checked one by one
 - Every action is logged to move.log
 - Undo button: pick a backed-up run and restore it. Nothing is deleted (deletion marks go to the trash)

Account names, log, backups: ClaudeSessionMove in the settings folder (Windows %APPDATA%, Mac ~/Library/Application Support)
Deleted accounts and old backups: moved to the trash (Windows C:\TRASH\claude-session-move)
'@
  [System.IO.File]::WriteAllText((Join-Path $dist 'USAGE.txt'), ($help -replace "`r`n", "`n").Replace("`n", "`r`n"), (New-Object System.Text.UTF8Encoding($true)))

  if (Test-Path $zip) { Remove-Item -LiteralPath $zip -Force }
  & $go run ./tools/zip $zip $dist; if ($LASTEXITCODE) { throw 'zip failed' }
  Write-Host "zip: $zip"

  # top-level exe (used by the account tray and double-click); fails if the GUI is running from it
  $topExe = Join-Path (Split-Path -Parent $here) 'ClaudeSessionMove.exe'
  Copy-Item -LiteralPath (Join-Path $dist 'ClaudeSessionMove.exe') -Destination $topExe -Force
  Write-Host "exe: $topExe"
} finally { Pop-Location }
