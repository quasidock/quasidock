<#
.SYNOPSIS
  End-to-end verification suite for the MSYS2 PHP family images
  (msys2:devel, php-cli, php-fpm, composer) and downstream Dockerfiles.
#>
param(
  [string]$QuasidockExe = '',
  [string]$StoreDir     = '',
  [switch]$SkipBuild,
  [ValidateSet('8.4-cli', '8.4-fpm', '8.5-cli', '8.5-fpm', 'composer')][string]$Stream,
  [switch]$SkipRebuildCheck
)

$ErrorActionPreference = 'Stop'

$repoRoot = (Resolve-Path (Join-Path $PSScriptRoot '..\..')).Path
if (-not $QuasidockExe) {
  $candidate = Join-Path $repoRoot 'out\bin\quasidock.exe'
  if (Test-Path $candidate) { $QuasidockExe = $candidate } else { $QuasidockExe = 'quasidock' }
}
if ($StoreDir) {
  $env:QUASIDOCK_HOME = $StoreDir
} elseif (-not $env:QUASIDOCK_HOME) {
  $env:QUASIDOCK_HOME = Join-Path $env:TEMP ('quasidock-php-test-' + [guid]::NewGuid().ToString('N').Substring(0, 8))
}

$workTemp = Join-Path $env:TEMP ('quasidock-php-work-' + [guid]::NewGuid().ToString('N').Substring(0, 8))
New-Item -ItemType Directory -Force -Path $workTemp | Out-Null

function Assert-Ok([string]$Label, [int]$ExitCode, [string]$Output = '') {
  if ($ExitCode -ne 0) {
    throw "FAILED [$Label] (exit=$ExitCode)`n$Output"
  }
  Write-Host "PASS: $Label"
}

function Invoke-QD {
  param([string[]]$ArgsList)
  $ErrorActionPreference = 'Continue'
  $out = & $QuasidockExe @ArgsList 2>&1 | Out-String
  return [pscustomobject]@{ ExitCode = $LASTEXITCODE; Output = $out }
}

function Write-LFFile([string]$Path, [string]$Content) {
  $utf8NoBom = New-Object System.Text.UTF8Encoding($false)
  [System.IO.File]::WriteAllText($Path, ($Content -replace "`r`n", "`n"), $utf8NoBom)
}

function New-FcgiRecord([byte]$Type, [uint16]$ReqId, [byte[]]$Payload) {
  if ($null -eq $Payload) { $Payload = [byte[]]@() }
  $len = $Payload.Length
  $pad = (8 - ($len % 8)) % 8
  $buf = New-Object byte[] (8 + $len + $pad)
  $buf[0] = 1
  $buf[1] = $Type
  $buf[2] = [byte](($ReqId -shr 8) -band 0xff)
  $buf[3] = [byte]($ReqId -band 0xff)
  $buf[4] = [byte](($len -shr 8) -band 0xff)
  $buf[5] = [byte]($len -band 0xff)
  $buf[6] = [byte]$pad
  $buf[7] = 0
  if ($len -gt 0) {
    [Array]::Copy($Payload, 0, $buf, 8, $len)
  }
  return ,$buf
}

function Add-FcgiParam([System.Collections.Generic.List[byte]]$List, [string]$Name, [string]$Value) {
  $nb = [System.Text.Encoding]::UTF8.GetBytes($Name)
  $vb = [System.Text.Encoding]::UTF8.GetBytes($Value)
  foreach ($len in @($nb.Length, $vb.Length)) {
    if ($len -lt 128) {
      $List.Add([byte]$len)
    } else {
      $List.Add([byte]((($len -shr 24) -band 0x7f) -bor 0x80))
      $List.Add([byte](($len -shr 16) -band 0xff))
      $List.Add([byte](($len -shr 8) -band 0xff))
      $List.Add([byte]($len -band 0xff))
    }
  }
  $List.AddRange($nb)
  $List.AddRange($vb)
}

function Read-Exact([System.IO.Stream]$Stream, [int]$Count) {
  $buf = New-Object byte[] $Count
  $offset = 0
  while ($offset -lt $Count) {
    $n = $Stream.Read($buf, $offset, $Count - $offset)
    if ($n -le 0) { throw "Unexpected EOF reading FastCGI stream (got $offset of $Count bytes)" }
    $offset += $n
  }
  return ,$buf
}

