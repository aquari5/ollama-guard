#!/usr/bin/env bash
# Regenerate the Homebrew formula for a release and push it to aquari5/homebrew-tap.
#   scripts/update-tap.sh v0.3.0
set -euo pipefail
TAG=$1
VER=${TAG#v}
REPO=aquari5/ollama-guard
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
gh release download "$TAG" --repo "$REPO" --pattern checksums.txt --dir "$WORK"
sum() { awk -v f="ollama-guard_$1.tar.gz" '$2==f {print $1}' "$WORK/checksums.txt"; }
URL="https://github.com/$REPO/releases/download/$TAG"
gh repo clone aquari5/homebrew-tap "$WORK/tap" -- -q
mkdir -p "$WORK/tap/Formula"
cat > "$WORK/tap/Formula/ollama-guard.rb" <<RUBY
class OllamaGuard < Formula
  desc "API keys, quotas and usage stats for Ollama"
  homepage "https://github.com/$REPO"
  license "MIT"

  on_macos do
    on_arm do
      url "$URL/ollama-guard_darwin_arm64.tar.gz"
      sha256 "$(sum darwin_arm64)"
    end
    on_intel do
      url "$URL/ollama-guard_darwin_amd64.tar.gz"
      sha256 "$(sum darwin_amd64)"
    end
  end

  on_linux do
    on_arm do
      url "$URL/ollama-guard_linux_arm64.tar.gz"
      sha256 "$(sum linux_arm64)"
    end
    on_intel do
      url "$URL/ollama-guard_linux_amd64.tar.gz"
      sha256 "$(sum linux_amd64)"
    end
  end

  def install
    bin.install "ollama-guard"
  end

  def caveats
    <<~EOS
      Start it once in a terminal to get your admin key and dashboard password:
        ollama-guard
      To run it in the background and at login:
        ollama-guard install-service
    EOS
  end

  test do
    assert_match version.to_s, shell_output("#{bin}/ollama-guard version")
  end
end
RUBY
cd "$WORK/tap"
git checkout -q -B main   # also works for a brand-new, empty tap repository
if [ ! -f README.md ]; then
  cat > README.md <<'MD'
# aquari5/homebrew-tap

```sh
brew install aquari5/tap/ollama-guard
```

[ollama-guard](https://github.com/aquari5/ollama-guard): API keys, quotas and usage stats for Ollama.
MD
  git add README.md
fi
git add Formula/ollama-guard.rb
git -c user.name=aquari5 -c user.email="$(gh api user --jq '.id')+aquari5@users.noreply.github.com" commit -q -m "ollama-guard $VER"
git push -q -u origin main
echo "Formula updated to $VER"
