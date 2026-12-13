<#
.SYNOPSIS
  Reproducible empirical evaluation for the experimental MSYS2 Quasidock runtime.
  Measures:
    1. Image & deployment sizes (native vs msys2-minimal vs msys2-base vs derived Dockerfiles, gzip & eStargz)
    2. Lifecycle & workload latencies (p50/p95 across N=10 runs: deploy, pin, cold/warm start, exec, rm, 100x fork+exec)
    3. Dockerfile RUN negative/limit probes
#>
param(
  [string]$QuasidockExe = 'C:\Users\Test\.gemini\antigravity\brain\de96fb21-ac5a-44cb-910d-e696ccdbd650\scratch\quasidock.exe',
  [string]$StoreDir     = 'C:\Users\Test\.gemini\antigravity\brain\de96fb21-ac5a-44cb-910d-e696ccdbd650\scratch\qd-store',
  [string]$OutJson      = 'C:\Users\Test\.gemini\antigravity\brain\de96fb21-ac5a-44cb-910d-e696ccdbd650\scratch\eval-results.json',
  [int]$Iterations      = 10
)

$ErrorActionPreference = 'Stop'
$env:QUASIDOCK_HOME = $StoreDir

function Measure-Ms([scriptblock]$fn) {
  $sw = [System.Diagnostics.Stopwatch]::StartNew()
  & $fn
  $sw.Stop()
  return [math]::Round($sw.Elapsed.TotalMilliseconds, 2)
}

function Stats([double[]]$vals) {
  $sorted = $vals | Sort-Object
  $n = $sorted.Count
  $mid = [math]::Floor($n / 2)
  $p50 = if ($n % 2 -eq 1) { $sorted[$mid] } else { [math]::Round(($sorted[$mid-1] + $sorted[$mid]) / 2.0, 2) }
  $p95Idx = [math]::Min($n - 1, [math]::Ceiling(0.95 * $n) - 1)
  $mean = [math]::Round(($sorted | Measure-Object -Average).Average, 2)
  return [ordered]@{
    n    = $n
    min  = $sorted[0]
    p50  = $p50
    mean = $mean
    p95  = $sorted[$p95Idx]
    max  = $sorted[$n - 1]
  }
}

function Dir-Stats([string]$path) {
  if (-not (Test-Path $path)) { return [ordered]@{ files = 0; bytes = 0 } }
  $items = Get-ChildItem -Path $path -Recurse -File -Force -ErrorAction SilentlyContinue
  $count = ($items | Measure-Object).Count
  $bytes = ($items | Measure-Object -Property Length -Sum).Sum
  if (-not $bytes) { $bytes = 0 }
  return [ordered]@{ files = $count; bytes = [int64]$bytes }
}

$results = [ordered]@{
  timestamp = (Get-Date).ToString('o')
  machine   = [ordered]@{
    os   = [System.Environment]::OSVersion.VersionString
    cpus = [System.Environment]::ProcessorCount
  }
  sizes         = [ordered]@{}
  estargz       = [ordered]@{}
  containerDisk = [ordered]@{}
  deployAndPin  = [ordered]@{}
  latencies     = [ordered]@{}
  workloads     = [ordered]@{}
  limitProbes   = [ordered]@{}
}