function Invoke-FastCgiRequest([string]$HostAddr, [int]$Port, [string]$ScriptFilename, [int]$TimeoutMs = 10000) {
  $client = New-Object System.Net.Sockets.TcpClient
  try {
    $ar = $client.BeginConnect($HostAddr, $Port, $null, $null)
    if (-not $ar.AsyncWaitHandle.WaitOne($TimeoutMs, $false)) {
      throw "Timed out connecting to FastCGI ${HostAddr}:${Port}"
    }
    $client.EndConnect($ar)
    $stream = $client.GetStream()
    $stream.ReadTimeout = $TimeoutMs
    $stream.WriteTimeout = $TimeoutMs

    $reqId = [uint16]1
    $beginBody = [byte[]]@(0, 1, 0, 0, 0, 0, 0, 0) # FCGI_RESPONDER
    $r1 = New-FcgiRecord 1 $reqId $beginBody

    $pList = New-Object System.Collections.Generic.List[byte]
    Add-FcgiParam $pList 'GATEWAY_INTERFACE' 'FastCGI/1.0'
    Add-FcgiParam $pList 'REQUEST_METHOD' 'GET'
    Add-FcgiParam $pList 'SCRIPT_FILENAME' $ScriptFilename
    Add-FcgiParam $pList 'SCRIPT_NAME' '/index.php'
    Add-FcgiParam $pList 'REQUEST_URI' '/index.php'
    Add-FcgiParam $pList 'SERVER_PROTOCOL' 'HTTP/1.1'
    Add-FcgiParam $pList 'REMOTE_ADDR' '127.0.0.1'
    Add-FcgiParam $pList 'SERVER_NAME' 'localhost'
    Add-FcgiParam $pList 'SERVER_PORT' '80'

    $r2 = New-FcgiRecord 4 $reqId $pList.ToArray()
    $r3 = New-FcgiRecord 4 $reqId ([byte[]]@())
    $r4 = New-FcgiRecord 5 $reqId ([byte[]]@())

    foreach ($rec in @($r1, $r2, $r3, $r4)) {
      $stream.Write($rec, 0, $rec.Length)
    }
    $stream.Flush()

    $stdoutBytes = New-Object System.Collections.Generic.List[byte]
    $stderrBytes = New-Object System.Collections.Generic.List[byte]
    while ($true) {
      $hdr = Read-Exact $stream 8
      $type = $hdr[1]
      $contentLen = ([int]$hdr[4] -shl 8) -bor [int]$hdr[5]
      $padLen = [int]$hdr[6]
      $body = if ($contentLen -gt 0) { [byte[]](Read-Exact $stream $contentLen) } else { [byte[]]@() }
      if ($padLen -gt 0) { [void](Read-Exact $stream $padLen) }
      if ($type -eq 6) {
        $stdoutBytes.AddRange([byte[]]$body)
      } elseif ($type -eq 7) {
        $stderrBytes.AddRange([byte[]]$body)
      } elseif ($type -eq 3) {
        break
      }
    }
    return [pscustomobject]@{
      Stdout = [System.Text.Encoding]::UTF8.GetString($stdoutBytes.ToArray())
      Stderr = [System.Text.Encoding]::UTF8.GetString($stderrBytes.ToArray())
    }
  } finally {
    $client.Close()
  }
}

function Wait-FastCgiResponse([string]$HostAddr, [int]$Port, [string]$ScriptFilename, [int]$Retries = 20) {
  $lastErr = $null
  for ($i = 0; $i -lt $Retries; $i++) {
    try {
      return Invoke-FastCgiRequest $HostAddr $Port $ScriptFilename
    } catch {
      $lastErr = $_
      Start-Sleep -Milliseconds 500
    }
  }
  throw "FastCGI request failed after $Retries attempts: $lastErr"
}

function Get-FreePort {
  $socket = [Net.Sockets.TcpListener]::new([Net.IPAddress]::Loopback, 0)
  $socket.Start()
  try { return $socket.LocalEndpoint.Port } finally { $socket.Stop() }
}

