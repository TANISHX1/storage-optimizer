#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

echo "Installing Dentry Linux desktop & file-manager hooks..."

mkdir -p "$HOME/.local/bin"
mkdir -p "$HOME/.local/share/applications"
mkdir -p "$HOME/.local/share/nautilus/scripts"
mkdir -p "$HOME/.local/share/kio/servicemenus"

if [ -f "$PROJECT_ROOT/go-core/bin/dentry" ]; then
  ln -sf "$PROJECT_ROOT/go-core/bin/dentry" "$HOME/.local/bin/dentry"
fi
if [ -f "$PROJECT_ROOT/desktop/bin/dentry-desktop" ]; then
  ln -sf "$PROJECT_ROOT/desktop/bin/dentry-desktop" "$HOME/.local/bin/dentry-desktop"
fi

cp "$SCRIPT_DIR/dentry.desktop" "$HOME/.local/share/applications/dentry.desktop"
cp "$SCRIPT_DIR/nautilus-scan-with-dentry.sh" "$HOME/.local/share/nautilus/scripts/Scan with Dentry"
chmod +x "$HOME/.local/share/nautilus/scripts/Scan with Dentry"
cp "$SCRIPT_DIR/dentry-dolphin.desktop" "$HOME/.local/share/kio/servicemenus/dentry-dolphin.desktop"
chmod +x "$HOME/.local/share/kio/servicemenus/dentry-dolphin.desktop"

echo "Installed:"
echo "  - App menu:      ~/.local/share/applications/dentry.desktop"
echo "  - GNOME Files:   ~/.local/share/nautilus/scripts/Scan with Dentry"
echo "  - KDE Dolphin:   ~/.local/share/kio/servicemenus/dentry-dolphin.desktop"
echo "  - Thunar (XFCE): Add Custom Action -> Name: 'Scan with Dentry', Command: dentry-desktop --scan %f (Appearance: Directories)"
