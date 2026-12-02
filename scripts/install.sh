#!/bin/sh
# Install the skein binary from a GitHub release.
#
#   curl -fsSL https://raw.githubusercontent.com/allanclempe/skein/main/scripts/install.sh | sh
#
# Environment:
#   SKEIN_VERSION      release tag to install, e.g. v0.1.0 (default: latest)
#   SKEIN_INSTALL_DIR  directory to install into (default: $HOME/.local/bin)
#   SKEIN_RELEASES_URL releases base URL (default: https://github.com/allanclempe/skein/releases)
#
# Supports macOS and Linux on amd64 and arm64. On Windows, download the .zip
# from the releases page or use `go install`.
set -eu

version="${SKEIN_VERSION:-latest}"
install_dir="${SKEIN_INSTALL_DIR:-${HOME}/.local/bin}"
releases_url="${SKEIN_RELEASES_URL:-https://github.com/allanclempe/skein/releases}"

err() {
	echo "skein install: $*" >&2
	exit 1
}

detect_os() {
	case "$(uname -s)" in
	Darwin) echo darwin ;;
	Linux) echo linux ;;
	*) err "unsupported OS $(uname -s); download a release archive or use go install" ;;
	esac
}

detect_arch() {
	case "$(uname -m)" in
	x86_64 | amd64) echo amd64 ;;
	aarch64 | arm64) echo arm64 ;;
	*) err "unsupported architecture $(uname -m)" ;;
	esac
}

download() {
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL -o "$2" "$1" || err "download failed: $1"
	elif command -v wget >/dev/null 2>&1; then
		wget -q -O "$2" "$1" || err "download failed: $1"
	else
		err "curl or wget is required"
	fi
}

sha256() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | cut -d ' ' -f 1
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a 256 "$1" | cut -d ' ' -f 1
	else
		err "sha256sum or shasum is required"
	fi
}

os="$(detect_os)"
arch="$(detect_arch)"
archive="skein_${os}_${arch}.tar.gz"

if [ "$version" = latest ]; then
	base="${releases_url}/latest/download"
else
	base="${releases_url}/download/${version}"
fi

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT INT TERM

echo "Downloading ${archive} (${version})"
download "${base}/${archive}" "${tmp}/${archive}"
download "${base}/checksums.txt" "${tmp}/checksums.txt"

want="$(awk -v f="$archive" '$2 == f || $2 == "*" f { print $1 }' "${tmp}/checksums.txt")"
[ -n "$want" ] || err "no checksum for ${archive} in checksums.txt"
got="$(sha256 "${tmp}/${archive}")"
[ "$want" = "$got" ] || err "checksum mismatch for ${archive}: expected ${want}, got ${got}"

tar -xzf "${tmp}/${archive}" -C "$tmp" skein || err "skein binary not found in ${archive}"
mkdir -p "$install_dir"
# Install through a temporary name so a running skein is replaced atomically.
cp "${tmp}/skein" "${install_dir}/.skein.tmp"
chmod 0755 "${install_dir}/.skein.tmp"
mv "${install_dir}/.skein.tmp" "${install_dir}/skein"

echo "Installed $("${install_dir}/skein" version) to ${install_dir}/skein"
case ":${PATH}:" in
*":${install_dir}:"*) ;;
*) echo "Add ${install_dir} to your PATH to run skein." ;;
esac
