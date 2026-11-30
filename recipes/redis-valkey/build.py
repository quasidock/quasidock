"""Build the pinned upstream server and CLI with the Quasidock Win32 port."""

import argparse
from concurrent.futures import ThreadPoolExecutor
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys


def make_sources(directory, variable):
    makefile = (directory / "Makefile").read_text(encoding="utf-8").replace("\\\n", " ")
    match = re.search(rf"^{variable}\s*=(.*)$", makefile, re.MULTILINE)
    if match is None:
        raise ValueError(f"{variable} missing in {directory / 'Makefile'}")
    return [directory / Path(name).with_suffix(".c") for name in match[1].split()]


def compatibility_headers(directory, port):
    for name in (
        "arpa/inet.h", "dlfcn.h", "glob.h", "grp.h", "netdb.h", "netinet/in.h", "netinet/tcp.h",
        "poll.h", "sys/file.h", "sys/ioctl.h", "sys/mman.h", "sys/param.h",
        "sys/resource.h", "sys/select.h", "sys/socket.h", "sys/uio.h", "sys/un.h",
        "sys/utsname.h", "sys/wait.h", "syslog.h", "termios.h",
    ):
        path = directory / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text('#include "posix.h"\n', encoding="utf-8")
    shutil.copyfile(port / "ae-winsock.c", directory / "ae-winsock.c")


