param(
    [string]$Ddev = 'ddev.exe',
    [string]$Quasidock = "$PSScriptRoot/../../out/bin/quasidock.exe",
    [switch]$SkipBuild,
    [switch]$DirectOnly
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

function Invoke-Route([string]$Scheme, [string]$Hostname, [string]$Query = '', [switch]$Status) {
    $port = if ($Scheme -eq 'https') { $routerHTTPS } else { $routerHTTP }
    $arguments = @('--noproxy', '*', '--silent', '--show-error', '--max-time', '10',
        '--resolve', "${Hostname}:${port}:127.0.0.1", "${Scheme}://${Hostname}:${port}/$Query")
    if ($Scheme -eq 'https') {
        # The disposable mkcert CA has no revocation endpoint. Still verify the certificate and hostname.
        $arguments += @('--ssl-revoke-best-effort', '--cacert', (Join-Path $env:CAROOT 'rootCA.pem'))
    }
    if ($Status) { $arguments += @('--write-out', '%{http_code}', '--output', 'NUL') } else { $arguments += '--fail' }
    $deadline = [DateTime]::UtcNow.AddSeconds(15)
    do {
        $result = & curl.exe @arguments
        if ($LASTEXITCODE -eq 0 -and (!$Status -or $result -eq '404')) { return ($result -join "`n") }
        Start-Sleep -Milliseconds 300
    } while ([DateTime]::UtcNow -lt $deadline)
    throw "Unexpected response from ${Scheme}://${Hostname}:${port}: $result"
}

$server = $null
$project = Join-Path $runtime 'project'
$images = @('ddev/ddev-utilities:latest', 'ddev/ddev-dbserver-mariadb-11.8:v1.25.5', 'ddev/ddev-webserver:v1.25.5',
    'ddev/ddev-ssh-agent:v1.25.5', 'ddev/ddev-traefik-router:v1.25.5')
$saved = @{}
foreach ($name in 'QUASIDOCK_HOME', 'DOCKER_HOST', 'DOCKER_CONTEXT', 'DDEV_XDG_CONFIG_HOME', 'DDEV_NONINTERACTIVE', 'CAROOT', 'PATH') {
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
    $env:PATH = "$(Split-Path $Ddev);$env:PATH"
    $env:DDEV_XDG_CONFIG_HOME = Join-Path $runtime 'config'
    $configDir = Join-Path $env:DDEV_XDG_CONFIG_HOME 'ddev'
    New-Item -ItemType Directory -Path $configDir | Out-Null
    $globalConfig = @'
docker_buildx_version: "0.38.1"
instrumentation_opt_in: false
xhprof_mode: prepend
'@
    if ($DirectOnly) {
        $globalConfig += "`nomit_containers: [ddev-router, ddev-ssh-agent]"
    } else {
        $routerPorts = @((New-LoopbackListener), (New-LoopbackListener), (New-LoopbackListener))
        $routerHTTP, $routerHTTPS, $monitor = $routerPorts | ForEach-Object { $_.LocalEndpoint.Port }
        $routerPorts | ForEach-Object { $_.Stop() }
        $globalConfig += "`nrouter_http_port: `"$routerHTTP`"`nrouter_https_port: `"$routerHTTPS`"`ntraefik_monitor_port: `"$monitor`""
        Copy-Item "$repo/recipes/ddev/router-compose.quasidock.yaml", "$repo/recipes/ddev/ssh-auth-compose.quasidock.yaml" $configDir
        $env:CAROOT = Join-Path $runtime 'ca'
        Invoke-Checked (Get-Command mkcert.exe).Source @('-cert-file', (Join-Path $runtime 'bootstrap.crt'), '-key-file', (Join-Path $runtime 'bootstrap.key'), 'localhost')
    }
    $globalConfig | Set-Content -Encoding ascii (Join-Path $configDir 'global_config.yaml')

    $ready = Join-Path $work 'engine.ready'
    $server = Start-Process $Quasidock -ArgumentList @('serve', '-H', $env:DOCKER_HOST, '--verbose') -RedirectStandardOutput $ready -RedirectStandardError $log -WindowStyle Hidden -PassThru
    $deadline = [DateTime]::UtcNow.AddSeconds(15)
    while (-not (Select-String -Path $ready -SimpleMatch $env:DOCKER_HOST -Quiet)) {
        if ($server.HasExited -or [DateTime]::UtcNow -ge $deadline) { throw 'The QuasiDock named pipe did not start' }
        Start-Sleep -Milliseconds 100
    }

    Copy-Item "$PSScriptRoot/project" $project -Recurse
    if ($DirectOnly) { Remove-Item -LiteralPath "$project/.ddev/docker-compose.ssh-agent.quasidock.yaml" }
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
    if (!$DirectOnly) {
        $hostname = "$site.ddev.site"
        foreach ($scheme in 'http', 'https') {
            if ((Invoke-Route $scheme $hostname) -cne 'persistent-row') { throw "Incorrect $scheme project response" }
        }
        $keyFile = Join-Path $runtime 'test key'
        $keygen = (Get-Command ssh-keygen.exe).Source
        $keyProcess = Start-Process $keygen -ArgumentList @('-q', '-t', 'ed25519', '-N', '""', '-f', ('"{0}"' -f $keyFile)) -WindowStyle Hidden -Wait -PassThru
        if ($keyProcess.ExitCode -ne 0) { throw "ssh-keygen exited with $($keyProcess.ExitCode)" }
        $keyHash = (Get-FileHash -LiteralPath $keyFile).Hash
        Copy-Item -LiteralPath "$keyFile.pub" -Destination "$project/testkey.pub"
        Invoke-Checked $Ddev @('auth', 'ssh', '-f', $keyFile)
        $fingerprint = (Invoke-Checked $keygen @('-lf', "$keyFile.pub")).Split(' ')[1]
        $identities = Invoke-Checked $Ddev @('exec', 'ssh-add', '-l') | Out-String
        if (!$identities.Contains($fingerprint)) { throw 'The web container cannot see the loaded key' }
        Invoke-Checked $Ddev @('exec', 'ssh', '-V')
        Invoke-Checked $Ddev @('exec', 'ssh-add', '-T', '/var/www/html/testkey.pub')
        if ((Get-FileHash -LiteralPath $keyFile).Hash -ne $keyHash) { throw 'DDEV changed the host private key' }

        $badKey = Join-Path $runtime 'badkey'
        '-----BEGIN OPENSSH PRIVATE KEY-----' | Set-Content -LiteralPath $badKey -Encoding ascii
        $badHash = (Get-FileHash -LiteralPath $badKey).Hash
        Assert-CommandFails 'failed|error' $Ddev @('auth', 'ssh', '-f', $badKey)
        if ((Get-FileHash -LiteralPath $badKey).Hash -ne $badHash) { throw 'DDEV changed the invalid key file' }
        if ((Invoke-Checked $Quasidock @('ps', '-a') | Out-String) -match 'ddev-ssh-auth-') {
            throw 'DDEV left behind a key-loading helper container'
        }

        $other = "$site-other"
        $otherProject = Join-Path $runtime 'other-project'
        Copy-Item "$PSScriptRoot/project" $otherProject -Recurse
        $otherHTTP = New-LoopbackListener
        $otherDB = New-LoopbackListener
        try {
            $otherHTTPPort = $otherHTTP.LocalEndpoint.Port
            $otherDBPort = $otherDB.LocalEndpoint.Port
            $otherConfig = Join-Path $otherProject '.ddev/config.yaml'
            (Get-Content -Raw $otherConfig).Replace('name: quasidock-ddev', "name: $other").Replace('18080', "$otherHTTPPort").Replace('13306', "$otherDBPort") |
                Set-Content -Encoding ascii $otherConfig
        } finally {
            $otherHTTP.Stop()
            $otherDB.Stop()
        }
        Invoke-Checked $Quasidock @('tag', 'ddev/ddev-webserver:v1.25.5', "ddev/ddev-webserver:v1.25.5-$other-built")
        Push-Location $otherProject
        try {
            Invoke-Checked $Ddev @('start', '-y')
            if ((Invoke-Route 'https' "$other.ddev.site" '?seed=1') -cne 'persistent-row') { throw 'The second project could not use the shared router' }
            Invoke-Checked $Ddev @('stop')
        } finally {
            Pop-Location
        }
        $null = Invoke-Route 'http' "$other.ddev.site" -Status
        if ((Invoke-Route 'https' $hostname) -cne 'persistent-row') { throw 'Stopping a second project interrupted the first project' }
    }
    Invoke-Checked $Ddev @('restart', '-y')
    Assert-Row
    if (!$DirectOnly) {
        Invoke-Checked $Ddev @('poweroff')
        Invoke-Checked $Ddev @('start', '-y')
        Assert-CommandFails 'no identities' $Ddev @('exec', 'ssh-add', '-l')
    }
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
    if (!$DirectOnly -and $server -and !$server.HasExited) {
        & $Quasidock logs ddev-router 2>&1 | Out-Host
    }
    throw
} finally {
    if (!$DirectOnly -and $server -and !$server.HasExited -and (Test-Path $project)) {
        & $Ddev poweroff 2>&1 | Out-Host
    }
    if ($server -and -not $server.HasExited) {
        Stop-Process -Id $server.Id
        $server.WaitForExit()
    }
    foreach ($secret in 'test key', 'badkey', 'bootstrap.key', 'ca/rootCA-key.pem') {
        Remove-Item -LiteralPath (Join-Path $runtime $secret) -Force -ErrorAction SilentlyContinue
    }
    Pop-Location
    foreach ($name in $saved.Keys) {
        [Environment]::SetEnvironmentVariable($name, $saved[$name])
    }
}