Write-Output "=== PART 1: IMAGE & DEPLOYMENT SIZES ==="
$images = @('busybox', 'multistage-scratch', 'msys2:minimal', 'posix-shell', 'accounts', 'multistage-app', 'msys2:base', 'ubuntu-compat', 'pacman-jq')
foreach ($imgName in $images) {
  $insp = (& $QuasidockExe image inspect $imgName) | ConvertFrom-Json
  $entry = $insp[0]
  $manHex = ($entry.Id) -replace '^sha256:', ''
  $manifest = Get-Content "$StoreDir\blobs\sha256\$manHex" | ConvertFrom-Json
  $appLayer = $manifest.layers[-1]
  $appHex = ($appLayer.digest) -replace '^sha256:', ''
  $dataSize = 0
  if ($manifest.layers.Count -gt 1) {
    $dataSize = [int64]$manifest.layers[0].size
  }
  $deployDir = "$StoreDir\deploy\$appHex"
  $depStats = Dir-Stats $deployDir
  $usrBinStats = Dir-Stats "$deployDir\usr\bin"
  $terminfoStats = Dir-Stats "$deployDir\usr\share\terminfo"

  $results.sizes[$imgName] = [ordered]@{
    version       = $entry.Quasidock.version
    rootfs        = "$($entry.Quasidock.rootfs)"
    totalSize     = [int64]$entry.Size
    appLayerBytes = [int64]$appLayer.size
    dataLayerBytes = $dataSize
    deployBytes   = $depStats.bytes
    deployFiles   = $depStats.files
    usrBinBytes   = $usrBinStats.bytes
    usrBinFiles   = $usrBinStats.files
    terminfoFiles = $terminfoStats.files
    terminfoBytes = $terminfoStats.bytes
  }
  Write-Output ("  {0,-20} total={1,7:N2} MiB  app={2,7:N2} MiB  data={3,6:N2} MiB  deploy={4,7:N2} MiB ({5,5} files)  usr/bin={6,3} files ({7,6:N2} MiB)" -f `
    $imgName, ($entry.Size/1MB), ($appLayer.size/1MB), ($dataSize/1MB), ($depStats.bytes/1MB), $depStats.files, $usrBinStats.files, ($usrBinStats.bytes/1MB))
}

Write-Output "`n=== PART 1B: eStargz LAYER COMPARISON (msys2:minimal & msys2:base) ==="
$tmpRecipeDir = Join-Path $env:TEMP "qd-estargz-eval"
if (Test-Path $tmpRecipeDir) { Remove-Item -Recurse -Force $tmpRecipeDir }
New-Item -ItemType Directory -Force -Path $tmpRecipeDir | Out-Null
foreach ($base in @(
  @{ name = 'msys2:minimal'; slug = 'msys2-minimal'; file = 'e:\quasidock\recipes\msys2\minimal.json' },
  @{ name = 'msys2:base';    slug = 'msys2-base';    file = 'e:\quasidock\recipes\msys2\base.json' }
)) {
  $obj = Get-Content $base.file | ConvertFrom-Json
  $obj.id = "$($base.slug)-estargz"
  $obj | Add-Member -NotePropertyName layer -NotePropertyValue 'estargz' -Force
  $rPath = Join-Path $tmpRecipeDir "$($base.slug)-estargz.json"
  [IO.File]::WriteAllText($rPath, ($obj | ConvertTo-Json -Depth 10))
  & $QuasidockExe build $rPath | Out-Null
  $insp = (& $QuasidockExe image inspect "$($base.slug)-estargz") | ConvertFrom-Json
  $manHex = ($insp[0].Id) -replace '^sha256:', ''
  $manifest = Get-Content "$StoreDir\blobs\sha256\$manHex" | ConvertFrom-Json
  $appLayer = $manifest.layers[-1]
  $results.estargz[$base.name] = [ordered]@{
    gzipBytes    = $results.sizes[$base.name].appLayerBytes
    estargzBytes = [int64]$appLayer.size
    deltaBytes   = [int64]$appLayer.size - $results.sizes[$base.name].appLayerBytes
    deltaPct     = [math]::Round((([double]$appLayer.size / $results.sizes[$base.name].appLayerBytes) - 1.0) * 100.0, 2)
  }
  Write-Output ("  {0,-16} gzip={1,7:N2} MiB  estargz={2,7:N2} MiB  overhead=+{3:N2}%" -f `
    $base.name, ($results.sizes[$base.name].appLayerBytes/1MB), ($appLayer.size/1MB), $results.estargz[$base.name].deltaPct)
  & $QuasidockExe rmi "$($base.slug)-estargz" | Out-Null
}
Remove-Item -Recurse -Force $tmpRecipeDir

Write-Output "`n=== PART 1C: PER-CONTAINER DISK FOOTPRINT ==="
foreach ($entry in @(
  @{ img = 'busybox';            sb = 'soft'; cmd = @('busybox', 'sh', '-c', 'echo ok') },
  @{ img = 'multistage-scratch'; sb = 'low';  cmd = @() },
  @{ img = 'msys2:minimal';      sb = 'low';  cmd = @('/usr/bin/bash', '-c', 'echo ok') },
  @{ img = 'msys2:base';         sb = 'low';  cmd = @('/usr/bin/bash', '-c', 'echo ok') }
)) {
  $imgName = $entry.img
  $cid = (& $QuasidockExe create --sandbox=$($entry.sb) $imgName @($entry.cmd)).Trim()
  & $QuasidockExe start -a $cid | Out-Null
  $cDir = "$StoreDir\containers\$cid"
  $dataSt = Dir-Stats "$cDir\data"
  $rootEtcSt = Dir-Stats "$cDir\root\etc"
  $rootUsrBinSt = Dir-Stats "$cDir\root\usr\bin"
  $results.containerDisk[$imgName] = [ordered]@{
    dataFiles          = $dataSt.files
    dataBytes          = $dataSt.bytes
    rootEtcFiles       = $rootEtcSt.files
    rootEtcBytes       = $rootEtcSt.bytes
    rootHardlinkFiles  = $rootUsrBinSt.files
    rootApparentBytes  = $rootUsrBinSt.bytes
  }
  Write-Output ("  {0,-20} data={1,6:N2} MiB ({2,4} files)  root/etc={3,5} B  root/usr/bin hardlinks={4,3} (0 extra data bytes; apparent {5,6:N2} MiB)" -f `
    $imgName, ($dataSt.bytes/1MB), $dataSt.files, $rootEtcSt.bytes, $rootUsrBinSt.files, ($rootUsrBinSt.bytes/1MB))
  & $QuasidockExe rm $cid | Out-Null
}

Write-Output "`n=== PART 2A: FIRST-START ONE-TIME DACL PINNING (fresh isolated store) ==="
$freshStore = Join-Path $env:TEMP "qd-pin-eval"
if (Test-Path $freshStore) { Remove-Item -Recurse -Force $freshStore }
New-Item -ItemType Directory -Force -Path "$freshStore\cache" | Out-Null
# Copy cached downloads (or junction) so build measures pure extract+deploy+pin, not network
cmd /c mklink /J "$freshStore\cache\downloads" "$StoreDir\cache\downloads" | Out-Null
$env:QUASIDOCK_HOME = $freshStore
foreach ($entry in @(
  @{ name = 'busybox'; recipe = 'e:\quasidock\recipes\busybox.json'; sb = 'soft'; cmd = @('busybox', 'sh', '-c', 'echo ok') },
  @{ name = 'msys2:minimal'; recipe = 'e:\quasidock\recipes\msys2\minimal.json'; sb = 'low'; cmd = @('/usr/bin/bash', '-c', 'echo ok') },
  @{ name = 'msys2:base'; recipe = 'e:\quasidock\recipes\msys2\base.json'; sb = 'low'; cmd = @('/usr/bin/bash', '-c', 'echo ok') }
)) {
  $buildMs = Measure-Ms { & $QuasidockExe build $entry.recipe | Out-Null }
  $cFirst = (& $QuasidockExe create --sandbox=$($entry.sb) $entry.name @($entry.cmd)).Trim()
  $firstStartMs = Measure-Ms { & $QuasidockExe start -a $cFirst | Out-Null; if ($LASTEXITCODE -ne 0) { throw "firstStart fail $($entry.name)" } }
  $cSecond = (& $QuasidockExe create --sandbox=$($entry.sb) $entry.name @($entry.cmd)).Trim()
  $secondColdStartMs = Measure-Ms { & $QuasidockExe start -a $cSecond | Out-Null; if ($LASTEXITCODE -ne 0) { throw "secondStart fail $($entry.name)" } }
  $warmStartMs = Measure-Ms { & $QuasidockExe start -a $cSecond | Out-Null; if ($LASTEXITCODE -ne 0) { throw "warmStart fail $($entry.name)" } }
  $results.deployAndPin[$entry.name] = [ordered]@{
    buildAndDeployMs    = $buildMs
    firstStartWithPinMs = $firstStartMs
    secondColdStartMs   = $secondColdStartMs
    estimatedPinDeltaMs = [math]::Round($firstStartMs - $secondColdStartMs, 2)
    warmStartMs         = $warmStartMs
  }
  Write-Output ("  {0,-16} build+deploy={1,8:N1} ms  firstStart(pin)={2,7:N1} ms  coldStart(no-pin)={3,7:N1} ms  pinDelta={4,7:N1} ms  warmStart={5,6:N1} ms" -f `
    $entry.name, $buildMs, $firstStartMs, $secondColdStartMs, ($firstStartMs - $secondColdStartMs), $warmStartMs)
  & $QuasidockExe rm $cFirst $cSecond | Out-Null
}
$env:QUASIDOCK_HOME = $StoreDir
# Clean freshStore (remove junction first!)
cmd /c rmdir "$freshStore\cache\downloads" | Out-Null
$env:QUASIDOCK_HOME = $freshStore
& $QuasidockExe rmi busybox msys2:minimal msys2:base 2>$null | Out-Null
$env:QUASIDOCK_HOME = $StoreDir
Remove-Item -Recurse -Force $freshStore -ErrorAction SilentlyContinue

Write-Output "`n=== PART 2B: LIFECYCLE LATENCIES (N=$Iterations) ==="
$runCases = @(
  @{ key = 'busybox_soft';         img = 'busybox';            sb = 'soft';         cmd = @('busybox', 'sh', '-c', 'echo ok') },
  @{ key = 'scratch_jq_soft';      img = 'multistage-scratch'; sb = 'soft';         cmd = @() },
  @{ key = 'scratch_jq_low';       img = 'multistage-scratch'; sb = 'low';          cmd = @() },
  @{ key = 'scratch_jq_ac';        img = 'multistage-scratch'; sb = 'appcontainer'; cmd = @() },
  @{ key = 'msys2_minimal_low';    img = 'msys2:minimal';      sb = 'low';          cmd = @('/usr/bin/bash', '-c', 'echo ok') },
  @{ key = 'msys2_minimal_soft';   img = 'msys2:minimal';      sb = 'soft';         cmd = @('/usr/bin/bash', '-c', 'echo ok') },
  @{ key = 'msys2_base_low';       img = 'msys2:base';         sb = 'low';          cmd = @('/usr/bin/bash', '-c', 'echo ok') },
  @{ key = 'msys2_base_soft';      img = 'msys2:base';         sb = 'soft';         cmd = @('/usr/bin/bash', '-c', 'echo ok') }
)

foreach ($rc in $runCases) {
  # 1 warmup
  & $QuasidockExe run --rm --sandbox=$($rc.sb) $rc.img @($rc.cmd) | Out-Null
  $vals = @()
  for ($i = 0; $i -lt $Iterations; $i++) {
    $ms = Measure-Ms {
      & $QuasidockExe run --rm --sandbox=$($rc.sb) $rc.img @($rc.cmd) | Out-Null
      if ($LASTEXITCODE -ne 0) { throw "run failed for $($rc.key) exit=$LASTEXITCODE" }
    }
    $vals += $ms
  }
  $st = Stats $vals
  $results.latencies["run_rm_$($rc.key)"] = $st
  Write-Output ("  run --rm {0,-22} p50={1,6:N1} ms  p95={2,6:N1} ms  min={3,6:N1} ms  max={4,6:N1} ms" -f $rc.key, $st.p50, $st.p95, $st.min, $st.max)
}

Write-Output "`n=== PART 2C: PHASE BREAKDOWN (create, cold start, warm start, exec, rm; N=$Iterations) ==="
$phaseCases = @(
  @{ key = 'busybox_soft';       img = 'busybox';            sb = 'soft'; cmd = @('busybox', 'sh', '-c', 'echo ok'); sleepCmd = @('busybox', 'sh', '-c', 'sleep 30'); execCmd = @('busybox', 'sh', '-c', 'echo ok') },
  @{ key = 'scratch_jq_low';     img = 'multistage-scratch'; sb = 'low';  cmd = @();                                 sleepCmd = $null;                                execCmd = $null },
  @{ key = 'msys2_minimal_low';  img = 'msys2:minimal';      sb = 'low';  cmd = @('/usr/bin/bash', '-c', 'echo ok'); sleepCmd = @('/usr/bin/bash', '-c', 'sleep 30; true'); execCmd = @('/usr/bin/bash', '-c', 'echo ok') },
  @{ key = 'msys2_minimal_soft'; img = 'msys2:minimal';      sb = 'soft'; cmd = @('/usr/bin/bash', '-c', 'echo ok'); sleepCmd = @('/usr/bin/bash', '-c', 'sleep 30; true'); execCmd = @('/usr/bin/bash', '-c', 'echo ok') },
  @{ key = 'msys2_base_low';     img = 'msys2:base';         sb = 'low';  cmd = @('/usr/bin/bash', '-c', 'echo ok'); sleepCmd = @('/usr/bin/bash', '-c', 'sleep 30; true'); execCmd = @('/usr/bin/bash', '-c', 'echo ok') },
  @{ key = 'msys2_base_soft';    img = 'msys2:base';         sb = 'soft'; cmd = @('/usr/bin/bash', '-c', 'echo ok'); sleepCmd = @('/usr/bin/bash', '-c', 'sleep 30; true'); execCmd = @('/usr/bin/bash', '-c', 'echo ok') }
)

foreach ($pc in $phaseCases) {
  $createVals = @(); $coldVals = @(); $warmVals = @(); $rmVals = @()
  for ($i = 0; $i -lt $Iterations; $i++) {
    $createVals += Measure-Ms { $script:cid = (& $QuasidockExe create --sandbox=$($pc.sb) $pc.img @($pc.cmd)).Trim() }
    $coldVals   += Measure-Ms { & $QuasidockExe start -a $script:cid | Out-Null; if ($LASTEXITCODE -ne 0) { throw "cold start fail $($pc.key)" } }
    $warmVals   += Measure-Ms { & $QuasidockExe start -a $script:cid | Out-Null; if ($LASTEXITCODE -ne 0) { throw "warm start fail $($pc.key)" } }
    $rmVals     += Measure-Ms { & $QuasidockExe rm $script:cid | Out-Null; if ($LASTEXITCODE -ne 0) { throw "rm fail $($pc.key)" } }
  }

  $es = $null
  if ($pc.sleepCmd) {
    $cex = (& $QuasidockExe run -d --sandbox=$($pc.sb) $pc.img @($pc.sleepCmd)).Trim()
    Start-Sleep -Milliseconds 500
    & $QuasidockExe exec $cex @($pc.execCmd) | Out-Null # warmup
    $execVals = @()
    for ($i = 0; $i -lt $Iterations; $i++) {
      $execVals += Measure-Ms { & $QuasidockExe exec $cex @($pc.execCmd) | Out-Null; if ($LASTEXITCODE -ne 0) { throw "exec fail $($pc.key)" } }
    }
    & $QuasidockExe stop -t 1 $cex | Out-Null
    & $QuasidockExe rm $cex | Out-Null
    $es = Stats $execVals
  }

  $cs = Stats $createVals; $cos = Stats $coldVals; $ws = Stats $warmVals; $rs = Stats $rmVals
  $results.latencies["phases_$($pc.key)"] = [ordered]@{ create = $cs; coldStart = $cos; warmStart = $ws; exec = $es; rm = $rs }
  $execStr = if ($es) { "{0,5:N1}" -f $es.p50 } else { "  n/a" }
  Write-Output ("  {0,-19} create={1,5:N1}  coldStart={2,6:N1}  warmStart={3,5:N1}  exec={4}  rm={5,5:N1} ms (p50)" -f `
    $pc.key, $cs.p50, $cos.p50, $ws.p50, $execStr, $rs.p50)
}

Write-Output "`n=== PART 2D: IN-CONTAINER WORKLOADS (100x fork+exec & pipeline; N=5) ==="
$wlCases = @(
  @{ key = 'busybox_soft_100x';          img = 'busybox';       sb = 'soft'; cmd = @('busybox', 'sh', '-c', 'i=0; while [ $i -lt 100 ]; do busybox true; i=$((i+1)); done') },
  @{ key = 'msys2_min_bash_low_100x';    img = 'msys2:minimal'; sb = 'low';  cmd = @('/usr/bin/bash', '-c', 'i=0; while [ $i -lt 100 ]; do /usr/bin/true; i=$((i+1)); done') },
  @{ key = 'msys2_min_bash_soft_100x';   img = 'msys2:minimal'; sb = 'soft'; cmd = @('/usr/bin/bash', '-c', 'i=0; while [ $i -lt 100 ]; do /usr/bin/true; i=$((i+1)); done') },
  @{ key = 'msys2_min_dash_low_100x';    img = 'msys2:minimal'; sb = 'low';  cmd = @('/usr/bin/dash', '-c', 'i=0; while [ $i -lt 100 ]; do /usr/bin/true; i=$((i+1)); done') },
  @{ key = 'msys2_base_bash_low_100x';   img = 'msys2:base';    sb = 'low';  cmd = @('/usr/bin/bash', '-c', 'i=0; while [ $i -lt 100 ]; do /usr/bin/true; i=$((i+1)); done') },
  @{ key = 'busybox_soft_pipe5000';      img = 'busybox';       sb = 'soft'; cmd = @('busybox', 'sh', '-c', 'seq 1 5000 | sed s/0/9/g | sort -n | wc -l') },
  @{ key = 'msys2_min_low_pipe5000';     img = 'msys2:minimal'; sb = 'low';  cmd = @('/usr/bin/bash', '-c', 'seq 1 5000 | sed s/0/9/g | sort -n | wc -l') },
  @{ key = 'msys2_base_low_pipe5000';    img = 'msys2:base';    sb = 'low';  cmd = @('/usr/bin/bash', '-c', 'seq 1 5000 | sed s/0/9/g | sort -n | wc -l') }
)

foreach ($wc in $wlCases) {
  $cid = (& $QuasidockExe create --sandbox=$($wc.sb) $wc.img @($wc.cmd)).Trim()
  & $QuasidockExe start -a $cid | Out-Null # warmup
  $vals = @()
  for ($i = 0; $i -lt 5; $i++) {
    $vals += Measure-Ms { & $QuasidockExe start -a $cid | Out-Null; if ($LASTEXITCODE -ne 0) { throw "wl fail $($wc.key)" } }
  }
  & $QuasidockExe rm $cid | Out-Null
  $st = Stats $vals
  $results.workloads[$wc.key] = $st
  Write-Output ("  {0,-28} p50={1,7:N1} ms  min={2,7:N1} ms  max={3,7:N1} ms" -f $wc.key, $st.p50, $st.min, $st.max)
}

Write-Output "`n=== PART 3: DOCKERFILE RUN LIMIT PROBES ==="
$probeDir = Join-Path $env:TEMP "qd-limit-probes"
if (Test-Path $probeDir) { Remove-Item -Recurse -Force $probeDir }
New-Item -ItemType Directory -Force -Path $probeDir | Out-Null

function Run-BuildProbe([string]$name, [string]$dfContent) {
  $d = Join-Path $probeDir $name
  New-Item -ItemType Directory -Force -Path $d | Out-Null
  [IO.File]::WriteAllText((Join-Path $d 'Dockerfile'), $dfContent)
  $prev = $ErrorActionPreference
  $ErrorActionPreference = 'Continue'
  try {
    $out = (& $QuasidockExe build $d 2>&1) | ForEach-Object { "$_" }
    $code = $LASTEXITCODE
  } finally {
    $ErrorActionPreference = $prev
  }
  $tail = ($out | Select-Object -Last 4) -join ' | '
  $results.limitProbes[$name] = [ordered]@{ exitCode = $code; summary = $tail }
  Write-Output "  probe ${name}: exit=$code  $tail"
  if ($code -eq 0) {
    $prev2 = $ErrorActionPreference; $ErrorActionPreference = 'Continue'
    & $QuasidockExe rmi $name 2>$null | Out-Null
    $ErrorActionPreference = $prev2
  }
}

Run-BuildProbe 'probe-apt-get' "FROM ubuntu:24.04`nRUN apt-get update"
Run-BuildProbe 'probe-live-dll-replace' "FROM msys2:minimal`nRUN echo broken > /usr/bin/msys-2.0.dll"
Run-BuildProbe 'probe-case-collision' "FROM msys2:minimal`nRUN mkdir -p /app && echo upper > /app/File.txt && echo lower > /app/file.txt && ls /app"
Run-BuildProbe 'probe-reserved-name' "FROM msys2:minimal`nRUN mkdir -p /app && echo bad > /app/CON"

Remove-Item -Recurse -Force $probeDir -ErrorAction SilentlyContinue

$results | ConvertTo-Json -Depth 10 | Set-Content -Path $OutJson -Encoding UTF8
Write-Output "`nSaved structured benchmark results to $OutJson"
