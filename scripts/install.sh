#!/bin/sh
# Nagi 面板一键安装脚本。
#
#   curl -fsSL https://github.com/SIPC/Nagi/releases/latest/download/install.sh | sh
#   curl -fsSL https://github.com/SIPC/Nagi/releases/latest/download/install.sh | sh -s -- --port 28443
#   curl -fsSL https://github.com/SIPC/Nagi/releases/latest/download/install.sh | NAGI_STANDBY=<配对码> sh   # 备用面板
#   curl -fsSL https://github.com/SIPC/Nagi/releases/latest/download/install.sh | sh -s -- --channel pre   # 最新的预发布版
#
# 没有 Docker 时自动安装（面板带内嵌节点时需要）；下载 nagi、校验 SHA-256、安装到 /usr/local/bin/nagi
# 并注册为 nagi 命令，以 systemd 服务 nagi-server 运行面板。首次安装后打印初始化链接。
# 已经安装过时再执行一次即为升级。
# 节点不用这个脚本：在面板的节点页复制安装命令。
set -eu

# 输出语言：环境变量 NAGI_LANG（zh-CN 或 en）优先，其次是系统语言；系统没有设置语言（空、C、POSIX）时用安装时记下的
# （/etc/nagi/lang），再没有就用中文。中文以外的语言用英文，和 nagi 命令一致（见 docs/ui.md#多语言）。
EN=""
L="${NAGI_LANG:-${LC_ALL:-${LC_MESSAGES:-${LANG:-}}}}"
case "$L" in "" | C | C.* | POSIX) L=$(cat /etc/nagi/lang 2>/dev/null || true) ;; esac
case "$L" in "" | zh*) ;; *) EN=1 ;; esac

REPO="SIPC/Nagi"
BIN=/usr/local/bin/nagi
SERVICE=nagi-server
UNIT=/etc/systemd/system/$SERVICE.service

VERSION=latest
# CHANNEL：不指定版本时装哪个渠道的最新版本，stable（默认，只装正式版）或 pre（也装预发布版，见 docs/development.md#预发布版本）。
CHANNEL="${NAGI_CHANNEL:-stable}"
VERSION_SET=""
DATA_DIR=""
PORT=""
NO_AGENT=""
# 配对码用环境变量 NAGI_STANDBY 传，不出现在进程参数里。读完就清掉，不传给 Docker 安装脚本等子进程。
STANDBY="${NAGI_STANDBY:-}"
unset NAGI_STANDBY
# STANDBY_ARG：配对码是用 --standby 参数给的（旧写法，安装期间本机其他用户能从进程参数里读到）。
STANDBY_ARG=""
# STANDBY_WRITTEN：已经写了配对码文件（见 write_standby_env），出错退出时由 on_exit 清掉。
STANDBY_WRITTEN=""
DOWNLOAD_URL="${NAGI_DOWNLOAD_URL:-}"
DOCKER_MIRROR=""

usage() {
  if [ -n "$EN" ]; then
    cat <<'EOF'
Usage: install.sh [options]

  --version <version>     Install this version, such as v0.1.0 or v0.38.0-pre.1 (default: the latest stable version)
  --channel <channel>     Which channel's latest version to install when no version is given: stable (default)
                          or pre (includes pre-releases). You can also set NAGI_CHANNEL. This only affects this
                          install. Choose the channel for later panel updates in Settings → About
  --port <port>           Panel port (default: chosen at random on first start)
  --no-agent              Run only the panel, without the built-in node (for a machine that doesn't run projects)
  --standby <code>        Install as a standby panel (generate the pairing code in Settings → Standby panels on
                          the primary panel). Setting NAGI_STANDBY instead keeps the code out of process arguments:
                          curl … | NAGI_STANDBY=<pairing-code> sh (run as root, without sudo before sh)
  --data-dir <directory>  Data directory (default: /var/lib/nagi)
  --download-url <url>    Download nagi-linux-<arch> and SHA256SUMS from this address (a mirror or internal server).
                          You can also set NAGI_DOWNLOAD_URL
  --docker-mirror <name>  Package mirror used when installing Docker automatically: Aliyun or AzureChinaCloud
                          (on networks in mainland China the default is Aliyun, and files from GitHub are
                          downloaded through a proxy)
  -h, --help              Show this help

The output follows the system language. Set NAGI_LANG=zh-CN or NAGI_LANG=en to choose one.

Run this script again to upgrade. Only nagi is replaced; service settings (port, data directory, built-in node) stay the same.
EOF
    return
  fi
  cat <<'EOF'
用法：install.sh [选项]

  --version <版本>        安装指定版本，例如 v0.1.0 或 v0.38.0-pre.1（默认最新的正式版）
  --channel <渠道>        不指定版本时安装哪个渠道的最新版本：stable（默认，正式版）或 pre（含预发布版），
                          也可用环境变量 NAGI_CHANNEL 指定。只决定这次安装的版本，面板之后一键更新的渠道在「设置 → 关于」中选择
  --port <端口>           面板端口（默认首次启动时随机选择）
  --no-agent              只运行面板，不带内嵌节点（面板单独放在一台不运行项目的机器上）
  --standby <配对码>      作为备用面板安装（配对码在主面板「设置 → 备用面板」中生成）。
                          建议改用环境变量 NAGI_STANDBY 指定，配对码不出现在进程参数里：
                          curl … | NAGI_STANDBY=<配对码> sh（以 root 执行，不要在 sh 前加 sudo）
  --data-dir <目录>       数据目录（默认 /var/lib/nagi）
  --download-url <地址>   从该地址下载 nagi-linux-<架构> 和 SHA256SUMS（镜像或内网），
                          也可用环境变量 NAGI_DOWNLOAD_URL 指定
  --docker-mirror <名称>  自动安装 Docker 时使用的软件源镜像：Aliyun 或 AzureChinaCloud
                          （检测到中国大陆网络时默认用 Aliyun，并经加速代理下载 GitHub 上的文件）
  -h, --help              显示帮助

输出语言跟随系统，也可用环境变量 NAGI_LANG=zh-CN 或 NAGI_LANG=en 指定。

已安装时再次执行即为升级：只更换 nagi，服务配置（端口、数据目录、是否带内嵌节点）保持不变。
EOF
}

# say、fail 的两个参数是同一句话的中文和英文，按 EN 选一个；只给一个时原样输出。
say() {
  [ -z "$EN" ] || [ $# -lt 2 ] || shift
  printf '%s\n' "$1"
}
fail() {
  printf '%s%s\n' "$(say '错误：' 'Error: ')" "$(say "$@")" >&2
  exit 1
}
need_value() { [ $# -ge 2 ] && [ -n "$2" ] || fail "$1 需要一个值" "$1 needs a value"; }

while [ $# -gt 0 ]; do
  case "$1" in
    --version) need_value "$@"; VERSION="$2"; VERSION_SET=1; shift 2 ;;
    --channel) need_value "$@"; CHANNEL="$2"; shift 2 ;;
    --port) need_value "$@"; PORT="$2"; shift 2 ;;
    --no-agent) NO_AGENT=1; shift ;;
    --standby) need_value "$@"; STANDBY="$2"; STANDBY_ARG=1; shift 2 ;;
    --data-dir) need_value "$@"; DATA_DIR="$2"; shift 2 ;;
    --download-url) need_value "$@"; DOWNLOAD_URL="$2"; shift 2 ;;
    --docker-mirror) need_value "$@"; DOCKER_MIRROR="$2"; shift 2 ;;
    -h | --help) usage; exit 0 ;;
    *) fail "未知参数 $1（--help 查看用法）" "Unknown option $1 (see --help)" ;;
  esac
