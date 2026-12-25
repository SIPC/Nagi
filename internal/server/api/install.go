package api

import (
	"bytes"
	"crypto/subtle"
	"net/http"
	"text/template"
	"time"

	"github.com/SIPC/nagi/internal/pkg/i18n"
	"github.com/SIPC/nagi/internal/pkg/release"
	"github.com/SIPC/nagi/internal/server/auth"
)

// installScript 是节点安装脚本，由面板填入自己的地址、公钥指纹和版本后提供下载。
// nagi 从和面板同一版本的 GitHub Release（或 --download-url 指定的镜像）下载并按 SHA256SUMS 校验，
// 面板不提供二进制。令牌只用于加入，不会写进服务配置。
// 令牌用环境变量 NAGI_TOKEN 传（安装命令是 curl … | NAGI_TOKEN=<令牌> sh -s --），不出现在进程参数里：
// 安装要几分钟，同一台机器上的任何用户都能读别的进程的参数（/proc/<pid>/cmdline），环境变量只有 root 能读。
// 旧面板生成的命令用 --token，仍然认。
// 没有 Docker 时自动安装，并把 nagi 注册为命令（见 sharedScript）。
var installScript = template.Must(template.New("install").Parse(`#!/bin/sh
# Nagi 节点安装脚本，由面板生成。
#
#   NAGI_TOKEN=<令牌>       加入令牌，用环境变量传（面板复制的命令里已带上，不出现在进程参数里）；
#                          旧的 --token <令牌> 仍然可用
#   --download-url <地址>   从镜像下载 nagi-linux-<架构> 和 SHA256SUMS（无法访问 GitHub 时），
#                          也可用环境变量 NAGI_DOWNLOAD_URL 指定；之后在面板上一键升级也从这里下载
#   --docker-mirror <名称>  自动安装 Docker 时使用的软件源镜像：Aliyun 或 AzureChinaCloud
#                          （检测到中国大陆网络时默认用 Aliyun，并经加速代理下载 GitHub 上的文件）
set -eu

PANEL="{{.Panel}}"
FINGERPRINT="{{.Fingerprint}}"
PANEL_VERSION="{{.Version}}"
BIN=/usr/local/bin/nagi
DATA_DIR=/var/lib/nagi
TOKEN="${NAGI_TOKEN:-}"
# 输出语言：环境变量 NAGI_LANG（zh-CN 或 en）优先，其次是生成安装命令时的界面语言（地址里的 lang），再次是系统语言，
# 规则和 scripts/install.sh 一样。传给 nagi enroll，它的输出也用同一种语言。
export NAGI_LANG="${NAGI_LANG:-{{.Lang}}}"
EN=""
L="${NAGI_LANG:-${LC_ALL:-${LC_MESSAGES:-${LANG:-}}}}"
case "$L" in "" | C | C.* | POSIX) L=$(cat /etc/nagi/lang 2>/dev/null || true) ;; esac
case "$L" in "" | zh*) ;; *) EN=1 ;; esac
# 读完就清掉，不传给 Docker 安装脚本等子进程；加入时再只传给 nagi enroll。
unset NAGI_TOKEN
DOCKER_MIRROR=""
DOWNLOAD_URL="${NAGI_DOWNLOAD_URL:-}"

# say、fail 的两个参数是同一句话的中文和英文，按 EN 选一个；只给一个时原样输出。
say() {
  [ -z "$EN" ] || [ $# -lt 2 ] || shift
  printf '%s\n' "$1"
}
fail() {
  printf '%s%s\n' "$(say '错误：' 'Error: ')" "$(say "$@")" >&2
  exit 1
}

while [ $# -gt 0 ]; do
  case "$1" in
    --token) TOKEN="${2:-}"; shift 2 ;;
    --docker-mirror) DOCKER_MIRROR="${2:-}"; shift 2 ;;
    --download-url) DOWNLOAD_URL="${2:-}"; shift 2 ;;
    *) fail "未知参数 $1" "Unknown option $1" ;;
  esac
done
[ -n "$TOKEN" ] || fail "缺少加入令牌（环境变量 NAGI_TOKEN）。请以 root 执行面板上复制的安装命令：不要在 sh 前加 sudo（sudo 不传环境变量），先执行 sudo -i 再粘贴" "The join token is missing (environment variable NAGI_TOKEN). Run the install command copied from the panel as root: don't put sudo before sh, because sudo doesn't pass environment variables. Run sudo -i first, then paste the command"
case "$DOWNLOAD_URL" in "" | http://* | https://*) ;; *) fail "--download-url 须以 http:// 或 https:// 开头" "--download-url must start with http:// or https://" ;; esac
if [ -n "$DOWNLOAD_URL" ]; then
  BASE=${DOWNLOAD_URL%/}
else
  BASE="{{.Base}}"
fi

{{.Shared}}

[ "$(uname -s)" = "Linux" ] || fail "Nagi 节点仅支持 Linux" "Nagi nodes only support Linux"
[ "$(id -u)" = "0" ] || fail "请使用 root 运行" "Run this as root"
case "$(uname -m)" in
  x86_64 | amd64) ARCH=amd64 ;;
  aarch64 | arm64) ARCH=arm64 ;;
  *) fail "不支持的 CPU 架构 $(uname -m)" "Unsupported CPU architecture $(uname -m)" ;;
esac
command -v curl >/dev/null 2>&1 || fail "需要 curl" "curl is required"

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

detect_cn
ensure_docker

download_nagi
` + enrollVersionCheck + `
if [ "$NEW_VERSION" != "$PANEL_VERSION" ]; then
  say "注意：下载的 nagi 是 $NEW_VERSION，面板是 $PANEL_VERSION。加入后可在面板的「节点」页升级到一致。" "Note: the downloaded nagi is $NEW_VERSION and the panel is $PANEL_VERSION. After joining, you can upgrade the node to match on the panel's Nodes page."
fi
install -m 0755 "$TMP/nagi" "$BIN"
link_command

NAGI_TOKEN="$TOKEN" "$BIN" enroll --server "$PANEL" --fingerprint "$FINGERPRINT" --data-dir "$DATA_DIR"
# 用了镜像或加速代理时记下来，面板上一键升级时节点也从这里下载（见 internal/agent/upgrade.go）。
if [ -n "$DOWNLOAD_URL" ]; then
  mkdir -p "$DATA_DIR/identity"
  printf '%s\n' "$BASE" > "$DATA_DIR/identity/download-url"
fi
if [ -n "$GH_PROXY" ]; then
  mkdir -p "$DATA_DIR/identity"
  printf '%s\n' "$GH_PROXY" > "$DATA_DIR/identity/github-proxy"
else
  rm -f "$DATA_DIR/identity/github-proxy"
fi

if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
  cat > /etc/systemd/system/nagi-agent.service <<'UNIT'
[Unit]
Description=Nagi agent
After=network-online.target docker.service
Wants=network-online.target docker.service

[Service]
ExecStart=/usr/local/bin/nagi agent --data-dir /var/lib/nagi
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
UNIT
  systemctl daemon-reload
  systemctl enable --now nagi-agent
  say "节点已加入并启动。查看日志：journalctl -u nagi-agent -f" "The node has joined and started. View logs: journalctl -u nagi-agent -f"
else
  say "节点已加入。未检测到 systemd，请以服务方式自行运行：nagi agent --data-dir /var/lib/nagi" "The node has joined. systemd wasn't detected, so run this as a service yourself: nagi agent --data-dir /var/lib/nagi"
fi
say "已注册 nagi 命令，例如 nagi panel list 查看信任的面板（更多命令：nagi --help）。" "The nagi command is installed. For example, nagi panel list shows trusted panels (more commands: nagi --help)."
`))

