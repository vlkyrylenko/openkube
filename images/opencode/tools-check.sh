#!/usr/bin/env bash
# Tool verification for the OpenCode toolbox image (images/opencode).
# Executed inside the built/pushed image by .github/workflows/build-opencode.yml:
#   docker run --rm -i --entrypoint bash <image> -eu -s < images/opencode/tools-check.sh
# Keep this script POSIX-portable in spirit but bash-first: the image ships bash.

set -eu

fail=0

# 1. Every expected binary must be on PATH.
for t in bash git ssh ssh-keygen jq yq fd fzf sqlite3 unzip tar make gcc g++ \
         curl wget node npm python3 pip3 go aws kubectl helm terraform gh opencode \
         actionlint git-filter-repo k9s pre-commit; do
  if command -v "$t" >/dev/null 2>&1; then
    echo "ok      $t"
  else
    echo "MISSING $t"
    fail=1
  fi
done
[ "$fail" -eq 0 ] || { echo "Missing tools, aborting."; exit 1; }

# 2. Version probes — the tools must actually run, not just exist.
echo "opencode=$(opencode --version)"
echo "terraform=$(terraform version | head -n1)"
echo "gh=$(gh --version | head -n1)"
echo "kubectl=$(kubectl version --client | head -n1)"
echo "helm=$(helm version --short)"
echo "go=$(go version)"
echo "node=$(node --version)"
echo "python=$(python3 --version 2>&1)"

# AWS CLI must be v2+ (Alpine's aws-cli package tracks v2; apk resolves the
# newest build in the base image's repos). Fails the build on a v1 regression.
aws_version=$(aws --version 2>&1 | head -n1 | cut -d/ -f2 | cut -d' ' -f1)
case "$aws_version" in
  ""|1.*) echo "aws CLI v2 required, got: ${aws_version:-none}"; exit 1 ;;
esac
echo "aws=$aws_version"

# 3. Runtime contract: non-root with a writable home so opencode works
#    out of the box (regression: HOME=/ caused EACCES on ~/.local/share).
[ "$(id -u)" != "0" ] || { echo "expected non-root, got uid 0"; exit 1; }
[ -w "$HOME" ] || { echo "HOME not writable: $HOME"; exit 1; }

AGENTS_DIR="$HOME/.config/opencode/agents"
for a in budget explore free plan reviewer sidekick turbo; do
  if [ -f "$AGENTS_DIR/$a.md" ]; then
    echo "ok      agent/$a.md"
  else
    echo "MISSING agent/$a.md"
    fail=1
  fi
done
[ "$fail" -eq 0 ] || { echo "Missing agents, aborting."; exit 1; }

# 4. Smoke-test the CLI surface, not just --version.
# (opencode's yargs help goes to stderr, so suppress both streams.)
opencode serve --help >/dev/null 2>&1
echo "opencode serve smoke test OK."

echo "All checks passed."
