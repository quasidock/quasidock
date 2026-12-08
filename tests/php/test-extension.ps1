param(
    [Parameter(Mandatory)][string]$QuasidockExe,
    [ValidateSet('8.4', '8.5')][string]$Minor = '8.5'
)
$ErrorActionPreference = 'Stop'
function Invoke-Native {
    $ErrorActionPreference = 'Continue'
    & $QuasidockExe @args
}
$repo = (Resolve-Path "$PSScriptRoot/../..").Path
$ref = "php:$Minor-cli"
$digest = Invoke-Native image inspect -f '{{.Id}}' $ref 2>$null
if ($LASTEXITCODE) {
    Invoke-Native pull --yes $ref
    if ($LASTEXITCODE) { throw "pull $ref failed" }
    $digest = Invoke-Native image inspect -f '{{.Id}}' $ref
}
$parent = [IO.Path]::GetTempPath()
$temp = New-Item -Type Directory (Join-Path $parent ([guid]::NewGuid().ToString()))
try {
    $php = Get-Content -Raw "$repo/recipes/php/$Minor/cli.json" | ConvertFrom-Json
    $sources = @(($php.stages | Where-Object name -eq 'build-php').sources | Where-Object {
        $_.dest -match '/devel/(libxml2-devel|libreadline-devel|libiconv-devel|iconv|ncurses-devel|zlib-devel|openssl-devel)-'
    })
    Copy-Item "$repo/tests/build/php/zprobe" $temp.FullName -Recurse
    Copy-Item "$repo/tests/build/php/test.php" $temp.FullName
    foreach ($file in Get-ChildItem "$temp/zprobe" -Recurse -File) {
        $rel = $file.FullName.Substring($temp.FullName.Length + 1).Replace('\','/')
        $sources += @{path=$rel; dest="usr/src/$rel"}
    }
    $sources += @{path='test.php'; dest='opt/test.php'}
    $id = "test-zprobe-$($Minor.Replace('.','-'))"
    $recipe = @{
        id=$id; version='1'; rootfs='msys2'
        entrypoint=@('/usr/local/bin/php', '/opt/test.php')
        path=@('usr/local/bin','usr/bin')
        stages=@(
            @{name='base'; sources=@(@{image="$ref@$digest"})},
            @{name='build'; sources=$sources; shell='msys2'; env=@{PHP_INI_DIR=$php.env.PHP_INI_DIR}; build=@(
                'printf "[options]\nArchitecture = auto\nSigLevel = Never\n" >/tmp/offline.conf && pacman -U --noconfirm --config /tmp/offline.conf /var/cache/quasidock-pkgs/devel/*.pkg.tar.zst',
                'cd /usr/src/zprobe && phpize && ./configure && make -j"$(nproc)" && make install && docker-php-ext-enable --ini-name zprobe.ini zprobe'
            )}
        )
    }
    $file = Join-Path $temp.FullName 'quasidock.json'
    [IO.File]::WriteAllText($file, ($recipe | ConvertTo-Json -Depth 12), [Text.UTF8Encoding]::new($false))
    Invoke-Native build $file
    if ($LASTEXITCODE) { throw "zprobe build failed for $ref" }
    foreach ($sandbox in 'soft','low') {
        $out = (Invoke-Native run --rm "--sandbox=$sandbox" $id | Out-String)
        if ($LASTEXITCODE -ne 255 -or $out -match '(?m)^FAIL' -or $out -notmatch 'shutdown ok' -or ([regex]::Matches($out,'(?m)^ok   ').Count -ne 27)) {
            throw "zprobe failed for $ref under $sandbox, exit $LASTEXITCODE. $out"
        }
    }
} finally {
    if ((Resolve-Path -LiteralPath $temp.FullName).Path -eq $temp.FullName -and $temp.Parent.FullName -eq $parent.TrimEnd('\')) {
        Remove-Item -LiteralPath $temp.FullName -Force -Recurse
    }
}
