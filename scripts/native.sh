#!/bin/sh
set -eu
case "$(uname -s)-$(uname -m)" in
 Darwin-arm64) target=macos-arm64; sha=3977496e1e497924991fec215d32fdf3c35545959f4bb622fefb6bd6467d9b70;;
 Linux-x86_64) target=linux-x86_64; sha=817bf6e070d96117ed3d9e96f61be1f922e699104ed9ab47a59e3b22dc1d2d6a;;
 Linux-aarch64) target=linux-arm64; sha=7ef80b08045c0c2f1d114b745b8bb50306ef34f27bf7682894c4d5aad7625c81;;
 *) echo 'Unsupported architecture' >&2; exit 1;;
esac
mkdir -p lib
file=lib/ntgcalls.zip
curl -fLSs --retry 3 "https://github.com/pytgcalls/ntgcalls/releases/download/v3.0.7/ntgcalls.$target-shared_libs.zip" -o "$file"
echo "$sha  $file" | shasum -a 256 -c -
unzip -jo "$file" -d lib
