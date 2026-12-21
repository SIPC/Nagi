#!/usr/bin/env bash
set -euo pipefail

usage() {
  echo 'Usage: bash scripts/docker-build.sh {web|android} [--offline]' >&2
  exit 2
}

target=${1:-}
case $target in web|android) ;; *) usage ;; esac
shift
offline=()
network=()
case $# in
  0) ;;
  1) [[ $1 == --offline ]] || usage; offline=(--offline); network=(--network none) ;;
  *) usage ;;
esac

export DOCKER_CONTEXT=desktop-linux
root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)
key=$(printf '%s' "$root" | sha256sum)
key=${key:0:24}
prefix=nagi-docker-build-v1
name=$prefix-$target-$key-$$

exec 9>>/tmp/nagi-desktop-linux-validation.lock
flock -n 9 || { echo 'Docker Desktop validation slot is occupied' >&2; exit 2; }
if [[ $(docker info --format '{{.CgroupVersion}} {{.CPUCfsQuota}} {{.MemoryLimit}} {{.SwapLimit}}') != '2 true true true' ]]; then
  echo 'Docker Desktop must support cgroup v2 CPU, memory and swap limits' >&2
  exit 2
fi

mounts=(--mount "type=bind,src=$root,dst=/src,readonly")
case $target in
  web)
    image=node:24.14.1
    work=/src/web
    artifact=/tmp/nagi-web-dist
    # Docker needs a mount point under the read-only source bind.
    [[ ! -L $root/web/node_modules ]] || { echo 'web/node_modules must not be a symlink' >&2; exit 2; }
    mkdir -p -- "$root/web/node_modules"
    mounts+=(--mount "type=volume,src=$prefix-pnpm,dst=/pnpm,volume-nocopy"
             --mount "type=volume,src=$prefix-web-$key,dst=$work/node_modules,volume-nocopy")
    envs=(-e COREPACK_HOME=/pnpm/corepack -e NODE_OPTIONS=--max-old-space-size=2048 -e RAYON_NUM_THREADS=1)
    build='
      pnpm() { corepack pnpm@10.33.0 "$@"; }
      time (
        pnpm install "$@" --frozen-lockfile --store-dir=/pnpm/store --child-concurrency=1 --network-concurrency=2
        pnpm build --outDir /tmp/nagi-web-dist
      )
      test -s /tmp/nagi-web-dist/index.html'
    ;;
  android)
    image=golang:1.26.12
    work=/src/android
    artifact=/work/build/app/outputs/apk/debug/app-debug.apk
    sdk=$(realpath -e -- "${ANDROID_HOME:?Set ANDROID_HOME to an Android SDK with API 36}")
    jdk=$(realpath -e -- "${JAVA_HOME:?Set JAVA_HOME to a Linux JDK 21}")
    [[ -d $sdk/platforms/android-36 && -x $jdk/bin/java ]] || { echo 'Missing Android API 36 or Linux JDK' >&2; exit 2; }
    mounts+=(--mount "type=bind,src=$sdk,dst=/sdk,readonly"
             --mount "type=bind,src=$jdk,dst=/jdk,readonly"
             --mount "type=volume,src=$prefix-gradle,dst=/gradle,volume-nocopy"
             --mount "type=volume,src=$prefix-android-$key,dst=/work,volume-nocopy")
    if [[ -n ${NAGI_JAVA_CONFIG:-} ]]; then
      mounts+=(--mount "type=bind,src=$(realpath -e -- "$NAGI_JAVA_CONFIG"),dst=/etc/java-21-openjdk,readonly")
    fi
    envs=(-e JAVA_HOME=/jdk -e ANDROID_HOME=/sdk -e ANDROID_USER_HOME=/work/android-user -e GRADLE_USER_HOME=/gradle)
    build='
      export PATH="$JAVA_HOME/bin:$PATH"
      time bash ./gradlew "$@" --no-daemon --no-parallel --max-workers=1 --no-configuration-cache \
        --project-cache-dir=/work/project-cache --init-script=/src/scripts/docker-build.gradle \
        -Pkotlin.project.persistent.dir=/work/kotlin -Pkotlin.compiler.execution.strategy=in-process \
        -Dorg.gradle.jvmargs="-Xmx1792m -XX:ActiveProcessorCount=1 -XX:+UseSerialGC -Dfile.encoding=UTF-8" \
        :app:assembleDebug testDebugUnitTest
      test -s /work/build/app/outputs/apk/debug/app-debug.apk'
    ;;
esac

# Check the actual cgroup before invoking any build tools, not just Docker's requested limits.
check_limits='
  read -r quota period < /sys/fs/cgroup/cpu.max
  if ! [[ $quota =~ ^[0-9]+$ && $period =~ ^[0-9]+$ && $quota -eq $((2 * period)) &&
    $(cat /sys/fs/cgroup/memory.max) == 4294967296 && $(cat /sys/fs/cgroup/memory.swap.max) == 0 ]]; then
    echo "Docker did not enforce 2 CPUs and 4 GiB including swap" >&2
    exit 2
  fi
  printf "cpu.max=%s %s; memory.max=%s; memory.swap.max=%s\n" "$quota" "$period" \
    "$(cat /sys/fs/cgroup/memory.max)" "$(cat /sys/fs/cgroup/memory.swap.max)"
  TIMEFORMAT="real=%3R s"
'
docker create --pull=never --name "$name" --cpus 2 --memory 4g --memory-swap 4g --pids-limit 192 \
  "${network[@]}" "${mounts[@]}" "${envs[@]}" --workdir "$work" \
  --entrypoint /bin/bash "$image" -euc "$check_limits$build" bash "${offline[@]}" >/dev/null
trap 'docker rm -f "$name" >/dev/null' EXIT
docker inspect --format '{{range .Mounts}}{{println .Type .Name .Destination .RW}}{{end}}' "$name"
docker start --attach "$name"
status=$(docker inspect --format '{{.State.ExitCode}}' "$name")
(( status == 0 )) || exit "$status"

mkdir -p -- "$root/dist/docker"
out=$(mktemp -d "$root/dist/docker/$target.XXXXXX")
if [[ $target == web ]]; then
  docker cp "$name:$artifact" "$out/dist"
  echo "Web dist: $out/dist"
else
  docker cp "$name:$artifact" "$out/"
  echo "Android APK: $out/app-debug.apk"
fi
