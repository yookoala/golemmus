#!/usr/bin/env bash
# Model-check all TLA+ specifications in docs/specs/ with TLC.
#
# Naming convention: a spec consists of a pair of files with the same
# basename, e.g. QueueStateMachine.tla + QueueStateMachine.cfg. Every
# complete pair in docs/specs/ is checked; incomplete pairs (a .tla
# without a .cfg, or vice versa) are reported as errors so nothing is
# silently skipped.
#
# The TLA+ toolchain (tla2tools.jar and CommunityModules) is downloaded
# once into temp/tla2tools/ (gitignored) and reused across runs.
#
# Usage:
#   scripts/test-specs.sh            # use cache, download if missing
#   TLA_TOOLS_DIR=/some/path scripts/test-specs.sh
#   TLA2TOOLS_REFRESH=1 scripts/test-specs.sh   # force re-download

set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SPECS_DIR="$ROOT_DIR/docs/specs"
TOOL_DIR="${TLA_TOOLS_DIR:-$ROOT_DIR/temp/tla2tools}"

TLA2TOOLS_URL="https://github.com/tlaplus/tlaplus/releases/latest/download/tla2tools.jar"
CM_URL="https://github.com/tlaplus/communitymodules/releases/latest/download/CommunityModules.jar"
CM_DEPS_URL="https://github.com/tlaplus/communitymodules/releases/latest/download/CommunityModules-deps.jar"

fail() {
  echo "error: $*" >&2
  exit 1
}

if [ ! -d "$SPECS_DIR" ]; then
  fail "missing $SPECS_DIR"
fi

if ! command -v java >/dev/null 2>&1; then
  fail "java not found on PATH; TLC requires a JRE/JDK (Java 17+)"
fi

mkdir -p "$TOOL_DIR"

# Download the toolchain once and reuse it across runs.
for asset in "$TOOL_DIR/tla2tools.jar" "$TOOL_DIR/CommunityModules.jar" "$TOOL_DIR/CommunityModules-deps.jar"; do
  if [ ! -s "$asset" ] || [ "${TLA2TOOLS_REFRESH:-}" = "1" ]; then
    url=""
    case "$(basename "$asset")" in
      tla2tools.jar) url="$TLA2TOOLS_URL" ;;
      CommunityModules.jar) url="$CM_URL" ;;
      CommunityModules-deps.jar) url="$CM_DEPS_URL" ;;
    esac
    echo "==> Downloading $(basename "$asset")..."
    curl -sSLf -o "$asset.tmp" "$url" || fail "failed to download $url"
    mv "$asset.tmp" "$asset"
  fi
done

CLASSPATH="$TOOL_DIR/tla2tools.jar:$TOOL_DIR/CommunityModules.jar:$TOOL_DIR/CommunityModules-deps.jar"

shopt -s nullglob
tlas=("$SPECS_DIR"/*.tla)
if [ ${#tlas[@]} -eq 0 ]; then
  echo "==> No .tla files in $SPECS_DIR; nothing to check."
  exit 0
fi

status=0
for tla in "${tlas[@]}"; do
  name="$(basename "$tla" .tla)"
  cfg="$SPECS_DIR/$name.cfg"
  if [ ! -f "$cfg" ]; then
    echo "error: $name.tla has no matching $name.cfg" >&2
    status=1
    continue
  fi

  echo "==> Model checking $name..."
  # Run from the spec directory so TLC resolves sibling modules and
  # writes its scratch files (states/, traces) there; clean up after.
  (
    cd "$SPECS_DIR"
    java -cp "$CLASSPATH" tlc2.TLC -config "$name.cfg" "$name.tla"
  ) || {
    echo "FAIL: $name" >&2
    status=1
  }

  rm -rf "$SPECS_DIR/states" "$SPECS_DIR"/*_TTrace_*.bin "$SPECS_DIR"/*_TTrace_*.tla 2>/dev/null || true
done

if [ "$status" -ne 0 ]; then
  fail "one or more TLA+ specifications failed model checking"
fi

echo "==> All TLA+ specifications passed."