function Test-PHPCLI([string]$minor) {
  $cli = "php:$minor-cli"
  $cliDir = Join-Path $workTemp 'cli-smoke'
  New-Item -ItemType Directory -Force -Path $cliDir | Out-Null
  Copy-Item "$PSScriptRoot/libxml-file-uri.php" $cliDir
  Write-LFFile (Join-Path $cliDir 'check.sh') @'
#!/bin/sh
set -eu
php -v
php -m
php-cgi -v
phpdbg --version
phpize --version
pear version
pecl version
php /work/libxml-file-uri.php
test -x /usr/local/bin/phar.phar
out="$(php -r '
foreach (["curl", "fileinfo", "gd", "intl", "zip", "iconv", "mbstring", "mysqlnd", "openssl", "pdo_sqlite", "Phar", "sodium", "sqlite3", "Zend OPcache"] as $e) {
  if (!extension_loaded($e)) { fwrite(STDERR, "missing $e\n"); exit(1); }
}
if (!str_contains(file_get_contents(ini_get("openssl.cafile")), "BEGIN CERTIFICATE")) { fwrite(STDERR, "missing trust bundle\n"); exit(1); }
if (!is_writable("/tmp")) { fwrite(STDERR, "/tmp not writable\n"); exit(1); }
if (preg_match("/^[0-7]*$/", "013060") !== 1) { fwrite(STDERR, "preg_match failed\n"); exit(1); }
if (strlen(sodium_crypto_generichash("quasidock")) !== 32) { fwrite(STDERR, "sodium failed\n"); exit(1); }
$h = password_hash("secret", PASSWORD_ARGON2ID);
if (!password_verify("secret", $h)) { fwrite(STDERR, "argon2id failed\n"); exit(1); }
$f = new Fiber(function () { return Fiber::suspend(41) + 1; });
$v = $f->start();
$f->resume($v);
if ($f->getReturn() !== 42) { fwrite(STDERR, "fiber failed\n"); exit(1); }
$db = new PDO("sqlite::memory:");
$db->exec("CREATE TABLE t(x INT); INSERT INTO t VALUES (7);");
if ((int)$db->query("SELECT x FROM t")->fetchColumn() !== 7) { fwrite(STDERR, "sqlite failed\n"); exit(1); }
$c = curl_init("https://example.com/");
curl_setopt_array($c, [CURLOPT_RETURNTRANSFER => true, CURLOPT_NOBODY => true, CURLOPT_TIMEOUT => 15]);
curl_exec($c);
if (curl_getinfo($c, CURLINFO_HTTP_CODE) !== 200) { fwrite(STDERR, "curl https failed: " . curl_error($c) . "\n"); exit(1); }
$ctx = stream_context_create(["http" => ["method" => "HEAD", "timeout" => 15]]);
$r = fopen("https://example.com/", "r", false, $ctx);
if (!$r) { fwrite(STDERR, "stream https failed\n"); exit(1); }
fclose($r);
echo "CLI_SMOKE_OK";
')"
test "$out" = "CLI_SMOKE_OK"
'@
  foreach ($sandbox in 'soft','low') {
    $res = Invoke-QD @('run', '--rm', "--sandbox=$sandbox", '-v', "${cliDir}:/work", $cli, 'sh', '/work/check.sh')
    Assert-Ok "$cli $sandbox smoke" $res.ExitCode $res.Output
  }
  $res = Invoke-QD @('run','--rm','--sandbox=appcontainer',$cli,'php','-v')
  if ($res.ExitCode -eq 0 -or $res.Output -notmatch '(?i)appcontainer') { throw "unexpected AppContainer response for $cli $($res.Output)" }

  $extDir = Join-Path $workTemp "php-ext-$minor"
  Copy-Item "$repoRoot/msys2-rootfs/testdata/dockerfiles/php-ext" $extDir -Recurse
  Write-LFFile "$extDir/Dockerfile" ((Get-Content -Raw "$extDir/Dockerfile").Replace('php:8.5-cli',$cli))
  try {
    $res = Invoke-QD @('build', $extDir)
    Assert-Ok "Dockerfile build php-ext ($cli)" $res.ExitCode $res.Output
    $res = Invoke-QD @('run', '--rm', "php-ext-$minor")
    Assert-Ok 'Dockerfile run php-ext' $res.ExitCode $res.Output
    if ($res.Output -notmatch '5\.79') {
      throw "Unexpected php-ext output:`n$($res.Output)"
    }
  } finally {
    [void](Invoke-QD @('rmi', "php-ext-$minor"))
  }

  & "$PSScriptRoot/test-extension.ps1" -QuasidockExe $QuasidockExe -Minor $minor
}

