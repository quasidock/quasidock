param(
    [string]$Ddev = 'ddev.exe',
    [string]$Quasidock = "$PSScriptRoot/../../out/bin/quasidock.exe",
    [switch]$SkipBuild,
    [switch]$DirectOnly,
    [ValidateSet('all', 'mariadb:11.8', 'postgres:18', 'postgres:17')]
    [string]$Database = 'all'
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

function Get-ProjectHttpPort([string]$Name) {
    $binding = Invoke-Checked $Quasidock @('port', "ddev-$Name-web", '80')
    if ($binding -notmatch '^127\.0\.0\.1:(\d+)$') {
        throw "Expected a published loopback web port for $Name, got $binding"
    }
    return [int]$Matches[1]
}

function Assert-Row([string]$Query = '', [string]$Name = $site) {
    $httpPort = Get-ProjectHttpPort $Name
    $response = Invoke-WebRequest -UseBasicParsing -Uri "http://127.0.0.1:$httpPort/$Query" -TimeoutSec 10
    if ($response.Content.Trim() -cne $Name) {
        throw "PHP did not return the expected SQL row for $Name"
    }
}

function Assert-CommandFails([string]$Pattern, [string]$Program, [string[]]$Arguments) {
    $ErrorActionPreference = 'Continue'
    $output = & $Program @Arguments 2>&1 | Out-String
    if ($LASTEXITCODE -eq 0 -or $output -notmatch $Pattern) {
        throw "Expected failure matching $Pattern. Output was $output"
    }
}

function Invoke-Route([string]$Scheme, [string]$Hostname, [string]$Query = '', [switch]$Status, [int]$Port) {
    if (!$Port) { $port = if ($Scheme -eq 'https') { $routerHTTPS } else { $routerHTTP } }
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

function Get-ProfileIds([string]$Name, [string]$DbType = 'mariadb') {
    if ($DbType -eq 'postgres') {
        $sql = "SELECT id FROM results WHERE url LIKE '%/profile.php?site=$Name' AND main_wt > 0 AND main_pmu > 0 AND profile LIKE '%quasidockProfileProbe%'"
        return Invoke-Checked $Quasidock @('exec', "ddev-$Name-db", 'psql', '-U', 'db', '-d', 'xhgui', '-XAt', '-c', $sql)
    }
    $sql = "SELECT id FROM xhgui.results WHERE url LIKE '%/profile.php?site=$Name' AND main_wt > 0 AND main_pmu > 0 AND profile LIKE '%quasidockProfileProbe%'"
    Invoke-Checked $Quasidock @('exec', "ddev-$Name-db", 'mariadb', '-udb', '-pdb', '-BN', '-e', $sql)
}

function Assert-Profiling([string]$Name, [string]$DbType = 'mariadb') {
    $before = Invoke-Checked $Ddev @('xhgui', 'status') | Out-String
    if ($before -notmatch 'XHProf is disabled') { throw "Expected profiling off initially. $before" }
    Invoke-Checked $Ddev @('xhgui', 'on') | Out-Host
    $status = Invoke-Checked $Ddev @('xhgui', 'status') | Out-String
    if ($status -notmatch 'XHProf is enabled' -or $status -notmatch 'XHGui service is running') {
        throw "DDEV did not enable profiling. $status"
    }
    $port = Get-ProjectHttpPort $Name
    $url = "http://127.0.0.1:$port/profile.php?site=$Name"
    if ((Invoke-WebRequest -UseBasicParsing -Uri $url -TimeoutSec 10).Content.Trim() -cne $Name) {
        throw 'Profiling changed the application response'
    }
    # The profiler finishes the FastCGI response before uploading.
    $deadline = [DateTime]::UtcNow.AddSeconds(20)
    do {
        $ids = @(Get-ProfileIds $Name $DbType)
        if ($ids.Count) { break }
        Start-Sleep -Milliseconds 300
    } while ([DateTime]::UtcNow -lt $deadline)
    if ($ids.Count -ne 1 -or $ids[0] -notmatch '^[0-9a-f]{24}$') { throw "Missing or duplicate profile for $Name" }

    $binding = @(Invoke-Checked $Quasidock @('port', "ddev-$Name-xhgui", '80'))[0]
    if ($binding -notmatch '^127\.0\.0\.1:\d+$') { throw "Invalid XHGui binding $binding" }
    $detail = Invoke-WebRequest -UseBasicParsing -Uri "http://$binding/run/view?id=$($ids[0])" -TimeoutSec 10
    if ($detail.Content -notmatch 'quasidockProfileProbe') { throw 'XHGui did not render the recorded function' }
    if ($DirectOnly) {
        if ($status -notmatch ":${directXHGuiPort}\b") { throw "Wrong direct XHGui URL. $status" }
        $page = Invoke-WebRequest -UseBasicParsing -Uri "http://127.0.0.1:$directXHGuiPort/" -TimeoutSec 10
        if (!$page.Content.Contains($ids[0])) { throw 'Missing profile at the direct XHGui URL' }
    } else {
        foreach ($scheme in 'http', 'https') {
            $routePort = if ($scheme -eq 'https') { $xhguiHTTPS } else { $xhguiHTTP }
            $page = Invoke-Route $scheme "$Name.ddev.site" -Port $routePort
            if (!$page.Contains($ids[0])) { throw "Missing profile on XHGui $scheme route" }
        }
    }
    Invoke-Checked $Ddev @('xhgui', 'off') | Out-Host
    if ((Invoke-Checked $Ddev @('xhgui', 'status') | Out-String) -notmatch 'XHProf is disabled') {
        throw 'XHProf stayed enabled'
    }
    $null = Invoke-WebRequest -UseBasicParsing -Uri $url -TimeoutSec 10
    if (@(Get-ProfileIds $Name $DbType).Count -ne 1) { throw 'Profiling continued after xhgui off' }
}

function Assert-Mailpit([string]$Name) {
    $httpPort = Get-ProjectHttpPort $Name
    $subject = "mailpit-smoke-$Name"
    $send = Invoke-WebRequest -UseBasicParsing -Uri "http://127.0.0.1:$httpPort/mail.php?subject=$subject" -TimeoutSec 10
    if ($send.Content.Trim() -cne 'sent') { throw "PHP mail() failed for $Name" }

    $mp = @(Invoke-Checked $Quasidock @('port', "ddev-$Name-web", '8025'))[0]
    if ($mp -notmatch '^127\.0\.0\.1:\d+$') { throw "Invalid Mailpit binding $mp" }
    $deadline = [DateTime]::UtcNow.AddSeconds(15)
    do {
        $subjects = (Invoke-RestMethod -Uri "http://$mp/api/v1/messages" -TimeoutSec 10).messages.subject
        if ($subjects -ccontains $subject) { break }
        Start-Sleep -Milliseconds 300
    } while ([DateTime]::UtcNow -lt $deadline)
    if ($subjects -cnotcontains $subject) { throw "Mailpit did not capture $subject for $Name" }
    $ui = Invoke-WebRequest -UseBasicParsing -Uri "http://$mp/" -TimeoutSec 10
    if ($ui.Content -notmatch '<title>Mailpit</title>') { throw "Direct Mailpit UI failed for $Name" }

    if (!$DirectOnly) {
        foreach ($scheme in 'http', 'https') {
            $routePort = if ($scheme -eq 'https') { $mailpitHTTPS } else { $mailpitHTTP }
            $uiRoute = Invoke-Route $scheme "$Name.ddev.site" -Port $routePort
            if ($uiRoute -notmatch '<title>Mailpit</title>') { throw "Mailpit $scheme UI route failed for $Name" }
            $apiRoute = Invoke-Route $scheme "$Name.ddev.site" 'api/v1/messages' -Port $routePort
            if ((ConvertFrom-Json -InputObject $apiRoute).messages.subject -cnotcontains $subject) {
                throw "Mailpit $scheme API route missing $subject for $Name"
            }
        }
    }
}

function Assert-EmbeddedTools {
    Invoke-Checked $Ddev @('exec', 'phive', '--version')
    Invoke-Checked $Ddev @('exec', 'yq', '--version')
    if ((Invoke-Checked $Ddev @('exec', 'bash', '-c', "printf 'a: 1\n' | yq '.a'")) -cne '1') {
        throw 'yq failed to parse YAML'
    }
    Invoke-Checked $Ddev @('exec', 'jq', '--version')
    if ((Invoke-Checked $Ddev @('exec', 'bash', '-c', 'printf ''{\042a\042:1}\n'' | jq -r ''.a''')) -cne '1') {
        throw 'jq failed to parse JSON'
    }
    Invoke-Checked $Ddev @('exec', 'mkcert', '--version')
    $caRoot = Invoke-Checked $Ddev @('exec', 'mkcert', '-CAROOT')
    if ($caRoot -notmatch 'mkcert') { throw "Unexpected mkcert CAROOT: $caRoot" }
    Invoke-Checked $Ddev @('exec', 'git', '--version')
    Invoke-Checked $Ddev @('exec', 'bash', '-c', 'rm -rf /tmp/git-smoke && mkdir -p /tmp/git-smoke && git -C /tmp/git-smoke init -q && rm -rf /tmp/git-smoke')
    # Info-ZIP's temporary archive replacement fails at low integrity. Stream the archive to the shell instead.
    $zipOut = Invoke-Checked $Ddev @('exec', 'bash', '-c', 'rm -rf /tmp/zip-smoke && mkdir -p /tmp/zip-smoke && printf ok >/tmp/zip-smoke/a.txt && (cd /tmp/zip-smoke && zip -q - a.txt >out.zip && unzip -p out.zip a.txt) && rm -rf /tmp/zip-smoke')
    if ($zipOut -cne 'ok') { throw "zip/unzip roundtrip failed: $zipOut" }
    Invoke-Checked $Ddev @('exec', 'node', '--version')
    Invoke-Checked $Ddev @('exec', 'npm', '--version')
    Invoke-Checked $Ddev @('exec', 'yarn', '--version')
    Invoke-Checked $Ddev @('exec', 'gulp', '--version')
    Invoke-Checked $Ddev @('exec', 'sqlite3', '--version')
    if ((Invoke-Checked $Ddev @('exec', 'sqlite3', ':memory:', 'select 1;')) -cne '1') {
        throw 'sqlite3 query failed'
    }
    foreach ($pg in 'psql', 'pg_dump', 'pg_dumpall', 'pg_restore', 'pg_isready') {
        Invoke-Checked $Ddev @('exec', $pg, '--version')
    }
    Invoke-Checked $Ddev @('exec', 'python', '--version')
    Invoke-Checked $Ddev @('exec', 'python3', '--version')
    Invoke-Checked $Ddev @('exec', 'gs', '--version')
}

function Assert-StandaloneXHGui([string]$Name = $site, [string]$DbType = 'mariadb') {
    # Read the same profile with the standalone recipe and an explicit PDO DSN.
    $xhguiRef = 'xhgui:0.23.7-1'
    & $Quasidock image inspect $xhguiRef *> $null
    if ($LASTEXITCODE -ne 0) {
        Invoke-Checked $Quasidock @('build', (Join-Path $repo 'recipes/xhgui.json'))
    }
    $containerPort = if ($DbType -eq 'postgres') { '5432' } else { '3306' }
    $db = Invoke-Checked $Quasidock @('port', "ddev-$Name-db", $containerPort)
    if ($db -notmatch '^127\.0\.0\.1:(\d+)$') { throw "Invalid $DbType binding $db" }
    $dsn = if ($DbType -eq 'postgres') { "pgsql:host=127.0.0.1;port=$($Matches[1]);dbname=xhgui" } else { "mysql:host=127.0.0.1;port=$($Matches[1]);dbname=xhgui" }
    $viewer = "$Name-standalone"
    Invoke-Checked $Quasidock @('run', '-d', '--name', $viewer, '-p', 'http', '-e', "XHGUI_PDO_DSN=$dsn",
        '-e', 'XHGUI_PDO_USER=db', '-e', 'XHGUI_PDO_PASS=db', '--entrypoint=xhgui', $xhguiRef, '--no-browser')
    try {
        $binding = @(Invoke-Checked $Quasidock @('port', $viewer, 'http'))[0]
        $id = @(Get-ProfileIds $Name $DbType)[0]
        $page = Invoke-Checked curl.exe @('--noproxy', '*', '-fsS', '--retry', '5', '--retry-connrefused',
            '--max-time', '10', "http://$binding/") | Out-String
        if (!$page.Contains($id)) { throw "Standalone XHGui did not read the $DbType profile" }
    } finally {
        Invoke-Checked $Quasidock @('rm', '-f', $viewer)
    }
}

function Initialize-DdevProject([string]$ProjectDir, [string]$ProjectName, [string]$DbType, [string]$DbVersion) {
    Copy-Item "$PSScriptRoot/project" $ProjectDir -Recurse
    if ($DirectOnly) { Remove-Item -LiteralPath "$ProjectDir/.ddev/docker-compose.ssh-agent.quasidock.yaml" }
    $cfgPath = Join-Path $ProjectDir '.ddev/config.yaml'
    $raw = (Get-Content -Raw $cfgPath).Replace('name: quasidock-ddev', "name: $ProjectName")
    $raw = $raw -replace 'type: mariadb\r?\n\s*version: "11\.8"', "type: $DbType`n  version: `"$DbVersion`""
    Set-Content -Encoding ascii -LiteralPath $cfgPath -Value $raw
    if ($DirectOnly) { Add-Content -Encoding ascii -LiteralPath $cfgPath "host_xhgui_port: `"$directXHGuiPort`"" }
    Invoke-Checked $Quasidock @('tag', 'ddev/ddev-webserver:v1.25.5', "ddev/ddev-webserver:v1.25.5-$ProjectName-built")
}

$server = $null
$project = Join-Path $runtime 'project'
$images = @('ddev/ddev-utilities:latest', 'ddev/ddev-dbserver-mariadb-11.8:v1.25.5', 'postgres:18', 'postgres:17',
    'ddev/ddev-webserver:v1.25.5', 'ddev/ddev-ssh-agent:v1.25.5', 'ddev/ddev-traefik-router:v1.25.5', 'ddev/ddev-xhgui:v1.25.5')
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
xhprof_mode: xhgui
'@
    if ($DirectOnly) {
        $listener = New-LoopbackListener
        $directXHGuiPort = $listener.LocalEndpoint.Port
        $listener.Stop()
        $globalConfig += "`nomit_containers: [ddev-router, ddev-ssh-agent]"
    } else {
        $routerPorts = @(1..7 | ForEach-Object { New-LoopbackListener })
        $routerHTTP, $routerHTTPS, $monitor, $xhguiHTTP, $xhguiHTTPS, $mailpitHTTP, $mailpitHTTPS = $routerPorts | ForEach-Object { $_.LocalEndpoint.Port }
        $routerPorts | ForEach-Object { $_.Stop() }
        $globalConfig += "`nxhgui_http_port: `"$xhguiHTTP`"`nxhgui_https_port: `"$xhguiHTTPS`""
        $globalConfig += "`nmailpit_http_port: `"$mailpitHTTP`"`nmailpit_https_port: `"$mailpitHTTPS`""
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

    if ($Database -in @('all', 'mariadb:11.8')) {
    Copy-Item "$PSScriptRoot/project" $project -Recurse
    if ($DirectOnly) { Remove-Item -LiteralPath "$project/.ddev/docker-compose.ssh-agent.quasidock.yaml" }
    $config = Join-Path $project '.ddev/config.yaml'
    (Get-Content -Raw $config).Replace('name: quasidock-ddev', "name: $site") | Set-Content -Encoding ascii $config
    if ($DirectOnly) { Add-Content -Encoding ascii $config "host_xhgui_port: `"$directXHGuiPort`"" }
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
    $loginHome = Invoke-Checked $Quasidock @('exec', "ddev-$site-web", 'bash', '-lc', 'printenv HOME')
    if ($loginHome -cne '/home/user') {
        throw 'The DDEV web login shell did not use the QuasiDock home directory'
    }
    Invoke-Checked $Ddev @('exec', 'test', '-w', '/home/user')

    # Exercise DDEV's stock Drush command without downloading Drupal or Drush.
    $composerBin = Join-Path $project 'vendor/bin'
    New-Item -ItemType Directory -Path $composerBin -Force | Out-Null
    $drush = @'
#!/usr/bin/env php
<?php
echo 'composer-drush ', ini_get('memory_limit'), PHP_EOL;
'@
    [IO.File]::WriteAllText((Join-Path $composerBin 'drush'), ($drush -replace "`r`n", "`n"))
    if ((Invoke-Checked $Ddev @('drush', '--version')) -cne 'composer-drush 1024M') {
        throw 'DDEV did not run the project Drush command with the expected PHP memory limit'
    }

    $null = Invoke-Checked $Ddev @('exec', 'unzip', '-v')
    Assert-EmbeddedTools
    Assert-Mailpit $site
    $composerCache = Invoke-Checked $Ddev @('exec', 'composer', 'config', '--global', 'cache-dir')
    Invoke-Checked $Ddev @('exec', 'mkdir', '-p', $composerCache)
    Invoke-Checked $Ddev @('exec', 'test', '-w', $composerCache)

    # Exercise the copy from /tmp to the project mount used by ddev composer create-project.
    Invoke-Checked $Ddev @('exec', 'mkdir', '-p', '/tmp/quasidock-composer-smoke')
    Invoke-Checked $Ddev @('exec', 'cp', '/mnt/ddev_config/config.yaml', '/tmp/quasidock-composer-smoke/.manifest')
    Invoke-Checked $Ddev @('exec', 'rsync', '-rlD', '/tmp/quasidock-composer-smoke/', '/var/www/html/.ddev/quasidock-composer-smoke/')
    $copied = Join-Path $project '.ddev/quasidock-composer-smoke/.manifest'
    if ((Get-FileHash -LiteralPath $copied).Hash -ne (Get-FileHash -LiteralPath $config).Hash) {
        throw 'The Composer project copy did not preserve the staged file'
    }

    Invoke-Checked $Quasidock @('exec', "ddev-$site-db", '/opt/ddev/bin/mariadb', '-uroot', '-proot', '--batch', '-eSELECT(1)')
    Assert-Row '?seed=1'
    Assert-Profiling $site
    Assert-StandaloneXHGui $site 'mariadb'
    Invoke-Checked $Ddev @('xhgui', 'on')
    Invoke-Checked $Ddev @('xhgui', 'off')
    Invoke-Checked $Ddev @('exec', 'bash', 'db-client.sh')
    $httpPort = Get-ProjectHttpPort $site
    $generatedImage = Invoke-WebRequest -UseBasicParsing -Uri "http://127.0.0.1:$httpPort/image-style.php" -TimeoutSec 10
    $derivative = Get-Item -LiteralPath "$project/web/sites/default/files/derivative.webp"
    if ($generatedImage.Headers['Content-Type'] -ne 'image/webp' -or $derivative.Length -eq 0) {
        throw 'PHP-FPM did not generate and serve the WebP derivative'
    }
    if ((Invoke-Checked $Ddev @('exec', 'php', 'web/index.php')) -cne $site) {
        throw 'PHP CLI could not use the generated database settings'
    }
    Invoke-Checked $Quasidock @('restart', "ddev-$site-db")
    $deadline = [DateTime]::UtcNow.AddSeconds(15)
    while ($true) {
        try {
            Assert-Row
            break
        } catch {
            if ([DateTime]::UtcNow -ge $deadline) { throw }
            Start-Sleep -Milliseconds 300
        }
    }
    if (!$DirectOnly) {
        $hostname = "$site.ddev.site"
        foreach ($scheme in 'http', 'https') {
            if ((Invoke-Route $scheme $hostname) -cne $site) { throw "Incorrect $scheme project response" }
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
        $otherConfig = Join-Path $otherProject '.ddev/config.yaml'
        (Get-Content -Raw $otherConfig).Replace('name: quasidock-ddev', "name: $other") | Set-Content -Encoding ascii $otherConfig
        Invoke-Checked $Quasidock @('tag', 'ddev/ddev-webserver:v1.25.5', "ddev/ddev-webserver:v1.25.5-$other-built")
        Push-Location $otherProject
        try {
            Invoke-Checked $Ddev @('start', '-y')
            if ((Invoke-Route 'https' "$other.ddev.site" '?seed=1') -cne $other) { throw 'The second project reached the wrong database or web service' }
            Invoke-Checked $Ddev @('exec', 'bash', 'db-client.sh')
            Assert-Mailpit $other
            $otherMp = @(Invoke-Checked $Quasidock @('port', "ddev-$other-web", '8025'))[0]
            $siteMp = @(Invoke-Checked $Quasidock @('port', "ddev-$site-web", '8025'))[0]
            if ((Invoke-RestMethod -Uri "http://$otherMp/api/v1/messages" -TimeoutSec 10).messages.subject -ccontains "mailpit-smoke-$site") {
                throw 'The second project Mailpit received the first project email'
            }
            if ((Invoke-RestMethod -Uri "http://$siteMp/api/v1/messages" -TimeoutSec 10).messages.subject -ccontains "mailpit-smoke-$other") {
                throw 'The first project Mailpit received the second project email'
            }
            Assert-Profiling $other
            if (@(Get-ProfileIds $site).Count -ne 1) { throw 'The first project lost its profile' }
            $sql = "SELECT COUNT(*) FROM xhgui.results WHERE url LIKE '%site=$site'"
            if ((Invoke-Checked $Quasidock @('exec', "ddev-$other-db", 'mariadb', '-udb', '-pdb', '-BN', '-e', $sql)) -ne '0') {
                throw 'The second project contains the first project profile'
            }
            Invoke-Checked $Ddev @('stop')
        } finally {
            Pop-Location
        }
        $null = Invoke-Route 'http' "$other.ddev.site" -Status
        if ((Invoke-Route 'https' $hostname) -cne $site) { throw 'Stopping a second project interrupted the first project' }
    }
    Invoke-Checked $Ddev @('restart', '-y')
    Assert-Row
    if (@(Get-ProfileIds $site).Count -ne 1) { throw 'DDEV restart lost the saved profile' }
    if (!$DirectOnly) {
        Invoke-Checked $Ddev @('poweroff')
        Invoke-Checked $Ddev @('start', '-y')
        Assert-CommandFails 'no identities' $Ddev @('exec', 'ssh-add', '-l')
    }
    $httpPort = Get-ProjectHttpPort $site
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
    Invoke-Checked $Ddev @('snapshot', '--name=smoke')
    $snapshot = Get-Item -LiteralPath "$project/.ddev/db_snapshots/smoke-mariadb_11.8.zst"
    if ($snapshot.Length -eq 0) { throw 'DDEV wrote an empty database snapshot' }
    Invoke-Checked $Ddev @('stop')
    }

    if ($Database -in @('all', 'postgres:18')) {
        $pgSite = "$site-pg18"
        $pgProject = Join-Path $runtime 'project-pg18'
        Initialize-DdevProject $pgProject $pgSite 'postgres' '18'
        Set-Location $pgProject
        Invoke-Checked $Ddev @('start', '-y')
        $pgRendered = Invoke-Checked $Ddev @('utility', 'compose-config') | Out-String
        if ($pgRendered -match '(?m)^\s+build:' -or $pgRendered -notmatch 'image:\s*postgres:18\b') {
            throw 'DDEV did not resolve postgres:18'
        }
        Assert-Row '?seed=1' $pgSite
        Assert-Profiling $pgSite 'postgres'
        Assert-StandaloneXHGui $pgSite 'postgres'
        Assert-Mailpit $pgSite
        Invoke-Checked $Ddev @('exec', 'bash', 'pg-client.sh')
        if ((Invoke-Checked $Ddev @('exec', 'php', 'web/index.php')) -cne $pgSite) {
            throw 'PHP CLI could not use the generated PostgreSQL settings'
        }
        Invoke-Checked $Quasidock @('restart', "ddev-$pgSite-db")
        $deadline = [DateTime]::UtcNow.AddSeconds(15)
        while ($true) {
            try {
                Assert-Row '' $pgSite
                break
            } catch {
                if ([DateTime]::UtcNow -ge $deadline) { throw }
                Start-Sleep -Milliseconds 300
            }
        }
        if (!$DirectOnly) {
            if ((Invoke-Route 'https' "$pgSite.ddev.site") -cne $pgSite) { throw 'Incorrect HTTPS PostgreSQL 18 response' }
            $pgOther = "$pgSite-other"
            $pgOtherProject = Join-Path $runtime 'project-pg18-other'
            Initialize-DdevProject $pgOtherProject $pgOther 'postgres' '18'
            Push-Location $pgOtherProject
            try {
                Invoke-Checked $Ddev @('start', '-y')
                if ((Invoke-Route 'https' "$pgOther.ddev.site" '?seed=1') -cne $pgOther) { throw 'Second PostgreSQL project reached wrong DB or web service' }
                Invoke-Checked $Ddev @('exec', 'bash', 'pg-client.sh')
                Assert-Profiling $pgOther 'postgres'
                $pgSql = "SELECT COUNT(*) FROM results WHERE url LIKE '%site=$pgSite'"
                if ((Invoke-Checked $Quasidock @('exec', "ddev-$pgOther-db", 'psql', '-U', 'db', '-d', 'xhgui', '-XAt', '-c', $pgSql)) -ne '0') {
                    throw 'Second PostgreSQL project contains first project profile'
                }
                Invoke-Checked $Ddev @('stop')
            } finally {
                Pop-Location
            }
            if ((Invoke-Route 'https' "$pgSite.ddev.site") -cne $pgSite) { throw 'Stopping second PostgreSQL project interrupted first project' }
        }
        $pgDump = Join-Path $work 'pg18.sql.gz'
        Invoke-Checked $Ddev @('export-db', "--file=$pgDump")
        Invoke-Checked $Ddev @('import-db', "--file=$pgDump")
        Assert-Row '' $pgSite
        Invoke-Checked $Ddev @('snapshot', '--name=smoke')
        $pgSnap = Get-Item -LiteralPath "$pgProject/.ddev/db_snapshots/smoke-postgres_18.zst"
        if ($pgSnap.Length -eq 0) { throw 'DDEV wrote an empty PostgreSQL 18 snapshot' }
        Invoke-Checked $Ddev @('stop')

        $pgVol = Invoke-Checked $Quasidock @('volume', 'inspect', '--format', '{{.Mountpoint}}', "$pgSite-postgres")
        $pgVerFile = Join-Path $pgVol '18/docker/PG_VERSION'
        $origPgVer = [IO.File]::ReadAllBytes($pgVerFile)
        try {
            Set-Content -LiteralPath $pgVerFile -Encoding ascii '17'
            Assert-CommandFails 'postgres:17|does not match|holds' $Ddev @('start', '-y')
        } finally {
            [IO.File]::WriteAllBytes($pgVerFile, $origPgVer)
        }
    }

    if ($Database -in @('all', 'postgres:17')) {
        $pg17Site = "$site-pg17"
        $pg17Project = Join-Path $runtime 'project-pg17'
        Initialize-DdevProject $pg17Project $pg17Site 'postgres' '17'
        Set-Location $pg17Project
        Invoke-Checked $Ddev @('start', '-y')
        $pg17Rendered = Invoke-Checked $Ddev @('utility', 'compose-config') | Out-String
        if ($pg17Rendered -match '(?m)^\s+build:' -or $pg17Rendered -notmatch 'image:\s*postgres:17\b') {
            throw 'DDEV did not resolve postgres:17'
        }
        $pg17Vol = Invoke-Checked $Quasidock @('volume', 'inspect', '--format', '{{.Mountpoint}}', "$pg17Site-postgres")
        if ((Get-Content -Raw (Join-Path $pg17Vol 'PG_VERSION')).Trim() -ne '17') {
            throw 'PostgreSQL 17 did not initialize PG_VERSION at the volume root'
        }
        Assert-Row '?seed=1' $pg17Site
        Invoke-Checked $Ddev @('exec', 'bash', 'pg-client.sh')
        if ((Invoke-Checked $Ddev @('exec', 'php', 'web/index.php')) -cne $pg17Site) {
            throw 'PHP CLI could not use the generated PostgreSQL 17 settings'
        }
        Invoke-Checked $Ddev @('snapshot', '--name=smoke17')
        $pg17Snap = Get-Item -LiteralPath "$pg17Project/.ddev/db_snapshots/smoke17-postgres_17.zst"
        if ($pg17Snap.Length -eq 0) { throw 'DDEV wrote an empty PostgreSQL 17 snapshot' }
        Invoke-Checked $Ddev @('stop')
    }
} catch {
    if (Test-Path $log) { Get-Content -Tail 100 $log | Write-Host }
    if ($server -and !$server.HasExited) {
        & {
            $ErrorActionPreference = 'Continue'
            & $Quasidock logs --tail 50 "ddev-$site-db" 2>&1 | Out-Host
            & $Quasidock logs --tail 50 "ddev-$site-web" 2>&1 | Out-Host
            & $Quasidock logs --tail 50 "ddev-$site-xhgui" 2>&1 | Out-Host
            if (!$DirectOnly) { & $Quasidock logs ddev-router 2>&1 | Out-Host }
        }
    }
    throw
} finally {
    if (!$DirectOnly -and $server -and !$server.HasExited -and (Test-Path $project)) {
        & $Ddev poweroff | Out-Host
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
