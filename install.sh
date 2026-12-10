#!/bin/sh
# Install the latest ollama-guard release.
#   curl -fsSL https://raw.githubusercontent.com/aquari5/ollama-guard/main/install.sh | sh
set -eu

REPO="aquari5/ollama-guard"

os=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$os" in
  linux|darwin) ;;
  *) echo "This script supports macOS and Linux. Download Windows builds from https://github.com/$REPO/releases"; exit 1 ;;
esac
arch=$(uname -m)
case "$arch" in
  x86_64|amd64) arch=amd64 ;;
  arm64|aarch64) arch=arm64 ;;
  *) echo "Unsupported CPU: $arch. See https://github.com/$REPO/releases"; exit 1 ;;
esac

file="ollama-guard_${os}_${arch}.tar.gz"
base="${OLLAMA_GUARD_DOWNLOAD_URL:-https://github.com/$REPO/releases/latest/download}"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

echo "Downloading $file ..."
curl -fsSL "$base/$file" -o "$tmp/$file"
curl -fsSL "$base/checksums.txt" -o "$tmp/checksums.txt"

expected=$(grep " $file\$" "$tmp/checksums.txt" | awk '{print $1}')
if command -v sha256sum >/dev/null 2>&1; then
  actual=$(sha256sum "$tmp/$file" | awk '{print $1}')
else
  actual=$(shasum -a 256 "$tmp/$file" | awk '{print $1}')
fi
if [ -z "$expected" ] || [ "$expected" != "$actual" ]; then
  echo "Checksum mismatch, not installing."; exit 1
fi

tar -xzf "$tmp/$file" -C "$tmp" ollama-guard

dest="${OLLAMA_GUARD_INSTALL_DIR:-/usr/local/bin}"
if [ ! -w "$dest" ]; then
  dest="$HOME/.local/bin"
  mkdir -p "$dest"
fi
mv "$tmp/ollama-guard" "$dest/ollama-guard"
chmod +x "$dest/ollama-guard"

echo "Installed $("$dest/ollama-guard" version) to $dest/ollama-guard"
case ":$PATH:" in
  *":$dest:"*) ;;
  *) echo "Add $dest to your PATH, e.g.:  echo 'export PATH=\"$dest:\$PATH\"' >> ~/.profile" ;;
esac
echo
echo "Start it:  ollama-guard"