done

if [ -n "$STANDBY_ARG" ]; then
  say "注意：配对码写在命令参数里，安装期间本机其他用户可以看到。建议改用环境变量：先执行 sudo -i 切换到 root，再执行 curl … | NAGI_STANDBY=<配对码> sh" "Note: the pairing code is in the command arguments, so other users on this machine can see it during the install. Use an environment variable instead: run sudo -i to switch to root, then curl … | NAGI_STANDBY=<pairing-code> sh" >&2
fi

if [ -n "$PORT" ]; then
  case "$PORT" in *[!0-9]*) fail "端口须为数字" "The port must be a number" ;; esac
  { [ "$PORT" -ge 1 ] && [ "$PORT" -le 65535 ]; } || fail "端口须在 1～65535 之间" "The port must be between 1 and 65535"
  { [ "$PORT" -ne 80 ] && [ "$PORT" -ne 443 ]; } || fail "80 和 443 端口保留给项目域名，请使用其他面板端口" "Ports 80 and 443 are reserved for project domains. Use another panel port"
fi
case "$DATA_DIR" in "" | /*) ;; *) fail "数据目录须为绝对路径" "The data directory must be an absolute path" ;; esac
case "$CHANNEL" in stable | pre) ;; *) fail "更新渠道须为 stable 或 pre" "The update channel must be stable or pre" ;; esac
if [ -n "$VERSION_SET" ]; then
  case "$VERSION" in v[0-9]*.[0-9]*.[0-9]*) ;; *) fail "版本号须为 v<主>.<次>.<修订>，例如 v0.38.0 或 v0.38.0-pre.1" "The version must be v<major>.<minor>.<patch>, for example v0.38.0 or v0.38.0-pre.1" ;; esac
fi

# >>> 共用代码开始：scripts/install.sh 与 internal/server/api/install.go 中的这一段须保持一致（有测试检查）。
# 用到调用方定义的 say、fail、BIN、ARCH、TMP（临时目录）、DOCKER_MIRROR、BASE（下载地址）。

# 中国大陆网络（见 docs/guide/install.md#中国大陆服务器）：detect_cn 检测到以后 CN=1，GitHub 上的文件经加速代理下载，
# Docker 用阿里云的软件源，并配置 Docker Hub 镜像加速。代理和加速地址都是第三方服务，按顺序试，失效了换下一个。
# 两个列表在 Go 里也有一份（release.GitHubProxies：一键升级时换代理用；api.DefaultRegistryMirrors：界面上的默认加速），有测试检查一致。
GH_PROXIES="https://ghfast.top/ https://gh-proxy.com/ https://ghproxy.net/"
REGISTRY_MIRRORS='"https://docker.m.daocloud.io", "https://docker.1ms.run"'
CN=""
# GH_PROXY 是下载 nagi 时实际用上的代理（没用代理时为空），记下来给面板上的一键升级用。
GH_PROXY=""

# detect_cn 判断本机是否在中国大陆网络：按 Cloudflare 看到的所在地；查不到时看能不能连上 GitHub。
detect_cn() {
  LOC=$(curl -fsS --max-time 5 https://www.cloudflare.com/cdn-cgi/trace 2>/dev/null | sed -n 's/^loc=//p' || true)
  if [ -n "$LOC" ]; then
    [ "$LOC" != CN ] || CN=1
  elif ! curl -fsS --max-time 8 -o /dev/null https://github.com 2>/dev/null; then
    CN=1
  fi
  [ -z "$CN" ] || say "检测到中国大陆网络，GitHub 上的文件经加速代理下载，Docker 使用国内镜像" "Mainland China network detected. Files from GitHub are downloaded through a proxy and Docker uses mirrors in China"
}

# gh_urls 列出下载 GitHub 上一个文件可以用的地址，每行一个：中国大陆网络时先列加速代理，最后是原地址。
gh_urls() {
  if [ -n "$CN" ]; then
    for P in $GH_PROXIES; do printf '%s%s\n' "$P" "$1"; done
  fi
  printf '%s\n' "$1"
}

# gh_fetch 把 GitHub 上的文件 $1 下载到 $2，按 gh_urls 的顺序试。
gh_fetch() {
  for U in $(gh_urls "$1"); do
    curl -fsSL --retry 2 --connect-timeout 10 --speed-limit 1024 --speed-time 30 -o "$2" "$U" && return 0
  done
  return 1
}

# compose_version 打印 docker compose 插件的版本号（不带 v），没有插件时失败。
compose_version() {
  docker compose version --short 2>/dev/null | sed 's/^v//'
}

# compose_ok：compose 插件存在且不低于 2.24。
compose_ok() {
  CV=$(compose_version) || return 1
  case "$CV" in [0-9]*.[0-9]*) ;; *) return 1 ;; esac
  MAJOR=${CV%%.*}
  REST=${CV#*.}
  MINOR=${REST%%[!0-9]*}
  [ "$MAJOR" -gt 2 ] || { [ "$MAJOR" -eq 2 ] && [ "$MINOR" -ge 24 ]; }
}

# install_compose 安装或升级 compose 插件：先用系统的包管理器（Docker 官方软件源里有 docker-compose-plugin），
# 不行再从 GitHub 下载到 /usr/local/lib/docker/cli-plugins（优先于系统目录里的旧版本）。
install_compose() {
  if command -v apt-get >/dev/null 2>&1; then
    apt-get install -y -q docker-compose-plugin >/dev/null 2>&1 && compose_ok && return 0
  elif command -v dnf >/dev/null 2>&1; then
    dnf install -y -q docker-compose-plugin >/dev/null 2>&1 && compose_ok && return 0
  elif command -v yum >/dev/null 2>&1; then
    yum install -y -q docker-compose-plugin >/dev/null 2>&1 && compose_ok && return 0
  fi
  case "$ARCH" in amd64) CARCH=x86_64 ;; *) CARCH=aarch64 ;; esac
  mkdir -p /usr/local/lib/docker/cli-plugins
  COMPOSE_URL="https://github.com/docker/compose/releases/download/v2.40.3/docker-compose-linux-$CARCH"
  curl -fsSL --retry 2 --connect-timeout 10 --max-time 60 "$COMPOSE_URL.sha256" -o "$TMP/compose.sha256" || return 1
  gh_fetch "$COMPOSE_URL" "$TMP/docker-compose" || return 1
  if command -v sha256sum >/dev/null 2>&1; then CSHA=sha256sum; else CSHA="shasum -a 256"; fi
  CWANT=$(awk '{print $1}' "$TMP/compose.sha256")
  CGOT=$($CSHA "$TMP/docker-compose" | awk '{print $1}') || return 1
  [ -n "$CWANT" ] && [ "$CWANT" = "$CGOT" ] || return 1
  install -m 0755 "$TMP/docker-compose" /usr/local/lib/docker/cli-plugins/docker-compose
}

# registry_mirrors 在中国大陆网络时给 Docker 配置 Docker Hub 镜像加速，部署时拉取镜像不会卡住。
# 只在还没有 /etc/docker/daemon.json 时写，已有的配置不动；写完让 Docker 重新加载配置，不会重启容器。
registry_mirrors() {
  [ -n "$CN" ] && [ ! -e /etc/docker/daemon.json ] || return 0
  mkdir -p /etc/docker
  printf '{\n  "registry-mirrors": [%s]\n}\n' "$REGISTRY_MIRRORS" >/etc/docker/daemon.json
  say "已配置 Docker Hub 镜像加速：/etc/docker/daemon.json" "Docker Hub registry mirrors configured: /etc/docker/daemon.json"
  MIRRORS_ADDED=1
}

# ensure_docker 确保 Docker 和 compose 插件（2.24 或更新）可用：没有 Docker 时用官方脚本 get.docker.com 安装
# （DOCKER_MIRROR 非空时作为它的 --mirror 参数；中国大陆网络时默认用 Aliyun），并启动 Docker；compose 插件缺失或过旧时单独安装。
ensure_docker() {
  if ! command -v docker >/dev/null 2>&1; then
    say "未找到 Docker，使用官方脚本 get.docker.com 安装……" "Docker not found. Installing it with the official get.docker.com script…"
    [ -z "$CN" ] || [ -n "$DOCKER_MIRROR" ] || DOCKER_MIRROR=Aliyun
    curl -fsSL --retry 3 --max-time 60 -o "$TMP/get-docker.sh" https://get.docker.com ||
      fail "下载 Docker 安装脚本失败，请先手动安装 Docker：https://docs.docker.com/engine/install/" "Couldn't download the Docker install script. Install Docker manually first: https://docs.docker.com/engine/install/"
    if [ -n "$DOCKER_MIRROR" ]; then
      sh "$TMP/get-docker.sh" --mirror "$DOCKER_MIRROR"
    else
      sh "$TMP/get-docker.sh"
    fi || fail "安装 Docker 失败，请先手动安装 Docker：https://docs.docker.com/engine/install/" "Couldn't install Docker. Install it manually first: https://docs.docker.com/engine/install/"
  fi
  MIRRORS_ADDED=""
  registry_mirrors
  if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
    systemctl enable --now docker >/dev/null 2>&1 || true
    [ -z "$MIRRORS_ADDED" ] || systemctl reload docker >/dev/null 2>&1 || true
  fi
  docker info >/dev/null 2>&1 || fail "Docker 未运行，请检查后重试：systemctl status docker" "Docker isn't running. Check it and try again: systemctl status docker"
  if ! compose_ok; then
    say "安装 docker compose 插件……" "Installing the docker compose plugin…"
    install_compose || true
    compose_ok || fail "docker compose 插件缺失或版本低于 2.24，请手动安装：https://docs.docker.com/compose/install/linux/" "The docker compose plugin is missing or older than 2.24. Install it manually: https://docs.docker.com/compose/install/linux/"
  fi
  DV=$(docker --version | sed 's/^Docker version //; s/,.*//')
  say "Docker：$DV，compose：$(compose_version)" "Docker: $DV, compose: $(compose_version)"
}

