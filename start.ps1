$ErrorActionPreference = 'Stop'
Set-Location $PSScriptRoot
$address = if ($env:STOCKLLAMA_ADDR) { $env:STOCKLLAMA_ADDR } else { '127.0.0.1:8765' }
if ($address -notmatch '^(127\.0\.0\.1|localhost|\[::1\]):[0-9]+$') { throw 'STOCKLLAMA_ADDR must bind to 127.0.0.1, localhost, or [::1], for example 127.0.0.1:8765.' }
if ($address -match ':0+$') { throw 'STOCKLLAMA_ADDR must use a fixed port, for example 127.0.0.1:8765.' }
$appUrl = "http://$address"
try {
    $running = Invoke-RestMethod "$appUrl/health" -TimeoutSec 1
    if ($running.ready) { Start-Process $appUrl -WindowStyle Hidden; exit 0 }
} catch { }
$binary = Get-Item -LiteralPath 'bin\stockllama.exe' -ErrorAction SilentlyContinue
$sourceFiles = @(Get-ChildItem -LiteralPath $PSScriptRoot -Filter '*.go') + @(Get-Item 'go.mod','go.sum') + @(Get-ChildItem -LiteralPath 'ui' -File -Recurse)
$needsBuild = !$binary -or @($sourceFiles | Where-Object { $_.LastWriteTimeUtc -gt $binary.LastWriteTimeUtc }).Count -gt 0
if ($needsBuild) {
    $goCommand = Get-Command go -ErrorAction SilentlyContinue
    $goPath = if ($goCommand) { $goCommand.Source } else { Join-Path $PSScriptRoot '.tools\go\bin\go.exe' }
    if (!(Test-Path -LiteralPath $goPath)) { throw 'Install Go from https://go.dev/dl/, then run start.ps1 again.' }
    New-Item -ItemType Directory -Path bin -Force | Out-Null
    $env:GOCACHE = Join-Path $PSScriptRoot '.tools\cache'
    $env:GOMODCACHE = Join-Path $PSScriptRoot '.tools\mod'
    & $goPath build -trimpath -ldflags='-s -w' -o bin\stockllama.exe .
    if ($LASTEXITCODE -ne 0) { throw 'Build failed.' }
}
$appProcess = Start-Process -FilePath (Join-Path $PSScriptRoot 'bin\stockllama.exe') -WorkingDirectory $PSScriptRoot -NoNewWindow -PassThru
try {
    $ready = $false
    for ($attempt = 0; $attempt -lt 50; $attempt++) {
        if ($appProcess.HasExited) { throw 'StockLlama exited before it was ready.' }
        try { Invoke-RestMethod "$appUrl/health" -TimeoutSec 1 | Out-Null; $ready = $true; break } catch { Start-Sleep -Milliseconds 100 }
    }
    if (!$ready) { Stop-Process -Id $appProcess.Id; throw "The app did not start. Check that $address is free." }
    Write-Host "StockLlama: $appUrl - press Ctrl+C to stop."
    Start-Process $appUrl -WindowStyle Hidden
    # Ctrl+C cannot interrupt a blocking wait.
    while (!$appProcess.HasExited) { Start-Sleep -Milliseconds 200 }
} finally {
    # Ctrl+C also reaches the app. Its own shutdown can take just over 10 seconds.
    if (!$appProcess.WaitForExit(15000)) { Stop-Process -Id $appProcess.Id }
}
