#!/bin/sh
# Wraps a macOS build of IBConverter in IBConverter.app, with the logo as its icon, so
# Finder and the Dock show the icon and double-clicking it doesn't open Terminal.
#
# Usage: sh scripts/bundle-macos.sh <binary> <version> <output dir>
set -eu

bin=$1
version=$2
out=$3
root=$(cd "$(dirname "$0")/.." && pwd)
app="$out/IBConverter.app"

# macOS wants a plain version number like 1.2.3, so drop the "v" and anything after the digits.
short=$(printf '%s' "$version" | sed -E 's/^v//; s/[^0-9.].*$//')
[ -n "$short" ] || short=0.0.0

rm -rf "$app"
mkdir -p "$app/Contents/MacOS" "$app/Contents/Resources"
cp "$bin" "$app/Contents/MacOS/IBConverter"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
iconset="$tmp/icon.iconset"
mkdir "$iconset"
for size in 16 32 128 256 512; do
  sips -z "$size" "$size" "$root/assets/logo.png" --out "$iconset/icon_${size}x${size}.png" >/dev/null
  double=$((size * 2))
  sips -z "$double" "$double" "$root/assets/logo.png" --out "$iconset/icon_${size}x${size}@2x.png" >/dev/null
done
iconutil -c icns "$iconset" -o "$app/Contents/Resources/icon.icns"

cat > "$app/Contents/Info.plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleName</key>
  <string>IBConverter</string>
  <key>CFBundleDisplayName</key>
  <string>IBConverter</string>
  <key>CFBundleIdentifier</key>
  <string>org.plexusorg.ibconverter</string>
  <key>CFBundleExecutable</key>
  <string>IBConverter</string>
  <key>CFBundleIconFile</key>
  <string>icon</string>
  <key>CFBundlePackageType</key>
  <string>APPL</string>
  <key>CFBundleShortVersionString</key>
  <string>$short</string>
  <key>CFBundleVersion</key>
  <string>$short</string>
  <key>LSMinimumSystemVersion</key>
  <string>13.0</string>
  <key>LSApplicationCategoryType</key>
  <string>public.app-category.utilities</string>
  <key>NSHighResolutionCapable</key>
  <true/>
</dict>
</plist>
EOF

# An ad-hoc signature covers the whole bundle. Without it, macOS reports a downloaded copy
# as damaged instead of offering to open it.
codesign --force --deep --sign - "$app"