# link_command 把 nagi 注册为命令：部分环境的 PATH 里没有 /usr/local/bin（例如 RHEL 系 sudo 的 secure_path），
# 在 /usr/bin 下建一个链接（已有同名的文件时不动）；并安装 bash 命令补全。
link_command() {
  if [ ! -e /usr/bin/nagi ] || [ -L /usr/bin/nagi ]; then
    ln -sf "$BIN" /usr/bin/nagi
  fi
  if [ -d /usr/share/bash-completion/completions ]; then
    "$BIN" completion bash >/usr/share/bash-completion/completions/nagi 2>/dev/null || true
  fi
  # 指定了语言时记下来：很多服务器的系统语言是 C.UTF-8，之后 nagi 命令和卸载脚本按它输出。
  if [ -n "${NAGI_LANG:-}" ]; then
    mkdir -p /etc/nagi && printf '%s\n' "$NAGI_LANG" >/etc/nagi/lang || true
  fi
}

# fetch_nagi 从 $1 下载二进制，但只信任 BASE 的校验值（自动加速代理不能提供信任依据）。
fetch_nagi() {
  curl -fL --retry 2 --connect-timeout 10 --speed-limit 1024 --speed-time 30 --progress-bar -o "$TMP/nagi" "$1/nagi-linux-$ARCH" || return 1
  curl -fsSL --retry 2 --connect-timeout 10 --max-time 60 -o "$TMP/SHA256SUMS" "$BASE/SHA256SUMS" || { say "无法从可信来源取得校验值：$BASE/SHA256SUMS" "Couldn't get checksums from the trusted source: $BASE/SHA256SUMS"; return 1; }
  WANT=$(awk -v f="nagi-linux-$ARCH" '$2 == f || $2 == "*" f { print $1 }' "$TMP/SHA256SUMS")
  [ -n "$WANT" ] || { say "SHA256SUMS 中没有 nagi-linux-$ARCH：$1" "SHA256SUMS has no entry for nagi-linux-$ARCH: $1"; return 1; }
  GOT=$($SHA "$TMP/nagi" | awk '{ print $1 }')
  [ "$WANT" = "$GOT" ] || { say "SHA-256 校验失败：应为 $WANT，实际为 $GOT（$1）" "SHA-256 mismatch: expected $WANT, got $GOT ($1)"; return 1; }
}