def compile_objects(compiler, cache, jobs, units):
    def compile_one(unit):
        source, options = unit
        output = cache / source.with_suffix(".o")
        output.parent.mkdir(parents=True, exist_ok=True)
        result = subprocess.run(
            [compiler, "-std=gnu11", "-O2", "-D_FILE_OFFSET_BITS=64",
             "-D_WIN32_WINNT=0x0a00", "-mno-ms-bitfields", "-ffile-prefix-map=" + str(Path.cwd()) + "=.",
             *options, "-c", str(source), "-o", str(output)],
            stdout=subprocess.PIPE, stderr=subprocess.STDOUT, encoding="utf-8", errors="replace",
        )
        return result.returncode, result.stdout

    failed = False
    with ThreadPoolExecutor(max_workers=jobs) as pool:
        for code, log in pool.map(compile_one, units.items()):
            if log:
                print(log, end="", flush=True)
            failed |= code != 0
    if failed:
        sys.exit(1)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("engine", choices=("redis", "valkey"))
    parser.add_argument("--compiler", default="cc.exe")
    parser.add_argument("--archiver", default="ar.exe")
    parser.add_argument("--openssl", type=Path)
    parser.add_argument("--prefix", type=Path, default=os.environ.get("PREFIX"))
    parser.add_argument("--jobs", type=int, default=min(16, os.cpu_count() or 1))
    args = parser.parse_args()
    prefix = args.prefix.absolute()
    openssl = args.openssl.absolute() if args.openssl else prefix
    port = Path("quasidock")
    build = Path("native")
    src, deps = Path("src"), Path("deps")
    compatibility_headers(build / "include", port)
    (src / "release.h").write_text(
        '#define REDIS_GIT_SHA1 "00000000"\n'
        '#define REDIS_GIT_DIRTY "0"\n'
        '#define REDIS_BUILD_ID "quasidock-win64"\n'
        '#include "version.h"\n'
        '#define REDIS_BUILD_ID_RAW REDIS_VERSION REDIS_BUILD_ID REDIS_GIT_DIRTY REDIS_GIT_SHA1\n',
        encoding="utf-8",
    )

    valkey = args.engine == "valkey"
    engine = "ENGINE" if valkey else "REDIS"
    server = make_sources(src, engine + "_SERVER_OBJ")
    if valkey:
        server += make_sources(src, "ENGINE_TRACE_OBJ")
    cli = make_sources(src, engine + "_CLI_OBJ")
    includes = [port, build / "include", openssl / "include",
                deps / "hdr_histogram", deps / "fpconv", deps / "fast_float",
                deps / "linenoise", deps / "lua/src"]
    definitions = ["USE_OPENSSL=1", "BUILD_TLS_MODULE=0", "REDIS_STATIC="]
    if valkey:
        includes += [deps / "libvalkey/include", deps / "lz4"]
        definitions += ["LUA_ENABLED", "STATIC_LUA=1", "QD_VALKEY"]
    else:
        includes += [deps / "hiredis", deps / "xxhash", deps / "tre/local_includes",
                     deps / "croaring/include"]
        definitions += ["TRE_REGEX_T_FIELD=value", "USE_LOCAL_TRE_H", "ROARING_DISABLE_X64=1", "DISABLENEON=1"]
    common = [*["-I" + str(p) for p in includes], *["-D" + d for d in definitions]]
    units = {}

    def add(sources, options):
        for source in sources:
            units[source] = options
        return sources

    add(dict.fromkeys(server + cli), common + ["-include", str(port / "posix.h")])
    platform = add([port / "win32.c", port / "posix.c", port / "runtime.c"], common)
    histogram = add([deps / "hdr_histogram/hdr_histogram.c"],
                    common + ["-Isrc", '-DHDR_MALLOC_INCLUDE="hdr_redis_malloc.h"'])
    fpconv = add([deps / "fpconv/fpconv_dtoa.c"], common)
    lua_dir = deps / "lua/src"
    lua = add(make_sources(lua_dir, "CORE_O") + make_sources(lua_dir, "LIB_O"),
              ["-DENABLE_CJSON_GLOBAL", "-DLUA_USE_APICHECK",
               "-Dstrcasecmp=_stricmp", "-Dstrncasecmp=_strnicmp"])
    console = add([deps / "linenoise/linenoise.c"], common + ["-include", str(port / "posix.h")])
    if valkey:
        client_dir = deps / "libvalkey"
        client_sources = sorted(path for path in (client_dir / "src").glob("*.c")
                                if path.name not in ("rdma.c", "sds.c"))
        client = add(client_sources, ["-I" + str(p) for p in (
            client_dir / "include/valkey", client_dir / "src", src, openssl / "include",
        )])
        compression = add(sorted((deps / "lz4").glob("*.c")), ["-DXXH_NAMESPACE=VALKEY_LZ4_"])
        lua += add(sorted((src / "modules/lua").glob("*.c")),
                   common + ["-include", str(port / "posix.h")])
    else:
        client_dir = deps / "hiredis"
        client = add(make_sources(client_dir, "OBJ") + make_sources(client_dir, "SSL_OBJ"),
                     ["-I" + str(openssl / "include")])
        tre_dir, roaring = deps / "tre", deps / "croaring"
        compression = add(make_sources(tre_dir, "TRE_OBJ"),
                          common + ["-I" + str(tre_dir), "-I" + str(tre_dir / "lib")])
        compression += add(make_sources(roaring, "ROARING_SRC"),
                           common + ["-I" + str(roaring / "src")])
        compression += add([deps / "xxhash/xxhash.c"], common)

    print(f"Compiling {args.engine} ({len(units)} translation units)", flush=True)
    compile_objects(args.compiler, build, args.jobs, units)
    client_archive = build / "libclient.a"
    subprocess.run(
        [args.archiver, "rcs", str(client_archive),
         *[str(build / source.with_suffix(".o")) for source in client]],
        check=True,
    )
    (prefix / "bin").mkdir(parents=True, exist_ok=True)
    for name, sources in (
        ("server", server + histogram + compression + lua),
        ("cli", cli + console + (histogram if not valkey else [])),
    ):
        objects = [str(build / path.with_suffix(".o")) for path in dict.fromkeys(sources + fpconv + platform)]
        output = prefix / "bin" / f"{args.engine}-{name}.exe"
        subprocess.run(
            [args.compiler, "-static", "-s", "-Wl,--no-insert-timestamp",
             "-o", str(output), *objects, str(client_archive), str(openssl / "lib/libssl.a"),
             str(openssl / "lib/libcrypto.a"), "-lwinpthread", "-lws2_32",
             "-lcrypt32", "-lbcrypt", "-ladvapi32", "-lgdi32", "-liphlpapi"],
            check=True,
        )

    notices = {
        "fpconv": "LICENSE.txt", "hdr_histogram": "LICENSE.txt", "lua": "COPYRIGHT",
        **({"libvalkey": "COPYING", "lz4": "LICENSE"} if valkey else
           {"croaring": "LICENSE", "hiredis": "COPYING", "tre": "LICENSE", "xxhash": "LICENSE"}),
    }
    licenses = prefix / "licenses"
    licenses.mkdir(exist_ok=True)
    for dependency, notice in notices.items():
        shutil.copyfile(deps / dependency / notice, licenses / f"{dependency}.txt")


if __name__ == "__main__":
    main()
