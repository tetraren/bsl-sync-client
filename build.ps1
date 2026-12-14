param(
    [string] $GoExecutable = 'go',
    [string] $OutputDirectory = (Join-Path $PSScriptRoot 'dist'),
    [string] $RsrcExecutable = ''
)

$ErrorActionPreference = 'Stop'
Push-Location -LiteralPath $PSScriptRoot
$bslManifest = Join-Path $PSScriptRoot 'cmd\bslsync\manifest.syso'
$bslBuildEnv = @($env:GOOS, $env:GOARCH, $env:CGO_ENABLED)
$bslResourceOwned = $false
try {
    if (Test-Path -LiteralPath $bslManifest) {
        throw "Remove the previous manifest.syso before building."
    }
    $env:GOOS = 'windows'
    $env:GOARCH = 'amd64'
    $env:CGO_ENABLED = '0'
    $bslResourceOwned = $true
    if ($RsrcExecutable) {
        & $RsrcExecutable -arch amd64 -manifest .\cmd\bslsync\app.manifest -ico .\cmd\bslsync\app.ico -o $bslManifest
    } else {
        & $GoExecutable run github.com/akavel/rsrc@v0.10.2 -arch amd64 -manifest .\cmd\bslsync\app.manifest -ico .\cmd\bslsync\app.ico -o $bslManifest
    }
    if ($LASTEXITCODE -ne 0) { throw 'Could not embed the Windows manifest and icon.' }
    [void][IO.Directory]::CreateDirectory($OutputDirectory)
    & $GoExecutable build -mod=readonly -trimpath -ldflags '-H=windowsgui -s -w' -o (Join-Path $OutputDirectory 'BSLSyncClient.exe') .\cmd\bslsync
    if ($LASTEXITCODE -ne 0) { throw 'BSL Sync Client build failed.' }
    Copy-Item -LiteralPath (Join-Path $PSScriptRoot 'cmd\bslsync\how-to-patch.html') -Destination (Join-Path $OutputDirectory 'how-to-patch.html') -Force
    Copy-Item -LiteralPath (Join-Path $PSScriptRoot 'cmd\bslsync\how-to-connect-db.html') -Destination (Join-Path $OutputDirectory 'how-to-connect-db.html') -Force
} finally {
    $env:GOOS, $env:GOARCH, $env:CGO_ENABLED = $bslBuildEnv
    if ($bslResourceOwned -and (Test-Path -LiteralPath $bslManifest)) { Remove-Item -LiteralPath $bslManifest }
    Pop-Location
}
