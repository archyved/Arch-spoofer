# Builds dist\ArchReuploader.exe (GUI subsystem: no console window).
$ErrorActionPreference = "Stop"
Set-Location $PSScriptRoot
New-Item -ItemType Directory -Force dist | Out-Null
$env:GOOS = "windows"
$env:GOARCH = "amd64"
$env:CGO_ENABLED = "0"
go build -trimpath -ldflags "-s -w -H=windowsgui" -o dist\ArchReuploader.exe .\cmd\assetmigrator
Write-Host "OK -> dist\ArchReuploader.exe"