# download_nagi 下载 nagi 到 $TMP/nagi，校验值只从 BASE 取得，不经自动代理，
# 试运行确认能在本机运行，版本号放在 NEW_VERSION。BASE 是 GitHub Release 或 --download-url 指定的镜像；
# 是 GitHub 时按 gh_urls 的顺序试，用上的代理放在 GH_PROXY。
download_nagi() {
  if command -v sha256sum >/dev/null 2>&1; then
    SHA="sha256sum"
  elif command -v shasum >/dev/null 2>&1; then
    SHA="shasum -a 256"
  else
    fail "需要 sha256sum 或 shasum 以校验下载的文件" "sha256sum or shasum is required to verify downloads"
  fi
  case "$BASE" in
    https://github.com/*) URLS=$(gh_urls "$BASE") ;;
    *) URLS=$BASE ;;
  esac
  OK=""
  for U in $URLS; do
    say "下载 nagi（linux/$ARCH）：$U" "Downloading nagi (linux/$ARCH): $U"
    if fetch_nagi "$U"; then
      OK=1
      [ "$U" = "$BASE" ] || GH_PROXY=${U%"$BASE"}
      break
    fi
  done
  [ -n "$OK" ] || fail "下载失败：$BASE/nagi-linux-$ARCH（网络不通时可用 --download-url 指定镜像）" "Download failed: $BASE/nagi-linux-$ARCH (if the network is blocked, use --download-url to set a mirror)"
  chmod 0755 "$TMP/nagi"
  NEW_VERSION=$("$TMP/nagi" version 2>/dev/null) || fail "下载的 nagi 无法在本机运行" "The downloaded nagi can't run on this machine"
}

