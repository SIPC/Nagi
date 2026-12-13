#!/bin/sh
# vulncheck.sh 运行 govulncheck，代码会调用到的漏洞一律算失败，只放过 ALLOW 里暂时没有修复版本的几个。
# 用于 ci.yml 和 release.yml。读 govulncheck 的 JSON 输出（-format json，漏洞在 finding 里，
# trace[0] 有 function 的才是会被调用到的，和默认输出的「Your code is affected」一致）。
#
# ALLOW 的每一项是「漏洞编号 模块」：只放过这个模块里的这个漏洞，同一编号出现在别的模块（例如有修复版本的
# go-jose/v4）照样失败。某一项有了修复版本（finding 的 fixed_version 不为空）时也失败，提醒升级并删掉这一项。
#
# 现在的一项：go-jose/v3 的 GO-2026-6810～6813 没有修复版本，由 Caddy v2.11.7 和 smallstep/certificates
# v0.30.2 带进来（Caddy 内置 CA 的 internal issuer），上游主分支已改用 go-jose/v4、还没发正式版。
# Caddy 发了不再依赖 go-jose/v3 的正式版后升级并删掉这几行。
set -eu

ALLOW='GO-2026-6810 github.com/go-jose/go-jose/v3
GO-2026-6811 github.com/go-jose/go-jose/v3
GO-2026-6812 github.com/go-jose/go-jose/v3
GO-2026-6813 github.com/go-jose/go-jose/v3'

GOVULNCHECK=${GOVULNCHECK:-"go run golang.org/x/vuln/cmd/govulncheck@v1.10.0"}
out=$(mktemp)
trap 'rm -f "$out"' EXIT

# -format json 时发现漏洞也返回 0，只有运行出错才非 0。
$GOVULNCHECK -format json ./... > "$out"

# 每个被调用到的漏洞一行：编号、模块、修复版本（没有时为 -）。
found=$(jq -r 'select(.finding != null and (.finding.trace[0].function // "") != "")
  | .finding | "\(.osv) \(.trace[0].module) \(.fixed_version // "" | if . == "" then "-" else . end)"' "$out" | sort -u)

status=0
printf '%s\n' "$found" | while read -r id module fixed; do
  [ -n "$id" ] || continue
  if printf '%s\n' "$ALLOW" | grep -qxF "$id $module"; then
    if [ "$fixed" != "-" ]; then
      echo "::error::$id 在 $module 已有修复版本 $fixed：请升级依赖，并从 scripts/vulncheck.sh 的 ALLOW 删掉这一项"
      exit 1
    fi
    echo "已知且暂无修复版本，放过：$id $module"
  else
    echo "::error::代码会调用到的漏洞：$id $module（修复版本 $fixed），详情 https://pkg.go.dev/vuln/$id"
    exit 1
  fi
done || status=1

if [ "$status" -ne 0 ]; then
  echo "govulncheck 发现未放过的漏洞，完整结果：" >&2
  $GOVULNCHECK ./... >&2 || true
  exit 1
fi
echo "govulncheck：没有未放过的漏洞"
