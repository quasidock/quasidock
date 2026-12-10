param(
    [string]$Ddev = 'ddev.exe',
    [string]$Quasidock = "$PSScriptRoot/../../out/bin/quasidock.exe",
    [switch]$SkipBuild
)

$ErrorActionPreference = 'Stop'
$Ddev = (Get-Command $Ddev -ErrorAction Stop).Source
$Quasidock = (Resolve-Path $Quasidock).Path
$repo = (Resolve-Path "$PSScriptRoot/../..").Path
$key = [guid]::NewGuid().ToString('N').Substring(0, 12)
$site = "quasidock-ddev-$key"
$work = Join-Path $repo "out/ddev-$key"
$runtime = Join-Path ([IO.Path]::GetTempPath()) "quasidock-ddev-$key"
$log = Join-Path $work 'engine.log'
New-Item -ItemType Directory -Path $work | Out-Null
Write-Host "DDEV test directory $work"

function Invoke-Checked {
    param([string]$Program, [string[]]$Arguments)
    & $Program @Arguments
    if ($LASTEXITCODE -ne 0) {
        throw "$Program $Arguments exited with $LASTEXITCODE"
    }
}

function New-LoopbackListener {
    $listener = [System.Net.Sockets.TcpListener]::new([System.Net.IPAddress]::Loopback, 0)
    $listener.Start()
    return $listener
}

function Assert-Row([string]$Query = '') {
    $response = Invoke-WebRequest -UseBasicParsing -Uri "http://127.0.0.1:$httpPort/$Query" -TimeoutSec 10
    if ($response.Content.Trim() -cne 'persistent-row') {
        throw 'PHP did not return the expected SQL row'
    }
}

function Assert-CommandFails([string]$Pattern, [string]$Program, [string[]]$Arguments) {
    $ErrorActionPreference = 'Continue'
    $output = & $Program @Arguments 2>&1 | Out-String
    if ($LASTEXITCODE -eq 0 -or $output -notmatch $Pattern) {
        throw "Expected failure matching $Pattern. Output was $output"
    }
}

