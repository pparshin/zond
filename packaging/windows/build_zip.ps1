param(
    [string]$Version = $(if ($env:VERSION) { $env:VERSION } else { "0.1.0" }),
    [string]$Arch = $(if ($env:ARCH) { $env:ARCH } else { "amd64" }),
    [string]$OutDir = $(if ($env:OUT_DIR) { $env:OUT_DIR } else { "dist" })
)

$ErrorActionPreference = "Stop"

$Version = $Version.TrimStart("v")
$Stage = Join-Path $OutDir "zond-$Version-windows-$Arch"
$ZipPath = Join-Path $OutDir "zond-$Version-windows-$Arch.zip"
$BuildInfoPkg = "github.com/zond-app/zond/internal/buildinfo"
$UpdaterPkg = "github.com/zond-app/zond/internal/updater"

$Commit = if ($env:COMMIT) { $env:COMMIT } else {
    try { (git rev-parse --short HEAD 2>$null).Trim() } catch { "" }
}
$BuildDate = if ($env:BUILD_DATE) { $env:BUILD_DATE } else {
    try {
        $prevTZ = $env:TZ
        $env:TZ = "UTC"
        $d = (git show -s --format=%cd --date=format-local:%Y-%m-%dT%H:%M:%SZ HEAD 2>$null).Trim()
        $env:TZ = $prevTZ
        if ($d) { $d } else { (Get-Date).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ssZ") }
    } catch {
        (Get-Date).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ssZ")
    }
}

$LdFlags = "-s -w -H=windowsgui -X '$BuildInfoPkg.version=$Version' -X '$BuildInfoPkg.commit=$Commit' -X '$BuildInfoPkg.date=$BuildDate'"
if ($env:UPDATE_SIGNING_PUBLIC_KEY) {
    $LdFlags = "$LdFlags -X '$UpdaterPkg.signingPublicKey=$env:UPDATE_SIGNING_PUBLIC_KEY'"
}
if ($env:UPDATE_REPO) {
    $LdFlags = "$LdFlags -X '$UpdaterPkg.releaseRepo=$env:UPDATE_REPO'"
}
$SysoPath = Join-Path "cmd/zond" "rsrc_windows_$Arch.syso"

try {
    if (Get-Command go-winres -ErrorAction SilentlyContinue) {
        $SemverCore = if ($Version -match '^(\d+\.\d+\.\d+)') { $Matches[1] } else { "0.0.0" }
        & go-winres make `
            --in packaging/windows/winres.json `
            --out cmd/zond/rsrc `
            --arch $Arch `
            --product-version $Version `
            --file-version "$SemverCore.0"
        if ($LASTEXITCODE -ne 0) {
            throw "go-winres failed with exit code $LASTEXITCODE"
        }
    } else {
        Write-Warning "go-winres not found; building zond.exe without embedded .ico/version resource"
    }

    if (Test-Path $Stage) { Remove-Item -Recurse -Force $Stage }
    if (Test-Path $ZipPath) { Remove-Item -Force $ZipPath }
    New-Item -ItemType Directory -Force -Path $Stage | Out-Null

    $env:CGO_ENABLED = "0"
    $env:GOOS = "windows"
    $env:GOARCH = $Arch
    & go build -trimpath -ldflags="$LdFlags" -o (Join-Path $Stage "zond.exe") ./cmd/zond
    if ($LASTEXITCODE -ne 0) {
        throw "go build failed with exit code $LASTEXITCODE"
    }

    Copy-Item LICENSE, README.md -Destination $Stage
    Compress-Archive -Path $Stage -DestinationPath $ZipPath -Force
    Remove-Item -Recurse -Force $Stage

    Write-Host "Built $ZipPath"
} finally {
    if (Test-Path $SysoPath) {
        Remove-Item -Force $SysoPath
    }
}
