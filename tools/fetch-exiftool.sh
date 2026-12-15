#!/usr/bin/env bash
# Fetches the pinned ExifTool (third_party/exiftool/VERSION), verifies the
# SHA-256 of both upstream archives against third_party/exiftool/SHA256SUMS
# BEFORE unpacking, and unpacks into dist/third_party/exiftool/{darwin,windows}/.
# A mismatch exits non-zero and leaves no unpacked tree.
#
# Overrides (for tests; the defaults are the real locations):
#   EXIFTOOL_BASE_URL  download base, default the SourceForge file archive
#   EXIFTOOL_OUT       output root, default dist/third_party/exiftool
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
pin="${EXIFTOOL_PIN_DIR:-$root/third_party/exiftool}"
out="${EXIFTOOL_OUT:-$root/dist/third_party/exiftool}"
base="${EXIFTOOL_BASE_URL:-https://sourceforge.net/projects/exiftool/files}"

ver="$(tr -d '[:space:]' < "$pin/VERSION")"
[ -n "$ver" ] || { echo "fetch-exiftool: empty $pin/VERSION" >&2; exit 1; }
tarball="Image-ExifTool-$ver.tar.gz"
winzip="exiftool-${ver}_64.zip"

sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | cut -d' ' -f1
  else shasum -a 256 "$1" | cut -d' ' -f1; fi
}

work="$(mktemp -d)"
trap 'chmod -R u+w "$work" 2>/dev/null || true; rm -rf "$work"' EXIT

for f in "$tarball" "$winzip"; do
  want="$(awk -v f="$f" '$2 == f {print $1}' "$pin/SHA256SUMS")"
  [ -n "$want" ] || { echo "fetch-exiftool: $f not listed in $pin/SHA256SUMS" >&2; exit 1; }
  case "$base" in
    file://*) cp "${base#file://}/$f" "$work/$f" ;;
    *) curl -fsSL --retry 3 -o "$work/$f" "$base/$f/download" ;;
  esac
  got="$(sha256_of "$work/$f")"
  if [ "$got" != "$want" ]; then
    echo "fetch-exiftool: SHA-256 mismatch for $f: got $got, want $want" >&2
    exit 1
  fi
done

# Both archives verified; only now unpack. Stage first so a failed unpack
# never leaves a half-written tree behind.
stage="$work/stage"
mkdir -p "$stage/darwin" "$stage/windows"
tar -xzf "$work/$tarball" -C "$work"
cp -R "$work/Image-ExifTool-$ver/." "$stage/darwin/"
unzip -q "$work/$winzip" -d "$work"
cp -R "$work/exiftool-${ver}_64/." "$stage/windows/"
# The "(-k)" name makes exiftool wait for a key press; this rename is the
# only change made to the upstream files.
chmod -R u+w "$stage"
mv "$stage/windows/exiftool(-k).exe" "$stage/windows/exiftool.exe"

# Our licence and notices sit next to the unpacked copy on both platforms.
for d in darwin windows; do
  cp "$pin/LICENSE" "$stage/$d/LICENSE"
  cp "$root/THIRD_PARTY_NOTICES.md" "$stage/$d/THIRD_PARTY_NOTICES.md"
done

[ -e "$out" ] && chmod -R u+w "$out" && rm -rf "$out"
mkdir -p "$(dirname "$out")"
mv "$stage" "$out"
echo "fetch-exiftool: ExifTool $ver unpacked into $out"
