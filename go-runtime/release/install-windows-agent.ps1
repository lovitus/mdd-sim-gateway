param(
    [Parameter(Mandatory = $true)]
    [ValidateSet("Preflight", "Install", "Rollback")]
    [string]$Action,
    [Parameter(Mandatory = $true)][string]$CandidateDirectory,
    [string]$InstallRoot = "$env:ProgramData\MDD\GoAgent",
    [string]$ConfigPath = "$env:ProgramData\MDD\GoAgent\config.json"
)

$ErrorActionPreference = "Stop"
$serviceName = "MddAgent"
$candidate = [IO.Path]::GetFullPath($CandidateDirectory)
$installRoot = [IO.Path]::GetFullPath($InstallRoot)
$configPath = [IO.Path]::GetFullPath($ConfigPath)
$required = @("mdd-agent.exe", "MDD Agent.exe", "mdd-call-audio-helper.exe", "mdd-local-vowifi-helper.exe", "mdd-local-vowifi-source.tar.gz", "BUILD.txt", "README.txt", "SHA256SUMS")

function Hash([string]$Path) { (Get-FileHash -Algorithm SHA256 -LiteralPath $Path).Hash.ToLowerInvariant() }
function Wait-State([string]$State, [int]$Seconds = 45) {
    if ($Seconds -le 0) { throw "service wait timeout must be positive" }
    $service = Get-Service -Name $serviceName -ErrorAction Stop
    try {
        # Bounded ServiceController wait; this still polls inside .NET, but no
        # repeated PowerShell process/service enumeration is performed here.
        $service.WaitForStatus([System.ServiceProcess.ServiceControllerStatus]$State, [TimeSpan]::FromSeconds($Seconds))
    } finally { $service.Dispose() }
}
function Get-ServiceProcess {
    $currentService = Get-CimInstance Win32_Service -Filter "Name='$serviceName'" -ErrorAction Stop
    if (-not $currentService) { throw "service identity is unavailable" }
    $servicePID = [int]$currentService.ProcessId
    if ($servicePID -eq 0) { return $null }
    try { $ownedProcess = Get-Process -Id $servicePID -ErrorAction Stop }
    catch {
        if ((Get-CimInstance Win32_Service -Filter "Name='$serviceName'" -ErrorAction Stop).ProcessId -eq 0) { return $null }
        throw
    }
    # Open the native handle before stop. Waiting on a later name/PID scan can
    # accidentally follow another Agent or a reused PID.
    try {
        $null = $ownedProcess.Handle
        $checkService = Get-CimInstance Win32_Service -Filter "Name='$serviceName'" -ErrorAction Stop
        if (-not $checkService -or [int]$checkService.ProcessId -ne $servicePID) { throw "service process identity changed" }
        return $ownedProcess
    } catch { $ownedProcess.Dispose(); throw }
}
function Wait-AgentExit($OwnedProcess, [int]$Seconds = 45) {
    if (-not $OwnedProcess) { return }
    if ($Seconds -le 0) { throw "process wait timeout must be positive" }
    # Process.WaitForExit waits on the captured process handle, not its name.
    if (-not $OwnedProcess.WaitForExit($Seconds * 1000)) { throw "owned Agent process did not exit" }
}
function Stop-ExactAgent {
    $ownedProcess = Get-ServiceProcess
    try {
        Stop-Service -Name $serviceName -ErrorAction Stop
        Wait-State "Stopped"
        Wait-AgentExit $ownedProcess
    } finally { if ($ownedProcess) { $ownedProcess.Dispose() } }
}
function Assert-RunningAgent([string]$ExpectedPath) {
    $ownedProcess = Get-ServiceProcess
    if (-not $ownedProcess) { throw "running service has no process" }
    try {
        if ((Hash $ownedProcess.Path) -ne (Hash $ExpectedPath)) { throw "running Agent hash mismatch" }
    } finally { $ownedProcess.Dispose() }
}
function Set-ServiceImagePath([string]$Value) {
    & sc.exe config $serviceName binPath= $Value | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "failed to update $serviceName ImagePath" }
}
function Assert-Candidate {
    if (-not (Test-Path -LiteralPath $candidate -PathType Container)) { throw "candidate directory is missing" }
    foreach ($name in $required) {
        if (-not (Test-Path -LiteralPath (Join-Path $candidate $name) -PathType Leaf)) { throw "candidate file is missing: $name" }
    }
    if (-not (Test-Path -LiteralPath $configPath -PathType Leaf)) { throw "Agent config is missing" }
    $manifest = Get-Content -Raw -LiteralPath (Join-Path $candidate "SHA256SUMS")
    $listed = @{}
    foreach ($line in ($manifest -split "`r?`n" | Where-Object { $_.Trim() })) {
        $parts = $line -split "\s+", 2
        if ($parts.Count -ne 2) { throw "invalid SHA256SUMS entry" }
        $rel = $parts[1].TrimStart("*") -replace '^\./', '' -replace '/', '\'
        $listed[$rel.ToLowerInvariant()] = $true
        $path = Join-Path $candidate $rel
        if (-not (Test-Path -LiteralPath $path -PathType Leaf) -or (Hash $path) -ne $parts[0].ToLowerInvariant()) { throw "candidate hash mismatch: $($parts[1])" }
    }
    foreach ($exe in Get-ChildItem -LiteralPath $candidate -Recurse -File -Filter "*.exe") {
        $rel = $exe.FullName.Substring($candidate.Length).TrimStart("\").ToLowerInvariant()
        if (-not $listed.ContainsKey($rel)) { throw "candidate executable is missing from SHA256SUMS: $rel" }
    }
}
function Assert-RollbackSafe([string]$TargetImagePath, [string]$StateDir, [string]$InspectExe = "", [switch]$PreStop) {
    if ($TargetImagePath -match '^\s*"([^"]+)"') { $targetExe = $Matches[1] }
    elseif ($TargetImagePath -match '^\s*(\S+)') { $targetExe = $Matches[1] }
    else { throw "rollback target executable could not be parsed from ImagePath" }

    $reasons = @()
    $inspectedByBinary = $false
    if ($InspectExe -and (Test-Path -LiteralPath $InspectExe -PathType Leaf)) {
        $savedLastExit = $global:LASTEXITCODE
        $hadNativePref = Test-Path Variable:\PSNativeCommandUseErrorActionPreference
        $savedNativePref = if ($hadNativePref) { $PSNativeCommandUseErrorActionPreference } else { $false }
        try {
            $PSNativeCommandUseErrorActionPreference = $false
            $inspectArgs = @("state-has-unresolved-local", "-state-dir", $StateDir)
            if ($PreStop) { $inspectArgs += "-allow-locked-euicc-db" }
            $inspectOut = & $InspectExe @inspectArgs 2>$null
            $inspectExit = $LASTEXITCODE
            if ($inspectExit -eq 0 -and $inspectOut) {
                $inspectDoc = ($inspectOut -join "`n") | ConvertFrom-Json -ErrorAction Stop
                $inspectedByBinary = $true
                if ($inspectDoc -and $inspectDoc.unresolved -eq $true) {
                    if ($inspectDoc.reasons) {
                        foreach ($r in @($inspectDoc.reasons)) { $reasons += [string]$r }
                    } else {
                        $reasons += "durable local/eUICC state has unresolved items"
                    }
                }
            }
        } catch {
            $inspectedByBinary = $false
        } finally {
            if ($hadNativePref) { $PSNativeCommandUseErrorActionPreference = $savedNativePref }
            $global:LASTEXITCODE = $savedLastExit
        }
    }

    if (-not $inspectedByBinary) {
        $modesFile = Join-Path $StateDir "reader-modes.json"
        if (Test-Path -LiteralPath $modesFile -PathType Leaf) {
            try {
                $modesDoc = Get-Content -Raw -LiteralPath $modesFile | ConvertFrom-Json -ErrorAction Stop
                if ($modesDoc -and $modesDoc.readers) {
                    foreach ($prop in $modesDoc.readers.PSObject.Properties) {
                        $mode = [string]$prop.Value.mode
                        if ($mode -and $mode -ne "shared") {
                            $reasons += "reader '$($prop.Name)' is in mode '$mode'"
                        }
                    }
                }
            } catch {
                $reasons += "reader-modes.json is unreadable"
            }
        }
        $leasesFile = Join-Path $StateDir "local-call-leases.json"
        if (Test-Path -LiteralPath $leasesFile -PathType Leaf) {
            try {
                $leasesDoc = Get-Content -Raw -LiteralPath $leasesFile | ConvertFrom-Json -ErrorAction Stop
                if ($leasesDoc -and $leasesDoc.leases) {
                    foreach ($prop in $leasesDoc.leases.PSObject.Properties) {
                        $leaseState = [string]$prop.Value.state
                        if ($leaseState -in @("active", "uncertain")) {
                            $reasons += "local call lease '$($prop.Name)' is '$leaseState'"
                        }
                    }
                }
            } catch {
                $reasons += "local-call-leases.json is unreadable"
            }
        }
        $deletionsFile = Join-Path $StateDir "local-esim-deletions.json"
        if (Test-Path -LiteralPath $deletionsFile -PathType Leaf) {
            try {
                $delsDoc = Get-Content -Raw -LiteralPath $deletionsFile | ConvertFrom-Json -ErrorAction Stop
                if ($delsDoc -and $delsDoc.deletions) {
                    foreach ($prop in $delsDoc.deletions.PSObject.Properties) {
                        $delState = [string]$prop.Value.state
                        $notifs = @($prop.Value.notifications)
                        if ($delState -in @("pending", "unknown") -or $notifs.Count -eq 0) {
                            $reasons += "local eSIM deletion '$($prop.Name)' is unresolved ('$delState')"
                        }
                    }
                }
            } catch {
                $reasons += "local-esim-deletions.json is unreadable"
            }
        }
        $downloadsFile = Join-Path $StateDir "euicc-downloads.db"
        if (Test-Path -LiteralPath $downloadsFile -PathType Leaf) {
            $reasons += "euicc-downloads.db present and unresolved eUICC download state could not be verified"
        }
    }
    if ($reasons.Count -eq 0) { return }

    $supported = $false
    if (Test-Path -LiteralPath $targetExe -PathType Leaf) {
        $savedLastExit = $global:LASTEXITCODE
        $hadNativePref = Test-Path Variable:\PSNativeCommandUseErrorActionPreference
        $savedNativePref = if ($hadNativePref) { $PSNativeCommandUseErrorActionPreference } else { $false }
        try {
            $PSNativeCommandUseErrorActionPreference = $false
            $capOutput = & $targetExe capabilities 2>$null
            $capExit = $LASTEXITCODE
            if ($capExit -eq 0 -and $capOutput) {
                $caps = ($capOutput -join "`n") | ConvertFrom-Json -ErrorAction Stop
                if ($caps -and $caps.reader_modes -eq $true -and $caps.euicc_downloads -eq $true) { $supported = $true }
            }
        } catch {
            $supported = $false
        } finally {
            if ($hadNativePref) { $PSNativeCommandUseErrorActionPreference = $savedNativePref }
            $global:LASTEXITCODE = $savedLastExit
        }
    }
    if (-not $supported) {
        throw "rollback refused: target binary lacks local reader-mode/eUICC-download support while durable local state exists ($($reasons -join '; ')); resolve local eSIM/reader state first"
    }
}
function Assert-ReleaseMatchesCandidate([string]$ReleaseDirectory) {
    $expectedFiles = @(Get-ChildItem -LiteralPath $candidate -Recurse -File | ForEach-Object {
        $_.FullName.Substring($candidate.Length).TrimStart("\")
    } | Sort-Object)
    $actualFiles = @(Get-ChildItem -LiteralPath $ReleaseDirectory -Recurse -File | ForEach-Object {
        $_.FullName.Substring($ReleaseDirectory.Length).TrimStart("\")
    } | Sort-Object)
    if (Compare-Object $expectedFiles $actualFiles) { throw "release file set does not match candidate" }
    foreach ($name in $expectedFiles) {
        if ((Hash (Join-Path $ReleaseDirectory $name)) -ne (Hash (Join-Path $candidate $name))) {
            throw "release file hash mismatch: $name"
        }
    }
}

Assert-Candidate
$build = (Get-Content -LiteralPath (Join-Path $candidate "BUILD.txt") | Where-Object { $_ -match "^source_revision=" }) -replace "^source_revision=", ""
if (-not $build -or $build -notmatch "^[0-9a-f]{40}$") { throw "candidate source revision is missing" }
if ($Action -eq "Preflight") {
    [pscustomobject]@{ status = "preflight_ok"; source_revision = $build; agent_sha256 = Hash (Join-Path $candidate "mdd-agent.exe") } | ConvertTo-Json -Compress
    exit 0
}

$recordRoot = Join-Path $installRoot "deploy-records"
New-Item -ItemType Directory -Force -Path $recordRoot | Out-Null
$record = Join-Path $recordRoot $build

if ($Action -eq "Rollback") {
    $previousImagePathFile = Join-Path $record "previous-image-path.txt"
    if (-not (Test-Path -LiteralPath $previousImagePathFile -PathType Leaf)) { throw "rollback ImagePath receipt is missing" }
    $previousImagePath = (Get-Content -Raw -LiteralPath $previousImagePathFile).Trim()
    if (-not $previousImagePath) { throw "rollback ImagePath receipt is empty" }
    $stateDir = Join-Path (Split-Path -Parent $configPath) "state"
    $inspectExe = Join-Path $candidate "mdd-agent.exe"
    Assert-RollbackSafe $previousImagePath $stateDir $inspectExe -PreStop
    Stop-ExactAgent
    # Re-run full durability preflight AFTER stopping the active candidate and BEFORE mutating ImagePath.
    try {
        Assert-RollbackSafe $previousImagePath $stateDir $inspectExe
    } catch {
        $preflightFailure = $_.Exception.Message
        try {
            Start-Service -Name $serviceName
            Wait-State "Running"
        } catch {
            throw "rollback refused after stop and failed to restore running service ($($_.Exception.Message)): $preflightFailure"
        }
        throw $preflightFailure
    }
    Set-ServiceImagePath $previousImagePath
    Start-Service -Name $serviceName
    Wait-State "Running"
    [pscustomobject]@{ status = "rolled_back"; source_revision = $build } | ConvertTo-Json -Compress
    exit 0
}

$release = Join-Path $installRoot ("releases\" + $build)
if (Test-Path -LiteralPath $release) {
    Assert-ReleaseMatchesCandidate $release
}
$current = (Get-CimInstance Win32_Service -Filter "Name='$serviceName'").PathName
if (-not $current) { throw "current service ImagePath is unavailable" }
New-Item -ItemType Directory -Force -Path $release, $record | Out-Null
$previousImagePathFile = Join-Path $record "previous-image-path.txt"
if (Test-Path -LiteralPath $previousImagePathFile -PathType Leaf) {
    $recordedImagePath = (Get-Content -Raw -LiteralPath $previousImagePathFile).Trim()
    if (-not $recordedImagePath) { throw "recorded rollback ImagePath is empty" }
} elseif ($current -match [regex]::Escape($release)) {
    throw "active release has no rollback ImagePath receipt"
} else {
    Set-Content -LiteralPath $previousImagePathFile -Value $current -NoNewline
}
foreach ($item in Get-ChildItem -LiteralPath $candidate -Force) {
    Copy-Item -LiteralPath $item.FullName -Destination $release -Recurse -Force
}
Assert-ReleaseMatchesCandidate $release
Stop-ExactAgent
try {
    Set-ServiceImagePath ('"{0}" service -config "{1}"' -f (Join-Path $release "mdd-agent.exe"), $configPath)
    Start-Service -Name $serviceName
    Wait-State "Running"
    Assert-RunningAgent (Join-Path $release "mdd-agent.exe")
} catch {
    $deploymentFailure = $_.Exception.Message
    # Never replace ImagePath / restart while candidate ownership is uncertain
    # or if candidate created durable local/eUICC state incompatible with $current.
    try { Stop-ExactAgent } catch { throw "rollback blocked because candidate stop is unconfirmed: $($_.Exception.Message); deployment failure: $deploymentFailure" }
    $stateDir = Join-Path (Split-Path -Parent $configPath) "state"
    try { Assert-RollbackSafe $current $stateDir (Join-Path $release "mdd-agent.exe") } catch { throw "rollback blocked after candidate stop because durable state is incompatible with previous binary: $($_.Exception.Message); deployment failure: $deploymentFailure" }
    Set-ServiceImagePath $current
    Start-Service -Name $serviceName
    Wait-State "Running"
    throw "deployment rolled back: $deploymentFailure"
}
[pscustomobject]@{ status = "installed"; source_revision = $build; agent_sha256 = Hash (Join-Path $release "mdd-agent.exe") } | ConvertTo-Json -Compress
