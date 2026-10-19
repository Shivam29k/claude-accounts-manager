#!/bin/sh
# Installs the Claude Accounts Manager agent on this machine and pairs it with your hub.
#   curl -fsSL <hub>/install.sh | sh -s -- <hub> <code> [--name "My laptop"]
set -eu

hub="${1:?usage: install.sh <hub url> <code> [--name NAME]}"
shift

case "$(uname -s)" in
  Linux) os=linux ;;
  Darwin) os=darwin ;;
  *) echo "This installer supports Linux and macOS. On Windows, use the PowerShell command from the dashboard." >&2; exit 1 ;;
esac
case "$(uname -m)" in
  x86_64 | amd64) arch=amd64 ;;
  arm64 | aarch64) arch=arm64 ;;
  *) echo "Unsupported processor: $(uname -m)" >&2; exit 1 ;;
esac

dir="$HOME/.claude-accounts-agent"
mkdir -p "$dir"
chmod 700 "$dir"
tmp="$dir/claude-accounts-manager.download"
echo "Downloading the agent for $os/$arch from $hub ..."
curl -fsSL "$hub/download/$os-$arch" -o "$tmp"
chmod 755 "$tmp"
mv -f "$tmp" "$dir/claude-accounts-manager"
exec "$dir/claude-accounts-manager" agent setup "$hub" "$@"