// enrollVersionCheck 在下载到的 nagi 太旧时停下并说明原因：v0.35.0 之前的 nagi enroll 不读环境变量里的令牌，
// 照常执行只会报缺少令牌。--download-url 指向的镜像没更新时会遇到。
const enrollVersionCheck = `case "$NEW_VERSION" in
  v0.[0-9].* | v0.[12][0-9].* | v0.3[0-4].*)
    fail "下载到的 nagi 是 $NEW_VERSION，低于 v0.35.0，无法加入这个面板。请更新 --download-url 指向的镜像后重试" "The downloaded nagi is $NEW_VERSION, older than v0.35.0, and can't join this panel. Update the mirror set by --download-url and try again" ;;
esac`

// sharedScript 是节点安装脚本和面板安装脚本（scripts/install.sh）共用的函数：自动安装 Docker 和 compose 插件、
// 把 nagi 注册为命令。面板安装脚本在 GitHub 上单独提供，只能复制一份；TestSharedScript 检查两边一致。
const sharedScript = `# >>> 共用代码开始：scripts/install.sh 与 internal/server/api/install.go 中的这一段须保持一致（有测试检查）。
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

# <<< 共用代码结束`

// installKey 是安装命令里取安装脚本用的钥匙（/install.sh?k=…），由加入令牌的哈希算出：拿到它的人取得到脚本，
// 但算不回令牌，不能用它加入节点。令牌本身不放进地址：curl 的参数别的用户读得到（见 installScript）。
func installKey(tokenHash string) string {
	return auth.HashToken("nagi-install:" + tokenHash)[:32]
}

// InstallHandler 提供 GET /install.sh?k=<钥匙>&lang=<语言>。
func (a *API) InstallHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 安装脚本里有面板地址和指纹：非管理员不该看到面板的 IP，开了安全入口时扫描的人也不该从这里认出面板。
		// 所以只给带着钥匙的请求，钥匙对应一个还能用的一次性加入令牌（刚生成的安装命令里带着）；其余一律 404。
		k := r.URL.Query().Get("k")
		hashes, err := a.Q.ActiveInstallTokens(r.Context(), time.Now().Unix())
		ok := false
		for _, h := range hashes {
			if subtle.ConstantTimeCompare([]byte(installKey(h)), []byte(k)) == 1 {
				ok = true
			}
		}
		if err != nil || !ok {
			http.NotFound(w, r)
			return
		}
		lang, _ := i18n.Match(r.URL.Query().Get("lang")) // 旧面板生成的命令没有 lang，脚本按系统语言
		var buf bytes.Buffer
		if err := installScript.Execute(&buf, map[string]string{
			"Panel":       a.Panel.PublicHostPort(r.Context()),
			"Fingerprint": a.Panel.Fingerprint,
			"Version":     a.Panel.Version,
			"Base":        release.DownloadBase(a.Panel.Version),
			"Shared":      sharedScript,
			"Lang":        string(lang),
		}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
		w.Write(buf.Bytes())
	})
}
