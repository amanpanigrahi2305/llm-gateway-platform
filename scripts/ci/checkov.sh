#!/usr/bin/env bash
# Run Checkov the way CI does: the pinned version, every framework in
# .checkov.yaml (the secrets scan included), and only the files git would
# commit (tracked files plus new files that are not ignored). Git-ignored
# local files such as .env or config.local.yaml are never scanned, because CI
# never sees them; uncommitted edits to tracked files are scanned.
#
#   CHECKOV_VERSION=3.4.6 scripts/ci/checkov.sh     # `make checkov` sets it
set -euo pipefail
want=${CHECKOV_VERSION:?set CHECKOV_VERSION (make checkov does)}
have=$(checkov --version 2>/dev/null || echo "none")
if [ "$have" != "$want" ]; then
  echo "checkov $have found, CI uses $want: pipx install --force checkov==$want" >&2
  exit 1
fi

cd "$(git rev-parse --show-toplevel)"
tree=$(mktemp -d)
trap 'rm -rf "$tree"' EXIT
# Files deleted in the work tree but still tracked are skipped (--ignore-failed-read).
git ls-files -z --cached --others --exclude-standard \
  | tar --null --ignore-failed-read -T - -cf - 2>/dev/null \
  | tar -xf - -C "$tree"

echo "checkov $have on $(git ls-files --cached --others --exclude-standard | wc -l) files"
cd "$tree"
checkov -d .
