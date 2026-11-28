#!/bin/sh
set -eu

mode=$1
engine=$2
version=$3
gradle_version=$4
root=$PWD
tools=$root/.quasidock
export JAVA_HOME="$tools/jdk"
export JAVA_TOOL_OPTIONS='-Dfile.encoding=UTF-8 -Duser.language=en -Duser.country=US -Duser.timezone=UTC -Djavax.net.ssl.trustStoreType=Windows-ROOT-LOCALMACHINE'
export GRADLE_USER_HOME="$root/.gradle-home"
export QUASIDOCK_SEARCH_ROOT="$root"

case $engine in
    elasticsearch) archive_name="elasticsearch-$version-windows-x86_64.zip" ;;
    opensearch) archive_name="opensearch-min-$version-windows-x64.zip" ;;
    *) exit 2 ;;
esac

patch -p1 < "$tools/build.patch"

set -- --console=plain --no-daemon --no-parallel --max-workers=4 --no-build-cache \
    -Dbuild.snapshot=false -Porg.gradle.java.installations.auto-download=false \
    --init-script "$tools/repositories.gradle" :distribution:archives:windows-zip:assemble
if [ "$engine" = elasticsearch ]; then
    # Multi-release JARs compile against several JDKs in addition to Gradle's JDK 21.
    set -- "-Porg.gradle.java.installations.paths=$tools/jdk22,$tools/jdk25,$tools/jdk26,$tools/jdk27" "$@"
    # The release build takes the public license verification key as an input.
    unzip -p "$tools/release-key.jar" public.key > "$tools/public.key"
    test -s "$tools/public.key"
    set -- "-Dlicense.key=$tools/public.key" "$@"
fi
if [ "$mode" = build ]; then
    export QUASIDOCK_SEARCH_OFFLINE=1
    set -- --offline "$@"
fi

java="$JAVA_HOME/bin/java.exe"
gradle="$tools/gradle/lib"
"$java" -Xms64m -Xmx64m "-javaagent:$gradle/agents/gradle-instrumentation-agent-$gradle_version.jar" \
    -Dorg.gradle.appname=gradle -jar "$gradle/gradle-gradle-cli-main-$gradle_version.jar" "$@"

if [ "$mode" = vendor ]; then
    "$java" "$tools/GradleVendor.java" "$GRADLE_USER_HOME" "$root/vendor"
else
    archive="distribution/archives/windows-zip/build/distributions/$archive_name"
    mkdir -p unpacked
    unzip -q "$archive" -d unpacked
    cp -R "unpacked/$engine-$version/." "$PREFIX/"
    mkdir -p "$PREFIX/config/jvm.options.d"
    printf '%s\n' -Xms512m -Xmx512m > "$PREFIX/config/jvm.options.d/10-quasidock.options"
    if [ "$engine" = opensearch ]; then
        sed -i 's@-javaagent:agent/@-javaagent:${OPENSEARCH_HOME}/agent/@' "$PREFIX/config/jvm.options"
        # Bootstrap checks this directory even for the core distribution.
        mkdir -p "$PREFIX/plugins/lib"
        touch "$PREFIX/plugins/lib/.keep"
    fi
fi