# <<< 共用代码结束

# ---- 环境检查 ----

[ "$(uname -s)" = "Linux" ] || fail "Nagi 仅支持 Linux" "Nagi only supports Linux"
if [ "$(id -u)" != "0" ]; then
  # sudo 不传递环境变量，NAGI_STANDBY 要在 root 的 shell 里设置。
  [ -z "$STANDBY" ] || [ -n "$STANDBY_ARG" ] || fail "请先执行 sudo -i 切换到 root，再执行安装命令（sudo 不传递环境变量 NAGI_STANDBY）" "Run sudo -i to switch to root first, then run the install command (sudo doesn't pass the NAGI_STANDBY environment variable)"
  fail "请使用 root 运行（例如 curl ... | sudo sh）" "Run this as root (for example, curl ... | sudo sh)"
fi
case "$(uname -m)" in
  x86_64 | amd64) ARCH=amd64 ;;
  aarch64 | arm64) ARCH=arm64 ;;
  *) fail "不支持的 CPU 架构 $(uname -m)，仅支持 amd64 和 arm64" "Unsupported CPU architecture $(uname -m). Only amd64 and arm64 are supported" ;;
esac
command -v curl >/dev/null 2>&1 || fail "需要 curl" "curl is required"

HAS_SYSTEMD=""
if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
  HAS_SYSTEMD=1
fi
UPGRADE=""
if [ -n "$HAS_SYSTEMD" ] && [ -f "$UNIT" ]; then
  UPGRADE=1
  # 升级只更换 nagi，沿用原有的服务配置。不在这里修改：已加入的节点按原端口连接面板，
  # 换数据目录等于另起一个面板，去掉或加上内嵌节点会让本机的容器脱离管理或多出一个节点。
  OLD_DATA_DIR=/var/lib/nagi
  OLD_PORT=""
  OLD_NO_AGENT=""
  # shellcheck disable=SC2046
  set -- $(sed -n 's/^ExecStart=//p' "$UNIT")
  while [ $# -gt 0 ]; do
    case "$1" in
      --data-dir) OLD_DATA_DIR="${2:-}"; shift ;;
      --port) OLD_PORT="${2:-}"; shift ;;
      --no-agent) OLD_NO_AGENT=1 ;;
    esac
    shift
  done
  CHANGED=""
  { [ -z "$DATA_DIR" ] || [ "$DATA_DIR" = "$OLD_DATA_DIR" ]; } || CHANGED="--data-dir"
  { [ -z "$PORT" ] || [ "$PORT" = "$OLD_PORT" ]; } || CHANGED="--port"
  { [ -z "$NO_AGENT" ] || [ -n "$OLD_NO_AGENT" ]; } || CHANGED="--no-agent"
  [ -z "$CHANGED" ] || fail "本机已安装面板，升级时不能修改 $CHANGED（现有配置见 $UNIT）。不带该参数重新执行即可升级" "The panel is already installed, and $CHANGED can't be changed during an upgrade (see $UNIT for the current settings). Run again without it to upgrade"
  DATA_DIR=$OLD_DATA_DIR
  PORT=$OLD_PORT
  NO_AGENT=$OLD_NO_AGENT
fi
[ -n "$DATA_DIR" ] || DATA_DIR=/var/lib/nagi

if [ -n "$STANDBY" ]; then
  [ -z "$UPGRADE" ] || fail "本机已安装面板，--standby 仅用于全新安装" "The panel is already installed. --standby is only for new installs"
  [ -z "$(ls -A "$DATA_DIR/panel" 2>/dev/null)" ] || fail "$DATA_DIR/panel 不为空。备用面板须使用空的数据目录，可用 --data-dir 指定其他目录" "$DATA_DIR/panel isn't empty. A standby panel needs an empty data directory. Use --data-dir to choose another one"
  NO_AGENT=1 # 备用面板不带内嵌节点（nagi server 对配对来的面板也这样处理），无需 Docker
fi

# 面板自带节点，同一台机器不能再运行一个节点：数据目录和 80/443 端口会冲突。
if [ -z "$UPGRADE" ] && [ -f /etc/systemd/system/nagi-agent.service ]; then
  [ -n "$NO_AGENT" ] || fail "本机已安装 Nagi 节点（nagi-agent 服务）。面板自带节点，同一台机器不能再运行一个节点。仅需面板时请加 --no-agent --data-dir /var/lib/nagi-panel" "A Nagi node is already installed on this machine (nagi-agent service). The panel includes a node, and one machine can't run two. To install only the panel, add --no-agent --data-dir /var/lib/nagi-panel"
  [ "$DATA_DIR" != /var/lib/nagi ] || fail "本机的 Nagi 节点使用 /var/lib/nagi，请用 --data-dir 为面板指定其他目录，例如 /var/lib/nagi-panel" "The Nagi node on this machine uses /var/lib/nagi. Use --data-dir to choose another directory for the panel, such as /var/lib/nagi-panel"
fi