$server = $null
$project = Join-Path $runtime 'project'
$images = @('ddev/ddev-utilities:latest', 'ddev/ddev-dbserver-mariadb-11.8:v1.25.5', 'ddev/ddev-webserver:v1.25.5')
$saved = @{}
foreach ($name in 'QUASIDOCK_HOME', 'DOCKER_HOST', 'DOCKER_CONTEXT', 'DDEV_XDG_CONFIG_HOME', 'DDEV_NONINTERACTIVE') {
    $saved[$name] = [Environment]::GetEnvironmentVariable($name)
}
Push-Location $repo
try {
    $clientVersion = Invoke-Checked $Ddev @('--version')
    if ($clientVersion -ne 'ddev version v1.25.5') {
        throw "Expected stock DDEV v1.25.5, got $clientVersion"
    }
    if ($SkipBuild) {
        if (-not $env:QUASIDOCK_HOME) { throw '-SkipBuild requires QUASIDOCK_HOME with the DDEV images' }
    } else {
        $env:QUASIDOCK_HOME = Join-Path $work 'store'
        Invoke-Checked $Quasidock @('buildx', 'bake', '-f', 'recipes/ddev/docker-bake.hcl')
        $first = Invoke-Checked $Quasidock (@('image', 'inspect', '--format', '{{.Id}}') + $images)
        $firstStore = $env:QUASIDOCK_HOME
        $env:QUASIDOCK_HOME = Join-Path $work 'reproduction'
        Invoke-Checked $Quasidock @('buildx', 'bake', '-f', 'recipes/ddev/docker-bake.hcl')
        $second = Invoke-Checked $Quasidock (@('image', 'inspect', '--format', '{{.Id}}') + $images)
        if (Compare-Object @($first) @($second) -SyncWindow 0) { throw 'DDEV manifest digests differ' }
        $env:QUASIDOCK_HOME = $firstStore
    }

    New-Item -ItemType Directory -Path $runtime | Out-Null
    if (-not $SkipBuild) {
        # The repository can live on ReFS. Runtime volumes and mounts require NTFS.
        $archive = Join-Path $work 'ddev-images.tar'
        Invoke-Checked $Quasidock (@('image', 'save', '-o', $archive) + $images)
        $env:QUASIDOCK_HOME = Join-Path $runtime 'store'
        Invoke-Checked $Quasidock @('image', 'load', '-i', $archive)
    }
    $env:DOCKER_HOST = "npipe:////./pipe/quasidock_ddev_$key"
    Remove-Item Env:DOCKER_CONTEXT -ErrorAction SilentlyContinue
    $env:DDEV_NONINTERACTIVE = 'true'
    $env:DDEV_XDG_CONFIG_HOME = Join-Path $runtime 'config'
    $configDir = Join-Path $env:DDEV_XDG_CONFIG_HOME 'ddev'
    New-Item -ItemType Directory -Path $configDir | Out-Null
    @'
omit_containers: [ddev-router, ddev-ssh-agent]
docker_buildx_version: "0.38.1"
instrumentation_opt_in: false
xhprof_mode: prepend
'@ | Set-Content -Encoding ascii (Join-Path $configDir 'global_config.yaml')

    $ready = Join-Path $work 'engine.ready'
    $server = Start-Process $Quasidock -ArgumentList @('serve', '-H', $env:DOCKER_HOST, '--verbose') -RedirectStandardOutput $ready -RedirectStandardError $log -WindowStyle Hidden -PassThru
    $deadline = [DateTime]::UtcNow.AddSeconds(15)
    while (-not (Select-String -Path $ready -SimpleMatch $env:DOCKER_HOST -Quiet)) {
        if ($server.HasExited -or [DateTime]::UtcNow -ge $deadline) { throw 'The QuasiDock named pipe did not start' }
        Start-Sleep -Milliseconds 100
    }

    Copy-Item "$PSScriptRoot/project" $project -Recurse
    $http = New-LoopbackListener
    $db = New-LoopbackListener
    try {
        $httpPort = $http.LocalEndpoint.Port
        $dbPort = $db.LocalEndpoint.Port
        $config = Join-Path $project '.ddev/config.yaml'
        (Get-Content -Raw $config).Replace('name: quasidock-ddev', "name: $site").Replace('18080', "$httpPort").Replace('13306', "$dbPort") |
            Set-Content -Encoding ascii $config
    } finally {
        $http.Stop()
        $db.Stop()
    }
    # DDEV opens this project image name for its build-log diagnostic.
    Invoke-Checked $Quasidock @('tag', 'ddev/ddev-webserver:v1.25.5', "ddev/ddev-webserver:v1.25.5-$site-built")

    Set-Location $project
    Invoke-Checked $Ddev @('start', '-y')
    $rendered = Invoke-Checked $Ddev @('utility', 'compose-config') | Out-String
    if ($rendered -match '(?m)^\s+build:' -or
        $rendered -notmatch 'ddev/ddev-webserver:v1\.25\.5' -or
        $rendered -notmatch 'ddev/ddev-dbserver-mariadb-11\.8:v1\.25\.5') {
        throw 'DDEV did not resolve the prebuilt QuasiDock images'
    }
    Invoke-Checked $Ddev @('describe')
    Invoke-Checked $Ddev @('exec', 'php', '--version')
    Invoke-Checked $Ddev @('exec', 'composer', '--version')
    Invoke-Checked $Quasidock @('exec', "ddev-$site-db", '/opt/ddev/bin/mariadb', '-uroot', '-proot', '--batch', '-eSELECT(1)')
    Assert-Row '?seed=1'
    Invoke-Checked $Ddev @('restart', '-y')
    Assert-Row
    Invoke-Checked $Ddev @('stop')

    $volume = Invoke-Checked $Quasidock @('volume', 'inspect', '--format', '{{.Mountpoint}}', "$site-mariadb")
    $marker = Join-Path $volume 'db_mariadb_version.txt'
    $originalMarker = [IO.File]::ReadAllBytes($marker)
    try {
        Set-Content -LiteralPath $marker -Encoding ascii 'mariadb_10.11'
        Assert-CommandFails 'database.*(does not match|configured|mismatch)|mariadb.10\.11' $Ddev @('start', '-y')
    } finally {
        [IO.File]::WriteAllBytes($marker, $originalMarker)
    }

    $occupied = [System.Net.Sockets.TcpListener]::new([System.Net.IPAddress]::Loopback, $httpPort)
    $occupied.Server.ExclusiveAddressUse = $true
    $occupied.Start()
    try {
        Assert-CommandFails 'Winsock\s+error\s+10048' $Quasidock @('run', '--rm', '-d', '-p', "127.0.0.1:${httpPort}:80", 'ddev/ddev-webserver:v1.25.5')
    } finally {
        $occupied.Stop()
    }
    Invoke-Checked $Ddev @('start', '-y')
    Assert-Row
    Invoke-Checked $Ddev @('stop')
} catch {
    if (Test-Path $log) { Get-Content -Tail 100 $log | Write-Host }
    throw
} finally {
    if ($server -and -not $server.HasExited) {
        Stop-Process -Id $server.Id
        $server.WaitForExit()
    }
    Pop-Location
    foreach ($name in $saved.Keys) {
        [Environment]::SetEnvironmentVariable($name, $saved[$name])
    }
}