function Test-PHPFPM([string]$minor, [string]$version) {
  $fpm = "php:$minor-fpm"
  $res = Invoke-QD @('run', '--rm', $fpm, 'sh', '-c', 'PHP_FPM_LISTEN=127.0.0.1:9000 php-fpm -O -R -t')
  Assert-Ok 'php-fpm -O -R -t config test' $res.ExitCode $res.Output

  $fpmHtml = Join-Path $workTemp 'fpm-html'
  New-Item -ItemType Directory -Force -Path $fpmHtml | Out-Null
  Copy-Item "$PSScriptRoot/libxml-file-uri.php" $fpmHtml
  Write-LFFile (Join-Path $fpmHtml 'index.php') '<?php require __DIR__ . "/libxml-file-uri.php"; header("Content-Type: text/plain"); echo "FPM_OK:" . PHP_VERSION . ":" . PHP_SAPI;'
  $fpmName = 'test-php-fpm-' + [guid]::NewGuid().ToString('N').Substring(0, 6)
  $fpmPort = Get-FreePort
  try {
    $res = Invoke-QD @('run', '-d', '--name', $fpmName, '-p', "${fpmPort}:fpm", '-v', "${fpmHtml}:/var/www/html", $fpm)
    Assert-Ok 'php-fpm detached start' $res.ExitCode $res.Output
    $fcgi = Wait-FastCgiResponse '127.0.0.1' $fpmPort '/var/www/html/index.php'
    if ($fcgi.Stdout -notlike "*FPM_OK:$($version):fpm-fcgi*") {
      throw "Unexpected FastCGI response:`nSTDOUT: $($fcgi.Stdout)`nSTDERR: $($fcgi.Stderr)"
    }
    Write-Host "PASS: php-fpm live FastCGI response ($($fcgi.Stdout.Trim() -replace "`r?`n", ' | '))"
    $logs = Invoke-QD @('logs', $fpmName)
    Assert-Ok 'php-fpm logs readable' $logs.ExitCode $logs.Output
  } finally {
    [void](Invoke-QD @('rm', '-f', $fpmName))
  }

  $appDir = Join-Path $workTemp "php-fpm-app-$minor"
  Copy-Item "$repoRoot/msys2-rootfs/testdata/dockerfiles/php-fpm-app" $appDir -Recurse
  Write-LFFile "$appDir/Dockerfile" ((Get-Content -Raw "$appDir/Dockerfile").Replace('php:8.5-fpm',$fpm))
  $appName = 'test-fpm-app-' + [guid]::NewGuid().ToString('N').Substring(0, 6)
  $appPort = Get-FreePort
  try {
    $res = Invoke-QD @('build', $appDir)
    Assert-Ok "Dockerfile build php-fpm-app ($fpm)" $res.ExitCode $res.Output
    $res = Invoke-QD @('run', '-d', '--name', $appName, '-p', "${appPort}:fpm", "php-fpm-app-$minor")
    Assert-Ok 'Dockerfile run php-fpm-app detached' $res.ExitCode $res.Output
    $fcgi = Wait-FastCgiResponse '127.0.0.1' $appPort '/var/www/html/index.php'
    if ($fcgi.Stdout -notlike "*Hello from PHP-FPM $version (fpm-fcgi)*") {
      throw "Unexpected php-fpm-app FastCGI response:`nSTDOUT: $($fcgi.Stdout)`nSTDERR: $($fcgi.Stderr)"
    }
    Write-Host 'PASS: php-fpm-app live FastCGI response'
  } finally {
    [void](Invoke-QD @('rm', '-f', $appName))
    [void](Invoke-QD @('rmi', "php-fpm-app-$minor"))
  }
}