# on_exit 在脚本退出时执行，$1 是退出码：删掉临时目录。备用面板没装成（出错或被中断）时不把配对码留在磁盘上：
# 还没配上对时先停下面板（免得它带着配对码反复重试，或者在脚本退出以后才配上对、之后因为缺少配对码文件起不来），
# 再删掉配对码文件；已经配上对时和成功时一样，从服务配置中去掉配对码文件。
on_exit() {
  rm -rf "$TMP"
  [ "$1" -ne 0 ] && [ -n "$STANDBY_WRITTEN" ] || return 0
  [ -f "$DATA_DIR/panel/paired" ] || systemctl stop "$SERVICE" >/dev/null 2>&1 || true
  if [ -f "$DATA_DIR/panel/paired" ]; then
    write_unit "" || true
  else
    rm -f "$STANDBY_ENV"
    say "备用面板未完成配对，已停止面板并删除配对码文件 $STANDBY_ENV。" "The standby panel didn't finish pairing. The panel was stopped and the pairing code file $STANDBY_ENV was deleted." >&2
  fi
}

# newest_version 从标准输入读版本号（每行一个），打印按语义化版本号最大的一个：先比主、次、修订号，相同时正式版大于预发布版，
# 预发布号逐段比较（数字段按数值，pre.2 < pre.10；数字段小于字母段；前面相同时段多的大）。和 internal/pkg/release.compare 一致。
newest_version() {
  awk '
    function cmp(a, b,    x, y, pa, pb, n, m, i, na, nb) {
      sub(/^v/, "", a); sub(/^v/, "", b); sub(/\+.*/, "", a); sub(/\+.*/, "", b)
      pa = index(a, "-") ? substr(a, index(a, "-") + 1) : ""; if (index(a, "-")) a = substr(a, 1, index(a, "-") - 1)
      pb = index(b, "-") ? substr(b, index(b, "-") + 1) : ""; if (index(b, "-")) b = substr(b, 1, index(b, "-") - 1)
      split(a, x, "."); split(b, y, ".")
      for (i = 1; i <= 3; i++) if (x[i] + 0 != y[i] + 0) return x[i] + 0 < y[i] + 0 ? -1 : 1
      if (pa == "" || pb == "") return pa == pb ? 0 : (pa == "" ? 1 : -1)
      n = split(pa, x, "."); m = split(pb, y, ".")
      for (i = 1; i <= n && i <= m; i++) {
        na = x[i] ~ /^[0-9]+$/; nb = y[i] ~ /^[0-9]+$/
        if (na && nb) { if (x[i] + 0 != y[i] + 0) return x[i] + 0 < y[i] + 0 ? -1 : 1 }
        else if (na != nb) return na ? -1 : 1
        else if (x[i] != y[i]) return x[i] < y[i] ? -1 : 1
      }
      return n == m ? 0 : (n < m ? -1 : 1)
    }
    /^v[0-9]+\.[0-9]+\.[0-9]+([-+][0-9A-Za-z.-]+)?$/ { if (best == "" || cmp(best, $0) < 0) best = $0 }
    END { if (best != "") print best }
  '
}

# standby_version_check 在要装的 nagi（$1，版本号）太旧时停下：v0.35.0 之前的 nagi 不读环境变量 NAGI_STANDBY 里的配对码，
# 照常安装会在空的数据目录里初始化成一个新的主面板。版本的匹配和节点安装脚本的 enrollVersionCheck 一样。
standby_version_check() {
  case "$1" in
    v0.[0-9].* | v0.[12][0-9].* | v0.3[0-4].*)
      fail "要安装的 nagi 是 $1，低于 v0.35.0，不能用这个脚本安装备用面板。请改用该版本的安装脚本 https://github.com/$REPO/releases/download/$1/install.sh，或更新 --download-url 指向的镜像后重试" "The nagi to install is $1, older than v0.35.0, and this script can't install it as a standby panel. Use that version's install script, https://github.com/$REPO/releases/download/$1/install.sh , or update the mirror set by --download-url and try again" ;;
  esac
}

TMP=$(mktemp -d)
trap 'on_exit $?' EXIT
trap 'exit 130' INT TERM HUP

detect_cn

# 面板自带节点，节点需要 Docker；只运行面板（含备用面板）时不需要。
[ -n "$NO_AGENT" ] || ensure_docker

# ---- 下载并校验 ----

OLD_VERSION=""
[ -x "$BIN" ] && OLD_VERSION=$("$BIN" version 2>/dev/null || true)

# 下载前先说清楚这次装哪个版本。latest 跟随 GitHub 的重定向得到版本号，并按它下载，免得显示的和下载的不一致；
# 查不到时仍从 latest 下载。镜像不分版本，要下载后才知道。
TARGET=""
if [ -n "$DOWNLOAD_URL" ]; then
  BASE=${DOWNLOAD_URL%/}
