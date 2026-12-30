#!/bin/sh
# Installs the latest ghosthand release for the current user on Linux and macOS:
#   curl -fsSL https://raw.githubusercontent.com/skir-hz/ghosthand/main/scripts/install.sh | sh
set -eu

releases='https://github.com/skir-hz/ghosthand/releases/latest/download'

fail() {
    echo "error: $*" >&2
    exit 1
}

download() { # URL FILE
    # Gives up on a connection that does not open, or that stays below 1 KB/s for 30 seconds.
    curl -fsSL --proto '=https' --connect-timeout 15 --speed-limit 1000 --speed-time 30 -o "$2" "$1" ||
        fail "cannot download $1; if you need a proxy, set https_proxy"
}

# A function, so that sh runs nothing if the download of this script breaks off halfway.
main() {
    case "$(uname -s)" in
        Linux) os=linux ;;
        Darwin) os=darwin ;;
        *) fail "unsupported system $(uname -s); use scripts/install.ps1 on Windows" ;;
    esac
    case "$(uname -m)" in
        x86_64 | amd64) arch=amd64 ;;
        aarch64 | arm64) arch=arm64 ;;
        *) fail "unsupported architecture $(uname -m)" ;;
    esac
    for tool in curl tar gzip awk; do
        command -v "$tool" >/dev/null 2>&1 || fail "$tool is required"
    done

    dir=$(mktemp -d)
    trap 'rm -rf "$dir"' EXIT
    trap 'exit 1' HUP INT TERM

    # The checksums also tell the name of the archive, which contains the version.
    download "$releases/SHA256SUMS" "$dir/SHA256SUMS"
    asset=$(awk -v suffix="_${os}_${arch}.tar.gz" \
        '$2 ~ /^ghosthand_[0-9A-Za-z._-]+$/ && substr($2, length($2) - length(suffix) + 1) == suffix { print $2; exit }' \
        "$dir/SHA256SUMS")
    [ -n "$asset" ] || fail "the latest release has no archive for $os/$arch"
    expected=$(awk -v asset="$asset" '$2 == asset { print $1; exit }' "$dir/SHA256SUMS")

    echo "Downloading $asset"
    download "$releases/$asset" "$dir/$asset"
    if command -v sha256sum >/dev/null 2>&1; then
        actual=$(sha256sum "$dir/$asset")
    elif command -v shasum >/dev/null 2>&1; then
        actual=$(shasum -a 256 "$dir/$asset")
    else
        fail "sha256sum or shasum is required"
    fi
    actual=${actual%% *}
    [ "$actual" = "$expected" ] || fail "checksum mismatch for $asset: expected $expected, got $actual"

    tar -xzf "$dir/$asset" -C "$dir"
    "$dir/ghosthand" install --with-skill
}

main
