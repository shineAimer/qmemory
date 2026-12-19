#!/usr/bin/env bash
set -euo pipefail

# QMemory installer: installs from local checkout or builds from source via Go 1.24+ (CGO + sqlite_fts5).
# Usage:
#   ./scripts/install.sh [--prefix ~/.local/bin]

PREFIX="${HOME}/.local/bin"
while [[ $# -gt 0 ]]; do
  case "$1" in
    --prefix)
      PREFIX="${2:?missing value for --prefix}"
      shift 2
      ;;
    -h|--help)
      echo "Usage: $0 [--prefix <bin-dir>]"
      echo "Builds qmemory with -tags sqlite_fts5 and installs it into <bin-dir> (default: ~/.local/bin)."
      exit 0
      ;;
    *)
      echo "Unknown option: $1" >&2
      exit 1
      ;;
  esac
done

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"

if ! command -v go >/dev/null 2>&1; then
  echo "Error: Go 1.24+ is required to build qmemory from source." >&2
  exit 1
fi

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

echo "Building qmemory (CGO_ENABLED=1, -tags sqlite_fts5)..."
(
  cd "${REPO_ROOT}"
  CGO_ENABLED=1 go build -tags sqlite_fts5 -trimpath -ldflags "-s -w" -o "${TMP_DIR}/qmemory" ./cmd/qmemory
)

mkdir -p "${PREFIX}"
install -m 0755 "${TMP_DIR}/qmemory" "${PREFIX}/qmemory"

echo "Installed qmemory -> ${PREFIX}/qmemory"
if ! command -v qmemory >/dev/null 2>&1; then
  echo "Note: add ${PREFIX} to your PATH to invoke 'qmemory' directly."
fi
echo "Next step: run 'qmemory init' to preview MCP/Hook setup for your AI clients."
