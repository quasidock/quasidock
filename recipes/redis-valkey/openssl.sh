#!/bin/sh
set -eu

perl Configure mingw64 no-shared no-asm no-tests no-docs no-apps no-module --prefix="$PREFIX" --libdir=lib
make build_generated $(sed -n '/^GENERATED=/,/[^\\]$/p' Makefile | tr ' ' '\n' | grep '[.][ch]$')
make -n build_libs | grep -e ' -c -o ' | tr '\n' '\0' | xargs -0 -P "$(nproc)" -n 1 sh -c
make build_sw
make install_dev
cp LICENSE.txt "$PREFIX/LICENSE.openssl"
