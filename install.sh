#!/bin/sh
# Installs aqbot-cli: curl -fsSL https://raw.githubusercontent.com/AstroQore/aqbot-cli/main/install.sh | sh
#   AQBOT_VERSION=0.2.0      install that version instead of the latest
#   AQBOT_INSTALL_DIR=<dir>  install there instead of ~/.local/bin
set -eu

base="${AQBOT_RELEASE_URL:-https://github.com/AstroQore/aqbot-cli/releases}"
dir="${AQBOT_INSTALL_DIR:-$HOME/.local/bin}"

case "$(uname -s)" in
  Darwin) os=darwin ;;
  Linux) os=linux ;;
  *) echo "aqbot-cli: 此脚本只支持 macOS 和 Linux；Windows 请从发布页下载 .exe" >&2; exit 1 ;;
esac
case "$(uname -m)" in
  x86_64|amd64) arch=amd64 ;;
  arm64|aarch64) arch=arm64 ;;
  *) echo "aqbot-cli: 不支持的处理器架构 $(uname -m)" >&2; exit 1 ;;
esac

asset="aqbot-cli_${os}_${arch}"
if [ -n "${AQBOT_VERSION:-}" ]; then
  from="$base/download/v${AQBOT_VERSION#v}"
else
  from="$base/latest/download"
fi

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
echo "下载 $asset ..."
curl -fsSL -o "$tmp/$asset" "$from/$asset"
curl -fsSL -o "$tmp/SHA256SUMS" "$from/SHA256SUMS"

want="$(awk -v name="$asset" '$2 == name || $2 == "*" name { print $1 }' "$tmp/SHA256SUMS")"
if command -v sha256sum >/dev/null 2>&1; then
  got="$(sha256sum "$tmp/$asset" | awk '{ print $1 }')"
else
  got="$(shasum -a 256 "$tmp/$asset" | awk '{ print $1 }')"
fi
if [ -z "$want" ] || [ "$want" != "$got" ]; then
  echo "aqbot-cli: 下载内容校验失败，已放弃安装" >&2
  exit 1
fi

mkdir -p "$dir"
chmod 755 "$tmp/$asset"
mv "$tmp/$asset" "$dir/aqbot-cli"
"$dir/aqbot-cli" skills install >/dev/null 2>&1 && echo "已安装 agent 技能 aqbot-cli（~/.agents/skills）" || true
echo "已安装到 $dir/aqbot-cli（$("$dir/aqbot-cli" --version 2>/dev/null | sed -n 's/.*"version":"\([^"]*\)".*/\1/p')）"
case ":$PATH:" in
  *":$dir:"*) ;;
  *) echo "提示：$dir 不在 PATH 中，请把它加入 PATH" ;;
esac
echo "下一步：aqbot-cli login"