elif [ -z "$VERSION_SET" ] && [ "$CHANNEL" = pre ]; then
  # 预发布渠道：从发布列表（Atom，含预发布版）里取版本号最大、已经发布的一个，正式版发布后也是它。查不到就停下，不退回正式版。
  # 发布列表也列出没有 Release 的标签（发布流程失败的版本）：从大到小看 releases/download/<版本>/SHA256SUMS，
  # 没有（404）就跳过；查不了（连不上、其他错误）时换下一个地址，不悄悄退回旧版本。和 internal/pkg/release.newestInFeed 一致。
  FEED_OK=""
  for U in $(gh_urls "https://github.com/$REPO/releases.atom"); do
    TAGS=$(curl -fsSL --retry 2 --max-time 15 "$U" 2>/dev/null | grep -o "href=\"https://github.com/$REPO/releases/tag/[^\"]*\"" | sed 's|.*/tag/||; s|"$||' || true)
    [ -n "$TAGS" ] || continue
    FEED_OK=1
    DL=${U%releases.atom}releases/download
    while [ -z "$TARGET" ]; do
      T=$(printf '%s\n' "$TAGS" | newest_version)
      [ -n "$T" ] || break
      CODE=$(curl -sSL --retry 2 --max-time 15 -o /dev/null -w '%{http_code}' "$DL/$T/SHA256SUMS" 2>/dev/null || true)
      case "$CODE" in
        200) TARGET=$T ;;
        404) TAGS=$(printf '%s\n' "$TAGS" | grep -vxF "$T" || true) ;;
        *) break ;;
      esac
    done
    [ -z "$TARGET" ] || break
  done
  [ -n "$FEED_OK" ] || fail "无法从 GitHub 获取发布列表，请稍后重试，或用 --version 指定版本" "Couldn't get the release list from GitHub. Try again later, or choose a version with --version"
  [ -n "$TARGET" ] || fail "无法确认发布列表里的版本是否已经发布，请稍后重试，或用 --version 指定版本" "Couldn't confirm that the versions in the release list are published. Try again later, or choose a version with --version"
  BASE="https://github.com/$REPO/releases/download/$TARGET"
elif [ "$VERSION" = latest ]; then
  BASE="https://github.com/$REPO/releases/latest/download"
  for U in $(gh_urls "https://github.com/$REPO/releases/latest"); do
    TARGET=$(curl -sI --retry 2 --max-time 10 -o /dev/null -w '%{redirect_url}' "$U" || true)
    TARGET=${TARGET##*/}
    case "$TARGET" in
      v[0-9]*)
        BASE="https://github.com/$REPO/releases/download/$TARGET"
        break
        ;;
      *) TARGET="" ;;
    esac
  done
else
  BASE="https://github.com/$REPO/releases/download/$VERSION"
  TARGET=$VERSION
fi

if [ -z "$TARGET" ]; then
  [ -z "$OLD_VERSION" ] || say "当前版本：$OLD_VERSION" "Current version: $OLD_VERSION"
elif [ -z "$OLD_VERSION" ]; then
  say "本次安装 nagi $TARGET" "Installing nagi $TARGET"
elif [ "$OLD_VERSION" = "$TARGET" ]; then
  say "当前已是 $TARGET，重新安装一遍" "Already on $TARGET. Reinstalling"
else
  say "当前版本 $OLD_VERSION，本次更新到 $TARGET" "Updating from $OLD_VERSION to $TARGET"
fi

# 备用面板：--version 指定了旧版本时下载前就停下，镜像里的版本要下载后才知道。
[ -z "$STANDBY" ] || [ -z "$TARGET" ] || standby_version_check "$TARGET"
download_nagi
[ -z "$STANDBY" ] || standby_version_check "$NEW_VERSION"

install -m 0755 "$TMP/nagi" "$BIN"
link_command
# 用了镜像或加速代理时记下来，面板上一键更新时也从这里下载（见 internal/pkg/release/install.go）。
if [ -n "$DOWNLOAD_URL" ]; then
  mkdir -p "$DATA_DIR/panel"
  printf '%s\n' "$DOWNLOAD_URL" >"$DATA_DIR/panel/download-url"
fi
if [ -n "$GH_PROXY" ]; then
  mkdir -p "$DATA_DIR/panel"
  printf '%s\n' "$GH_PROXY" >"$DATA_DIR/panel/github-proxy"
else
  rm -f "$DATA_DIR/panel/github-proxy"
fi
if [ -n "$OLD_VERSION" ] && [ "$OLD_VERSION" != "$NEW_VERSION" ]; then
  say "已安装 nagi $NEW_VERSION（原版本 $OLD_VERSION）：$BIN" "Installed nagi $NEW_VERSION (was $OLD_VERSION): $BIN"
else
  say "已安装 nagi $NEW_VERSION：$BIN" "Installed nagi $NEW_VERSION: $BIN"
fi

# ---- 服务 ----

server_args() {
  ARGS="server --data-dir $DATA_DIR"
  [ -z "$PORT" ] || ARGS="$ARGS --port $PORT"
  [ -z "$NO_AGENT" ] || ARGS="$ARGS --no-agent"
  printf '%s' "$ARGS"
}

if [ -z "$HAS_SYSTEMD" ]; then
  say ""
  say "未检测到 systemd，请以服务方式自行运行：" "systemd wasn't detected. Run this as a service yourself:"
  if [ -n "$STANDBY" ]; then
    say "  NAGI_STANDBY=<配对码> $BIN $(server_args)" "  NAGI_STANDBY=<pairing-code> $BIN $(server_args)"
  else
    say "  $BIN $(server_args)"
  fi
  exit 0
fi

# 配对码不写进启动参数和服务配置（进程参数和 $UNIT 谁都能读），放在只有 root 能读的文件里，由 systemd 作为环境变量
# NAGI_STANDBY 传给面板；配对成功后删掉。
STANDBY_ENV="$DATA_DIR/standby.env"

# write_standby_env 把配对码 $1 写进 $STANDBY_ENV，权限 0600：先删掉原有的文件（权限可能更宽，也可能是指向别处的链接），
# 再新建（set -C：删掉以后又出现同名文件时不写，报错退出）。
write_standby_env() {
  mkdir -p "$DATA_DIR"
  rm -f "$STANDBY_ENV"
  STANDBY_WRITTEN=1
  (umask 077 && set -C && printf 'NAGI_STANDBY=%s\n' "$1" >"$STANDBY_ENV") || fail "无法写入 $STANDBY_ENV" "Couldn't write $STANDBY_ENV"
}

