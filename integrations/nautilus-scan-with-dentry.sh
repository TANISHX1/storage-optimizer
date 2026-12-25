#!/usr/bin/env bash
# Nautilus (GNOME Files) context-menu script for Dentry.
# Install via integrations/install-hooks.sh into ~/.local/share/nautilus/scripts/
set -euo pipefail

TARGET="${NAUTILUS_SCRIPT_SELECTED_FILE_PATHS:-}"
TARGET="$(printf '%s' "$TARGET" | head -n 1)"
if [ -z "$TARGET" ] && [ -n "${1:-}" ]; then
  TARGET="$1"
fi
if [ -z "$TARGET" ]; then
  TARGET="$PWD"
fi

if [ -f "$TARGET" ]; then
  TARGET="$(dirname "$TARGET")"
fi

exec dentry-desktop --scan "$TARGET"