function Test-Composer([string]$version) {
  $res = Invoke-QD @('run', '--rm', 'composer:2', 'composer', '--version')
  Assert-Ok 'composer --version' $res.ExitCode $res.Output
  if ($res.Output -notlike "*Composer version $version*") {
    throw "Unexpected composer --version output:`n$($res.Output)"
  }

  $compDir = Join-Path $workTemp 'composer-proj'
  Copy-Item -Recurse -Force (Join-Path $repoRoot 'tests\php\composer') $compDir
  Write-LFFile (Join-Path $compDir 'check_autoload.php') "<?php`nrequire __DIR__ . '/vendor/autoload.php';`necho Quasidock\Hello\Hello::hi() . PHP_EOL;`n"
  $res = Invoke-QD @('run', '--rm', '-v', "${compDir}:/app", '-w', '/app', 'composer:2', 'composer', 'install', '--no-interaction', '--no-progress')
  Assert-Ok 'composer offline install' $res.ExitCode $res.Output
  $res = Invoke-QD @('run', '--rm', '-v', "${compDir}:/app", '-w', '/app', 'composer:2', 'php', '/app/check_autoload.php')
  Assert-Ok 'composer autoload check' $res.ExitCode $res.Output
  if ($res.Output -notmatch 'hello from a package Composer installed') {
    throw "Unexpected composer autoload output:`n$($res.Output)"
  }
  $res = Invoke-QD @('run', '--rm', '-v', "${compDir}:/app", '-w', '/app', 'composer:2', 'composer', 'run-script', 'which')
  Assert-Ok 'composer run-script which' $res.ExitCode $res.Output
}

try {
  $phpTags = Get-Content -Raw "$repoRoot/recipes/php/tags.json" | ConvertFrom-Json
  $composer = Get-Content -Raw "$repoRoot/recipes/composer/2.json" | ConvertFrom-Json
  if (-not $SkipBuild) {
    $paths = @('msys2/base.json', 'msys2/devel.json')
    $paths += @($phpTags.streams | ForEach-Object { 'php/' + $_.recipe })
    $paths += @('composer/2.json', 'kanboard.json', 'xhgui.json')
    foreach ($path in $paths) {
      $res = Invoke-QD @('build', "$repoRoot/recipes/$path")
      Assert-Ok "build $path" $res.ExitCode $res.Output
    }
  }
  foreach ($item in $phpTags.streams) {
    if ($Stream -and $Stream -ne $item.name) { continue }
    $minor, $sapi = $item.name.Split('-')
    if ($sapi -eq 'cli') {
      Test-PHPCLI $minor
    } else {
      $php = Get-Content -Raw "$repoRoot/recipes/php/$($item.recipe)" | ConvertFrom-Json
      Test-PHPFPM $minor $php.env.PHP_VERSION
    }
  }
  if (!$Stream -or $Stream -eq 'composer') { Test-Composer $composer.version }

  if (-not $SkipRebuildCheck) {
    foreach ($rel in (@($phpTags.streams | ForEach-Object { 'php/' + $_.recipe }) + @('composer/2.json','kanboard.json','xhgui.json'))) {
      $path = "$repoRoot/recipes/$rel"
      $old = Invoke-QD @('build',$path)
      $new = Invoke-QD @('build','--rebuild',$path)
      Assert-Ok "baseline $rel" $old.ExitCode $old.Output
      Assert-Ok "rebuild $rel" $new.ExitCode $new.Output
      $digest = [regex]::Match($old.Output,'manifest (sha256:[0-9a-f]{64})').Groups[1].Value
      if (!$digest -or !$new.Output.Contains("manifest $digest")) { throw "Manifest changed rebuilding $rel" }
    }
  }
  Write-Host 'PHP family checks passed'
} finally {
  if ((Resolve-Path -LiteralPath $workTemp).Path -eq $workTemp -and (Split-Path $workTemp -Parent) -eq $env:TEMP) {
    Remove-Item -LiteralPath $workTemp -Recurse -Force
  }
}
