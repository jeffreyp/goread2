#!/bin/bash
# Regenerates the Apple app icons from ios/AppIcon.svg.
# Requires macOS (qlmanage) and ImageMagick (magick).
set -euo pipefail

cd "$(dirname "$0")/.."
icons=ios/GoRead2/Assets.xcassets/AppIcon.appiconset
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# qlmanage renders through WebKit, which handles gradients and arc paths that
# ImageMagick's own SVG renderer does not.
qlmanage -t -s 1024 -o "$tmp" ios/AppIcon.svg >/dev/null

# iOS: full bleed and opaque. The system applies the corner mask, and App Store
# Connect rejects an alpha channel.
magick "$tmp/AppIcon.svg.png" -alpha remove -alpha off "PNG24:$icons/AppIcon.png"

# macOS: the system does not mask the icon on every supported version, so the
# shape is drawn in: an 824-point rounded rectangle centred on a clear
# 1024-point canvas.
magick -size 824x824 xc:black -fill white \
  -draw 'roundrectangle 0,0 823,823 185,185' "$tmp/mask.png"
magick "$icons/AppIcon.png" -resize 824x824 "$tmp/mask.png" \
  -alpha off -compose CopyOpacity -composite \
  -compose Over -background none -gravity center -extent 1024x1024 "$tmp/mac.png"

for px in 16 32 64 128 256 512 1024; do
  magick "$tmp/mac.png" -resize "${px}x${px}" -strip "PNG32:$icons/AppIcon-mac-$px.png"
done
