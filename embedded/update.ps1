#Requires -Version 7.4
[CmdletBinding(DefaultParameterSetName = 'Wifi')]
param(
    [Parameter(Mandatory, Position = 0, ParameterSetName = 'Wifi')]
    [ValidatePattern('^[a-zA-Z0-9][a-zA-Z0-9.-]*$')]
    [string]$Board,

    [Parameter(Mandatory, ParameterSetName = 'Usb')]
    [ValidatePattern('^COM[0-9]+$')]
    [string]$UsbPort,

    [Parameter(Mandatory, ParameterSetName = 'Build')]
    [switch]$BuildOnly
)

$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $true
$key = Join-Path $env:LOCALAPPDATA 'Gomas\ota-signing.pem'
$tools = Join-Path $env:USERPROFILE '.espressif\python_env\idf5.5_py3.12_env\Scripts'
$secure = Join-Path $tools 'espsecure.exe'
$tool = Join-Path $tools 'esptool.exe'

if ($Board) {
    if (!(Test-Path -LiteralPath $key)) { throw "Restore the original signing key at $key." }
    $url = "http://$Board"
    $before = Invoke-RestMethod "$url/version" -NoProxy -MaximumRedirection 0 -TimeoutSec 5
    if (!$before.confirmed -or $before.slot -notin 'ota_0','ota_1') {
        throw 'Expected a Gomas board running confirmed OTA firmware.'
    }
}

function Build-GomasFirmware {
    $previous = @{}
    foreach ($name in 'PATH','LIBCLANG_PATH','CARGO_TARGET_DIR','ESP_IDF_TOOLS_INSTALL_DIR','GOMAS_WIFI_SSID','GOMAS_WIFI_PASSWORD') {
        $previous[$name] = [Environment]::GetEnvironmentVariable($name)
    }
    Push-Location -LiteralPath $PSScriptRoot
    try {
        $env:CARGO_TARGET_DIR = $target
        $env:ESP_IDF_TOOLS_INSTALL_DIR = 'global'
        $env:LIBCLANG_PATH = "$env:USERPROFILE\.rustup\toolchains\esp\xtensa-esp32-elf-clang\esp-clang\bin"
        $env:PATH = "$env:LIBCLANG_PATH;$env:PATH"
        $wifi = [IO.File]::ReadAllLines("$PSScriptRoot\wifi.txt")
        if ($wifi.Count -ne 2 -or !$wifi[0] -or !$wifi[1] -or
            [Text.Encoding]::UTF8.GetByteCount($wifi[0]) -gt 32 -or
            [Text.Encoding]::UTF8.GetByteCount($wifi[1]) -gt 64) {
            throw 'Expected the Wi-Fi name on line 1 and password on line 2 of wifi.txt.'
        }
        $env:GOMAS_WIFI_SSID, $env:GOMAS_WIFI_PASSWORD = $wifi
        cargo +esp firmware --locked
    } finally {
        foreach ($name in $previous.Keys) {
            [Environment]::SetEnvironmentVariable($name, $previous[$name])
        }
        Pop-Location
    }
}

$target = $env:CARGO_TARGET_DIR ?? 'C:\g-t'
$target = [IO.Path]::GetFullPath($target)
$release = Join-Path $target 'xtensa-esp32s3-espidf\release'
$elf = Join-Path $release 'gomas-esp32'
$image = "$elf.signed.bin"
Build-GomasFirmware
if (!(Test-Path -LiteralPath $key)) {
    [void][IO.Directory]::CreateDirectory((Split-Path -Parent $key))
    & $secure generate_signing_key --version 2 --scheme rsa3072 $key
    Write-Host "Back up this private signing key securely: $key"
}
& $tool --chip esp32s3 elf2image --flash_mode dio --flash_freq 80m --flash_size 16MB --output "$elf.bin" $elf
& $secure sign_data --version 2 --keyfile $key --output $image "$elf.bin"
& $secure verify_signature --version 2 --keyfile $key $image
if ((Get-Item -LiteralPath $image).Length -gt 4MB) { throw 'Firmware exceeds the 4 MiB slot.' }
$hash = (Get-FileHash -LiteralPath $elf -Algorithm SHA256).Hash
Write-Host "Signed $image (ELF SHA-256 $hash)"
if ($BuildOnly) { return }

if ($UsbPort) {
    # Reset only the OTA selection data. Leave NVS at 0x9000 intact.
    $empty = Join-Path $release 'otadata-empty.bin'
    [IO.File]::WriteAllBytes($empty, [byte[]](@(255) * 8192))
    & $tool --chip esp32s3 --port $UsbPort --baud 460800 write_flash --no-progress `
        0x0 "$release\bootloader.bin" 0x8000 "$release\partition-table.bin" `
        0x10000 $image 0x810000 $empty
    return
}

Write-Host "Uploading to $Board over plain HTTP. The firmware includes Wi-Fi credentials."
$result = Invoke-WebRequest "$url/ota" -Method Post -InFile $image -ContentType application/octet-stream `
    -NoProxy -MaximumRedirection 0 -TimeoutSec 140
if ($result.StatusCode -ne 202) { throw "Unexpected OTA response $($result.StatusCode)." }
Write-Host "Waiting for the new firmware to boot and confirm..."
$timer = [Diagnostics.Stopwatch]::StartNew()
while ($timer.Elapsed.TotalSeconds -lt 90) {
    Start-Sleep -Seconds 2
    try {
        $after = Invoke-RestMethod "$url/version" -NoProxy -MaximumRedirection 0 -TimeoutSec 3
    } catch { continue }
    if ($after.confirmed -and $after.sha256 -eq $hash -and $after.slot -ne $before.slot) {
        Write-Host "Confirmed Gomas $($after.version) on $Board ($($after.slot))."
        return
    }
}
throw "Could not confirm the update. Check $url/version for rollback or connectivity issues."