# write_unit 写服务配置；$1 不为空时是配对码。
write_unit() {
  WANTS="network-online.target"
  [ -n "$NO_AGENT" ] || WANTS="$WANTS docker.service"
  ENV_LINE=""
  if [ -n "${1:-}" ]; then
    write_standby_env "$1"
    ENV_LINE="EnvironmentFile=$STANDBY_ENV"
  else
    rm -f "$STANDBY_ENV"
  fi
  cat >"$UNIT" <<EOF
[Unit]
Description=Nagi panel
After=$WANTS
Wants=$WANTS

[Service]
$ENV_LINE
ExecStart=$BIN $(server_args)
Restart=always
RestartSec=5
LimitNOFILE=1048576

[Install]
WantedBy=multi-user.target
EOF
  systemctl daemon-reload
}

SINCE=$(date '+%Y-%m-%d %H:%M:%S')
if [ -z "$UPGRADE" ]; then
  write_unit "$STANDBY"
  systemctl enable "$SERVICE" >/dev/null 2>&1
fi
systemctl restart "$SERVICE"

# 等面板启动，从日志中取出地址、公钥指纹和初始化链接。
say "启动面板……" "Starting the panel…"
LOG=""
i=0
while [ $i -lt 60 ]; do
  LOG=$(journalctl -u "$SERVICE" --since "$SINCE" -o cat --no-pager 2>/dev/null || true)
  case "$LOG" in *"msg=面板已启动"*) break ;; esac
  sleep 1
  i=$((i + 1))
done
case "$LOG" in
  *"msg=面板已启动"*) ;;
  *)
    say "面板在 60 秒内未完成启动，最近的日志：" "The panel didn't start within 60 seconds. Recent logs:"
    journalctl -u "$SERVICE" --since "$SINCE" -n 30 -o cat --no-pager 2>/dev/null || true
    fail "请检查上面的日志，或执行 journalctl -u $SERVICE -f 查看" "Check the logs above, or run journalctl -u $SERVICE -f"
    ;;
esac

# 备用面板配对成功后，从服务配置中去掉一次性的配对码（之后的启动不再需要）。
if [ -n "$STANDBY" ] && [ -f "$DATA_DIR/panel/paired" ]; then
  write_unit ""
fi

URL=$(printf '%s\n' "$LOG" | sed -n 's/.*msg=面板已启动 .*url=\([^ ]*\).*/\1/p' | tail -n 1)
FINGERPRINT=$(printf '%s\n' "$LOG" | sed -n 's/.*msg=面板已启动 .*fingerprint="\{0,1\}\([^" ]*\).*/\1/p' | tail -n 1)
SETUP=$(printf '%s\n' "$LOG" | grep -o 'https://[^ "]*/setup?token=[^ "]*' | tail -n 1 || true)
ENTRANCE=$(printf '%s\n' "$LOG" | sed -n 's/.*msg=安全入口已开启.*url=\([^ ]*\).*/\1/p' | tail -n 1)
PANEL_PORT=${URL##*:}

say ""
if [ -n "$UPGRADE" ]; then
  say "面板已升级并重新启动。" "The panel was upgraded and restarted."
elif [ -n "$STANDBY" ]; then
  say "备用面板已与主面板配对并启动，在主面板「设置 → 备用面板」中可以看到它。" "The standby panel is paired with the primary panel and running. It appears under Settings → Standby panels on the primary panel."
else
  say "面板已安装并启动。" "The panel is installed and running."
fi
say ""
say "  地址：$URL" "  Address: $URL"
[ -z "$ENTRANCE" ] || say "  安全入口：$ENTRANCE" "  Secure entry: $ENTRANCE"
say "  公钥指纹：$FINGERPRINT" "  Public key fingerprint: $FINGERPRINT"
if [ -n "$SETUP" ]; then
  say ""
  say "  请在浏览器中打开下面的链接设置管理员账号（24 小时内有效）：" "  Open this link in a browser to create the administrator account (valid for 24 hours):"
  say ""
  say "    $SETUP"
  say ""
  say "  面板使用自签证书，浏览器会提示不安全，确认公钥指纹后继续即可。" "  The panel uses a self-signed certificate, so the browser shows a warning. Check the public key fingerprint, then continue."
fi
say ""
say "  防火墙需放行面板端口 $PANEL_PORT 的 TCP 和 UDP（UDP 用于节点之间的加密网络）。" "  Allow TCP and UDP on panel port $PANEL_PORT in the firewall (UDP is for the encrypted network between nodes)."
[ -n "$NO_AGENT" ] || say "  项目通过域名对外访问时，还需放行 80 和 443 端口。" "  To serve projects on domains, also allow ports 80 and 443."
say "  查看日志：journalctl -u $SERVICE -f" "  View logs: journalctl -u $SERVICE -f"
say "  重置管理员密码：nagi reset password --data-dir $DATA_DIR（更多命令：nagi --help）" "  Reset the administrator password: nagi reset password --data-dir $DATA_DIR (more commands: nagi --help)"
say "  升级：在面板的「设置 → 关于」一键更新，或再次执行本脚本；节点在面板的节点页一键升级。" "  Upgrade: update from Settings → About on the panel, or run this script again. Upgrade nodes on the panel's Nodes page."
