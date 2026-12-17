$ErrorActionPreference = 'Stop'
# Load function definitions only; never execute installer entry points or touch
# a real service. Exercise the actual shipped functions, not copies.
$path = Join-Path $PSScriptRoot 'install-windows-agent.ps1'
$tokens = $null; $errors = $null
$ast = [System.Management.Automation.Language.Parser]::ParseFile($path, [ref]$tokens, [ref]$errors)
if ($errors.Count) { throw ($errors | Out-String) }
foreach ($name in @('Wait-State', 'Get-ServiceProcess', 'Wait-AgentExit', 'Stop-ExactAgent', 'Assert-RunningAgent', 'Assert-RollbackSafe')) {
    $definition = $ast.FindAll({param($node) $node -is [System.Management.Automation.Language.FunctionDefinitionAst]}, $true) | Where-Object Name -eq $name
    if (@($definition).Count -ne 1) { throw "missing function: $name" }
    Invoke-Expression $definition.Extent.Text
}
function Assert($Value, [string]$Message) { if (-not $Value) { throw $Message } }
$serviceName = 'MddAgent'
$script:enumerations = 0; $script:processWaits = 0; $script:disposals = 0; $script:stops = 0
$script:pidValue = 41; $script:exitReady = $true; $script:stopFails = $false
$owned = [pscustomobject]@{ Handle = 456; Path = 'exact-owned-agent.exe' }
$owned | Add-Member ScriptMethod WaitForExit { param($Milliseconds) Assert ($Milliseconds -eq 45000) 'unbounded process wait'; $script:processWaits++; return $script:exitReady }
$owned | Add-Member ScriptMethod Dispose { $script:disposals++ }
$service = [pscustomobject]@{}
$service | Add-Member ScriptMethod WaitForStatus { param($State, $Timeout) Assert ($State -eq 'Stopped') 'unexpected wait state'; Assert ($Timeout.TotalSeconds -eq 45) 'unbounded service wait' }
$service | Add-Member ScriptMethod Dispose { }
function Get-CimInstance { [CmdletBinding()]param($ClassName, $Filter) Assert ($Filter -eq "Name='MddAgent'") 'wrong service'; return [pscustomobject]@{ ProcessId = $script:pidValue } }
function Get-Service { [CmdletBinding()]param($Name) Assert ($Name -eq 'MddAgent') 'wrong service'; return $service }
function Get-Process { [CmdletBinding()]param($Id, $Name) Assert ($Id -eq 41 -and -not $Name) 'must capture only the SCM PID'; $script:enumerations++; return $owned }
function Stop-Service { [CmdletBinding()]param($Name) $script:stops++; if ($script:stopFails) { throw 'injected-stop-failure' } }
Stop-ExactAgent
Assert ($script:enumerations -eq 1 -and $script:processWaits -eq 1 -and $script:disposals -eq 1) 'exact captured process was not waited/disposed once'
$script:exitReady = $false
try { Stop-ExactAgent; throw 'timeout accepted' } catch { Assert ($_.Exception.Message -match 'owned Agent process did not exit') 'wrong timeout error' }
Assert ($script:disposals -eq 2) 'timeout leaked captured handle'
$script:stopFails = $true
try { Stop-ExactAgent; throw 'stop error ignored' } catch { Assert ($_.Exception.Message -match 'injected-stop-failure') 'stop error swallowed' }
Assert ($script:disposals -eq 3) 'stop failure leaked process handle'
$script:pidValue = 0
Assert ($null -eq (Get-ServiceProcess)) 'stopped service must not enumerate other Agents'
Assert ($script:enumerations -eq 3) 'unexpected global process enumeration'
$source = Get-Content -Raw $path
Assert (-not ($source -match 'Get-Process -Name|Start-Sleep -Milliseconds 250')) 'retired global scan or tight polling returned'
Assert ($source.Contains('rollback blocked because candidate stop is unconfirmed')) 'rollback must fail closed on retained process ownership'
Assert ($source.Contains('rollback blocked after candidate stop because durable state is incompatible')) 'automatic failure rollback must re-check durable state after Stop-ExactAgent'
Assert (([regex]::Matches($source, 'Assert-RollbackSafe')).Count -ge 4) 'Assert-RollbackSafe must be defined and invoked pre-stop, post-stop, and on automatic failure rollback'
$rollbackTemp = Join-Path ([IO.Path]::GetTempPath()) ("mdd-rollback-test-" + [guid]::NewGuid().ToString("N"))
New-Item -ItemType Directory -Force -Path $rollbackTemp | Out-Null
try {
    $oldCmd = Join-Path $rollbackTemp 'old-agent.cmd'
    $newCmd = Join-Path $rollbackTemp 'new-agent.cmd'
    $inspectUnresolvedCmd = Join-Path $rollbackTemp 'inspect-unresolved.cmd'
    $inspectCleanCmd = Join-Path $rollbackTemp 'inspect-clean.cmd'
    $inspectFailCmd = Join-Path $rollbackTemp 'inspect-fail.cmd'
    Set-Content -LiteralPath $oldCmd -Value "@echo off`r`nexit /b 1`r`n"
    Set-Content -LiteralPath $newCmd -Value "@echo off`r`necho {`"version`":1,`"reader_modes`":true,`"euicc_downloads`":true}`r`nexit /b 0`r`n"
    Set-Content -LiteralPath $inspectUnresolvedCmd -Value "@echo off`r`necho {`"unresolved`":true,`"reasons`":[`"euicc-downloads.db has unresolved eUICC download`"]}`r`nexit /b 0`r`n"
    Set-Content -LiteralPath $inspectCleanCmd -Value "@echo off`r`necho {`"unresolved`":false,`"reasons`":[]}`r`nexit /b 0`r`n"
    Set-Content -LiteralPath $inspectFailCmd -Value "@echo off`r`nexit /b 2`r`n"

    # Exercise expected nonzero native probes under BOTH $PSNativeCommandUseErrorActionPreference=$false and $true,
    # asserting $LASTEXITCODE is preserved as 0 immediately after every call.
    foreach ($nativePref in @($false, $true)) {
        $PSNativeCommandUseErrorActionPreference = $nativePref
        $global:LASTEXITCODE = 0

        # Empty state dir -> rollback allowed even to old binary
        Assert-RollbackSafe ('"{0}" service -config "C:\cfg.json"' -f $oldCmd) $rollbackTemp
        Assert ($LASTEXITCODE -eq 0) "LASTEXITCODE leaked ($LASTEXITCODE) after empty-state check (nativePref=$nativePref)"

        # Local reader mode -> rollback to old binary must be refused (nonzero capabilities probe)
        Set-Content -LiteralPath (Join-Path $rollbackTemp 'reader-modes.json') -Value '{"version":1,"readers":{"Reader0":{"mode":"local"}}}'
        $refused = $false
        try { Assert-RollbackSafe ('"{0}" service -config "C:\cfg.json"' -f $oldCmd) $rollbackTemp } catch { if ($_.Exception.Message -match 'rollback refused: target binary lacks local reader-mode/eUICC-download support') { $refused = $true } }
        Assert $refused "rollback to legacy binary with local reader mode must be refused (nativePref=$nativePref)"
        Assert ($LASTEXITCODE -eq 0) "LASTEXITCODE leaked ($LASTEXITCODE) after nonzero capabilities probe (nativePref=$nativePref)"

        # Failing inspector probe (exit 2) falls back safely to JSON inspection and restores $LASTEXITCODE=0
        $refusedFailInspect = $false
        try { Assert-RollbackSafe ('"{0}" service -config "C:\cfg.json"' -f $oldCmd) $rollbackTemp $inspectFailCmd } catch { if ($_.Exception.Message -match 'rollback refused: target binary lacks local reader-mode/eUICC-download support') { $refusedFailInspect = $true } }
        Assert $refusedFailInspect "failing inspector probe must fall back fail-closed (nativePref=$nativePref)"
        Assert ($LASTEXITCODE -eq 0) "LASTEXITCODE leaked ($LASTEXITCODE) after nonzero inspector probe (nativePref=$nativePref)"

        # Local reader mode -> rollback to capable binary allowed
        Assert-RollbackSafe ('"{0}" service -config "C:\cfg.json"' -f $newCmd) $rollbackTemp
        Assert ($LASTEXITCODE -eq 0) "LASTEXITCODE leaked ($LASTEXITCODE) after capable-binary check (nativePref=$nativePref)"

        # Corrupt reader-modes.json -> fail closed against old binary
        Set-Content -LiteralPath (Join-Path $rollbackTemp 'reader-modes.json') -Value '{corrupt'
        $corruptRefused = $false
        try { Assert-RollbackSafe ('"{0}" service -config "C:\cfg.json"' -f $oldCmd) $rollbackTemp } catch { if ($_.Exception.Message -match 'reader-modes.json is unreadable') { $corruptRefused = $true } }
        Assert $corruptRefused "rollback with corrupt reader-modes.json must fail closed (nativePref=$nativePref)"
        Assert ($LASTEXITCODE -eq 0) "LASTEXITCODE leaked ($LASTEXITCODE) after corrupt reader-modes check (nativePref=$nativePref)"
        Remove-Item -LiteralPath (Join-Path $rollbackTemp 'reader-modes.json') -Force

        # Pending local eSIM deletion -> refused against old binary
        Set-Content -LiteralPath (Join-Path $rollbackTemp 'local-esim-deletions.json') -Value '{"version":1,"deletions":{"EID1:op1":{"state":"pending","notifications":[]}}}'
        $delRefused = $false
        try { Assert-RollbackSafe ('"{0}" service -config "C:\cfg.json"' -f $oldCmd) $rollbackTemp } catch { if ($_.Exception.Message -match 'local eSIM deletion') { $delRefused = $true } }
        Assert $delRefused "rollback with unresolved local eSIM deletion must be refused (nativePref=$nativePref)"
        Assert ($LASTEXITCODE -eq 0) "LASTEXITCODE leaked ($LASTEXITCODE) after pending deletion check (nativePref=$nativePref)"
        Remove-Item -LiteralPath (Join-Path $rollbackTemp 'local-esim-deletions.json') -Force

        # Unresolved euicc-downloads.db via inspector -> refused against old binary, allowed against capable binary
        Set-Content -LiteralPath (Join-Path $rollbackTemp 'euicc-downloads.db') -Value 'placeholder'
        $dlRefused = $false
        try { Assert-RollbackSafe ('"{0}" service -config "C:\cfg.json"' -f $oldCmd) $rollbackTemp $inspectUnresolvedCmd } catch { if ($_.Exception.Message -match 'euicc-downloads.db has unresolved eUICC download') { $dlRefused = $true } }
        Assert $dlRefused "rollback with unresolved euicc-downloads.db must be refused for legacy binary (nativePref=$nativePref)"
        Assert ($LASTEXITCODE -eq 0) "LASTEXITCODE leaked ($LASTEXITCODE) after unresolved euicc-downloads check (nativePref=$nativePref)"
        Assert-RollbackSafe ('"{0}" service -config "C:\cfg.json"' -f $newCmd) $rollbackTemp $inspectUnresolvedCmd
        Assert ($LASTEXITCODE -eq 0) "LASTEXITCODE leaked ($LASTEXITCODE) after capable euicc-downloads check (nativePref=$nativePref)"
        # Clean euicc-downloads.db via inspector -> allowed even for legacy binary
        Assert-RollbackSafe ('"{0}" service -config "C:\cfg.json"' -f $oldCmd) $rollbackTemp $inspectCleanCmd
        Assert ($LASTEXITCODE -eq 0) "LASTEXITCODE leaked ($LASTEXITCODE) after clean euicc-downloads check (nativePref=$nativePref)"
        # Present euicc-downloads.db without inspector -> fail closed against legacy binary
        $dlFailClosed = $false
        try { Assert-RollbackSafe ('"{0}" service -config "C:\cfg.json"' -f $oldCmd) $rollbackTemp } catch { if ($_.Exception.Message -match 'euicc-downloads.db present') { $dlFailClosed = $true } }
        Assert $dlFailClosed "euicc-downloads.db without inspector must fail closed for legacy binary (nativePref=$nativePref)"
        Assert ($LASTEXITCODE -eq 0) "LASTEXITCODE leaked ($LASTEXITCODE) after fallback euicc-downloads check (nativePref=$nativePref)"
        Remove-Item -LiteralPath (Join-Path $rollbackTemp 'euicc-downloads.db') -Force
    }
} finally {
    Remove-Item -LiteralPath $rollbackTemp -Recurse -Force -ErrorAction SilentlyContinue
}
Write-Output 'Actual deployment wait functions and rollback guard: exact SCM PID, bounded native process wait, disposal, failed-stop protection and M9/euicc-downloads rollback guard passed'
