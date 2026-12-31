#!/usr/bin/env bash
# Install the beads (bd) release named in .beads-version on Linux, checked against
# the release's checksums. For Claude Code cloud sessions and other throwaway
# machines. Does nothing if that version is already on PATH.
#
#   scripts/install-beads.sh            # installs to /usr/local/bin
#   BIN_DIR=~/.local/bin scripts/install-beads.sh
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
version="$(tr -d '[:space:]' < "$root/.beads-version")"
bin_dir="${BIN_DIR:-/usr/local/bin}"

if ! [[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "install-beads: .beads-version should hold a version like 1.2.3, not '$version'" >&2
  exit 1
fi

installed="$(bd version 2>/dev/null || true)"
if [[ "$installed" == "bd version $version "* || "$installed" == "bd version $version" ]]; then
  echo "bd $version is already installed"
  exit 0
fi

if [[ "$(uname -s)" != Linux ]]; then
  echo "install-beads: this installs the Linux build only; this machine needs bd $version" >&2
  exit 1
fi
case "$(uname -m)" in
  x86_64) arch=amd64 ;;
  aarch64 | arm64) arch=arm64 ;;
  *) echo "install-beads: no bd build for $(uname -m)" >&2; exit 1 ;;
esac

file="beads_${version}_linux_${arch}.tar.gz"
url="https://github.com/gastownhall/beads/releases/download/v$version"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

curl -fsSL --retry 3 -o "$tmp/$file" "$url/$file"
curl -fsSL --retry 3 -o "$tmp/checksums.txt" "$url/checksums.txt"
(cd "$tmp" && awk -v f="$file" '$2 == f' checksums.txt > expected && test -s expected && sha256sum -c --quiet expected) || {
  echo "install-beads: $file does not match its published checksum" >&2
  exit 1
}
tar -xzf "$tmp/$file" -C "$tmp" bd
mkdir -p "$bin_dir"
install -m 0755 "$tmp/bd" "$bin_dir/bd"
echo "Installed bd $version in $bin_dir"
