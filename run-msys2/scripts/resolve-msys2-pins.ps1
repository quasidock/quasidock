<#
.SYNOPSIS
  Resolves transitive MSYS2 (msys/x86_64) package closures against msys2-base-20261120
  and prints SHA256-pinned Quasidock recipe "sources" entries.
#>
param(
  [Parameter(Mandatory = $true)]
  [string[]]$Packages,
  [string[]]$Exclude = @(),
  [string]$DestPrefix = 'var/cache/quasidock-pkgs',
  [hashtable]$Overrides = @{},
  [switch]$IncludeBaseDefaults = $true,
  [string]$DbUrl = 'https://repo.msys2.org/msys/x86_64/msys.db',
  [string]$RepoUrl = 'https://repo.msys2.org/msys/x86_64'
)

$ErrorActionPreference = 'Stop'

# Packages already installed in msys2-base-x86_64-20261120.tar.zst.
$baseDefaults = @(
  'base','bash','bash-completion','brotli','bsdtar','bzip2','ca-certificates','coreutils','curl','dash',
  'file','filesystem','findutils','gawk','gcc-libs','getent','gettext','gmp','gnupg','grep','gzip',
  'inetutils','info','less','libargp','libasprintf','libassuan','libbz2','libcurl','libffi','libgcrypt',
  'libgettextpo','libgnutls','libgpg-error','libhogweed','libiconv','libidn2','libintl','libksba',
  'liblz4','liblzma','libnettle','libnghttp2','libnghttp3','libngtcp2','libnpth','libopenssl',
  'libp11-kit','libpcre2_8','libpcre','libpsl','libreadline','libsqlite','libssh2','libtasn1',
  'libunistring','libutil-linux','libxcrypt','libzstd','mintty','mpfr','msys2-keyring','msys2-launcher',
  'msys2-runtime','nano','ncurses','nettle','openssl','p11-kit','pacman','pacman-contrib',
  'pacman-mirrors','pinentry','rebase','sed','tar','time','tzcode','util-linux','wget','which','xz',
  'zlib','zstd','sh','awk'
)

$tmpDb = Join-Path $env:TEMP ("msys_db_" + [guid]::NewGuid().ToString('N') + ".tar.zst")
$tmpDir = Join-Path $env:TEMP ("msys_db_dir_" + [guid]::NewGuid().ToString('N'))
try {
  curl.exe -fsSL $DbUrl -o $tmpDb
  New-Item -ItemType Directory -Path $tmpDir | Out-Null
  tar.exe -xf $tmpDb -C $tmpDir

  $db = @{}
  $provides = @{}
  Get-ChildItem $tmpDir -Directory | ForEach-Object {
    $desc = Get-Content (Join-Path $_.FullName "desc") -Raw
    if ($desc -notmatch '%NAME%\r?\n([^\r\n]+)') { return }
    $name = $Matches[1]
    $ver  = if ($desc -match '%VERSION%\r?\n([^\r\n]+)') { $Matches[1] } else { '' }
    $fn   = if ($desc -match '%FILENAME%\r?\n([^\r\n]+)') { $Matches[1] } else { '' }
    $sha  = if ($desc -match '%SHA256SUM%\r?\n([^\r\n]+)') { $Matches[1] } else { '' }
    $deps = @()
    if ($desc -match '%DEPENDS%\r?\n([\s\S]*?)(\r?\n\r?\n|$)') {
      $deps = @($Matches[1] -split '\r?\n' | Where-Object { $_ } | ForEach-Object { ($_ -split '[<>=]')[0] })
    }
    $prov = @()
    if ($desc -match '%PROVIDES%\r?\n([\s\S]*?)(\r?\n\r?\n|$)') {
      $prov = @($Matches[1] -split '\r?\n' | Where-Object { $_ } | ForEach-Object { ($_ -split '[<>=]')[0] })
    }
    $db[$name] = [pscustomobject]@{ Name=$name; Ver=$ver; File=$fn; Sha=$sha; Deps=$deps }
    foreach ($p in $prov) {
      if (-not $provides.ContainsKey($p)) { $provides[$p] = $name }
    }
  }

  $have = [System.Collections.Generic.HashSet[string]]::new([System.StringComparer]::Ordinal)
  if ($IncludeBaseDefaults) {
    foreach ($b in $baseDefaults) { [void]$have.Add($b) }
  }
  foreach ($e in $Exclude) { [void]$have.Add($e) }

  $visited = [System.Collections.Generic.HashSet[string]]::new($have)
  $resolved = [System.Collections.Generic.List[object]]::new()
  $queue = [System.Collections.Generic.Queue[string]]::new()
  foreach ($p in $Packages) { $queue.Enqueue($p) }

  while ($queue.Count -gt 0) {
    $cur = $queue.Dequeue()
    if ($visited.Contains($cur)) { continue }
    $pkgName = if ($db.ContainsKey($cur)) { $cur } elseif ($provides.ContainsKey($cur)) { $provides[$cur] } else { throw "Unknown MSYS2 package: $cur" }
    if ($visited.Contains($pkgName)) { continue }
    [void]$visited.Add($pkgName)
    $pkg = $db[$pkgName]
    $file = $pkg.File
    $sha = $pkg.Sha
    if ($Overrides.ContainsKey($pkgName)) {
      $file = [string]$Overrides[$pkgName]
      $tmpPkg = Join-Path $env:TEMP ("msys_override_" + [guid]::NewGuid().ToString('N') + ".pkg.tar.zst")
      try {
        curl.exe -fsSL "$RepoUrl/$file" -o $tmpPkg
        $sha = (Get-FileHash -Algorithm SHA256 -Path $tmpPkg).Hash.ToLowerInvariant()
      } finally {
        Remove-Item $tmpPkg -Force -ErrorAction SilentlyContinue
      }
    }
    $resolved.Add([ordered]@{
      name   = $pkgName
      url    = "$RepoUrl/$file"
      sha256 = $sha
      type   = 'file'
      dest   = "$DestPrefix/$file"
    })
    foreach ($d in $pkg.Deps) { $queue.Enqueue($d) }
  }

  $sorted = @($resolved | Sort-Object { $_.name } | ForEach-Object {
    [ordered]@{
      url    = $_.url
      sha256 = $_.sha256
      type   = $_.type
      dest   = $_.dest
    }
  })
  ConvertTo-Json -InputObject $sorted -Depth 4
} finally {
  Remove-Item $tmpDb, $tmpDir -Recurse -Force -ErrorAction SilentlyContinue
}
