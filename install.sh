#!/bin/sh
set -eu

# Installer for arcxp-media from GitHub Releases (supports private & public repos).
#
# Private repo usage:
#   export GITHUB_TOKEN="ghp_..."
#   curl -fsSL \
#     -H "Authorization: Bearer $GITHUB_TOKEN" \
#     -H "Accept: application/vnd.github.raw" \
#     https://api.github.com/repos/JDeepD/arcxp-media/contents/install.sh | sh
#
# Public repo usage (if made public):
#   curl -fsSL https://raw.githubusercontent.com/JDeepD/arcxp-media/main/install.sh | sh
#
# Options (env vars or flags):
#   VERSION=v0.1.0        (or --version v0.1.0; default: latest)
#   INSTALL_DIR=/path     (or --dir /path; default: /usr/local/bin or ~/.local/bin)
#   GITHUB_TOKEN / GH_TOKEN (auto-detected from `gh auth token` if gh CLI is logged in)

REPO="${ARCXP_MEDIA_REPO:-JDeepD/arcxp-media}"
BINARY="arcxp-media"
VERSION="${VERSION:-latest}"
INSTALL_DIR="${INSTALL_DIR:-}"

usage() {
	cat <<EOF
Install ${BINARY} from GitHub Releases (${REPO}).

Usage:
  install.sh [--version <tag>] [--dir <install-dir>]

Environment variables:
  VERSION           Release tag to install (default: latest)
  INSTALL_DIR       Destination directory (default: /usr/local/bin or ~/.local/bin)
  GITHUB_TOKEN      GitHub token (required for private repos; falls back to GH_TOKEN or \`gh auth token\`)
  ARCXP_MEDIA_REPO  Override GitHub repo (default: ${REPO})
EOF
}

while [ $# -gt 0 ]; do
	case "$1" in
		-v|--version)
			[ $# -ge 2 ] || { echo "Error: $1 requires a value" >&2; exit 1; }
			VERSION="$2"
			shift 2
			;;
		-d|--dir)
			[ $# -ge 2 ] || { echo "Error: $1 requires a value" >&2; exit 1; }
			INSTALL_DIR="$2"
			shift 2
			;;
		-h|--help)
			usage
			exit 0
			;;
		*)
			echo "Error: unknown option: $1" >&2
			usage >&2
			exit 1
			;;
	esac
done

need_cmd() {
	if ! command -v "$1" >/dev/null 2>&1; then
		echo "Error: required command '$1' not found" >&2
		exit 1
	fi
}

need_cmd curl
need_cmd tar

# Resolve GitHub auth token if available.
TOKEN="${GITHUB_TOKEN:-${GH_TOKEN:-}}"
if [ -z "$TOKEN" ] && command -v gh >/dev/null 2>&1; then
	TOKEN="$(gh auth token 2>/dev/null || true)"
fi

# Detect OS and architecture.
OS_RAW="$(uname -s)"
case "$OS_RAW" in
	Linux)  OS="linux" ;;
	Darwin) OS="darwin" ;;
	*)
		echo "Error: unsupported OS: ${OS_RAW} (supported: Linux, Darwin)" >&2
		exit 1
		;;
esac

ARCH_RAW="$(uname -m)"
case "$ARCH_RAW" in
	x86_64|amd64)  ARCH="amd64" ;;
	arm64|aarch64) ARCH="arm64" ;;
	*)
		echo "Error: unsupported architecture: ${ARCH_RAW} (supported: amd64, arm64)" >&2
		exit 1
		;;
esac

# Pick default install dir.
if [ -z "$INSTALL_DIR" ]; then
	if [ -w "/usr/local/bin" ]; then
		INSTALL_DIR="/usr/local/bin"
	elif [ "$(id -u)" -eq 0 ]; then
		INSTALL_DIR="/usr/local/bin"
	elif command -v sudo >/dev/null 2>&1; then
		INSTALL_DIR="/usr/local/bin"
	else
		INSTALL_DIR="${HOME}/.local/bin"
	fi
fi

TMPDIR_WORK="$(mktemp -d)"
trap 'rm -rf "$TMPDIR_WORK"' EXIT INT TERM

# Fetch release metadata via GitHub REST API.
if [ "$VERSION" = "latest" ]; then
	RELEASE_API="https://api.github.com/repos/${REPO}/releases/latest"
else
	case "$VERSION" in
		v*) TAG_QUERY="$VERSION" ;;
		*)  TAG_QUERY="v${VERSION}" ;;
	esac
	RELEASE_API="https://api.github.com/repos/${REPO}/releases/tags/${TAG_QUERY}"
fi

RELEASE_JSON="${TMPDIR_WORK}/release.json"
if [ -n "$TOKEN" ]; then
	HTTP_CODE="$(curl -sSL -w '%{http_code}' \
		-H "Authorization: Bearer ${TOKEN}" \
		-H "Accept: application/vnd.github+json" \
		-H "X-GitHub-Api-Version: 2022-11-28" \
		-o "$RELEASE_JSON" \
		"$RELEASE_API")"
else
	HTTP_CODE="$(curl -sSL -w '%{http_code}' \
		-H "Accept: application/vnd.github+json" \
		-H "X-GitHub-Api-Version: 2022-11-28" \
		-o "$RELEASE_JSON" \
		"$RELEASE_API")"
fi

if [ "$HTTP_CODE" != "200" ]; then
	echo "Error: failed to fetch release metadata from ${RELEASE_API} (HTTP ${HTTP_CODE})" >&2
	if [ "$HTTP_CODE" = "404" ] && [ -z "$TOKEN" ]; then
		echo "Hint: ${REPO} is a private repo. Export GITHUB_TOKEN (or log in with \`gh auth login\`) and retry." >&2
	elif [ "$HTTP_CODE" = "404" ]; then
		echo "Hint: verify that release '${VERSION}' exists and your token has read access to ${REPO}." >&2
	fi
	exit 1
fi

parse_tag() {
	if command -v jq >/dev/null 2>&1; then
		jq -r '.tag_name // empty' "$RELEASE_JSON"
	elif command -v python3 >/dev/null 2>&1; then
		python3 -c 'import json,sys; print(json.load(open(sys.argv[1])).get("tag_name",""))' "$RELEASE_JSON"
	else
		tr '{},' '\n' < "$RELEASE_JSON" | awk -F'"' '$2 == "tag_name" { print $4; exit }'
	fi
}

parse_asset_url() {
	asset_name="$1"
	if command -v jq >/dev/null 2>&1; then
		jq -r --arg name "$asset_name" '.assets[] | select(.name == $name) | .url' "$RELEASE_JSON" | head -n 1
	elif command -v python3 >/dev/null 2>&1; then
		python3 -c '
import json, sys
data = json.load(open(sys.argv[1]))
target = sys.argv[2]
for a in data.get("assets", []):
    if a.get("name") == target:
        print(a.get("url", ""))
        break
' "$RELEASE_JSON" "$asset_name"
	else
		tr '{},' '\n' < "$RELEASE_JSON" | awk -F'"' -v target="$asset_name" '
			$2 == "url" && $4 ~ /^https:\/\/api\.github\.com\/repos\/.*\/releases\/assets\// { url = $4 }
			$2 == "name" { if ($4 == target && url != "") { print url; exit } }
		'
	fi
}

TAG="$(parse_tag)"
if [ -z "$TAG" ]; then
	echo "Error: could not determine release tag from GitHub API response" >&2
	exit 1
fi

VER_NO_V="${TAG#v}"
ARCHIVE="${BINARY}_${VER_NO_V}_${OS}_${ARCH}.tar.gz"
CHECKSUMS="checksums.txt"

download_asset() {
	name="$1"
	dest="$2"
	if [ -n "$TOKEN" ]; then
		asset_url="$(parse_asset_url "$name")"
		if [ -z "$asset_url" ]; then
			echo "Error: release asset '${name}' not found in ${TAG}" >&2
			exit 1
		fi
		curl -fsSL \
			-H "Authorization: Bearer ${TOKEN}" \
			-H "Accept: application/octet-stream" \
			-H "X-GitHub-Api-Version: 2022-11-28" \
			-o "$dest" \
			"$asset_url"
	else
		curl -fsSL -o "$dest" "https://github.com/${REPO}/releases/download/${TAG}/${name}"
	fi
}

echo "Installing ${BINARY} ${TAG} (${OS}/${ARCH})..."
download_asset "$ARCHIVE" "${TMPDIR_WORK}/${ARCHIVE}"
download_asset "$CHECKSUMS" "${TMPDIR_WORK}/${CHECKSUMS}"

# Verify SHA-256 checksum.
EXPECTED_SHA="$(awk -v file="$ARCHIVE" '$2 == file || $2 == ("*" file) { print $1; exit }' "${TMPDIR_WORK}/${CHECKSUMS}")"
if [ -z "$EXPECTED_SHA" ]; then
	echo "Error: checksum for ${ARCHIVE} not found in ${CHECKSUMS}" >&2
	exit 1
fi

if command -v sha256sum >/dev/null 2>&1; then
	ACTUAL_SHA="$(sha256sum "${TMPDIR_WORK}/${ARCHIVE}" | awk '{ print $1 }')"
elif command -v shasum >/dev/null 2>&1; then
	ACTUAL_SHA="$(shasum -a 256 "${TMPDIR_WORK}/${ARCHIVE}" | awk '{ print $1 }')"
else
	echo "Error: neither sha256sum nor shasum found to verify archive integrity" >&2
	exit 1
fi

if [ "$EXPECTED_SHA" != "$ACTUAL_SHA" ]; then
	echo "Error: SHA-256 mismatch for ${ARCHIVE}" >&2
	echo "  expected: ${EXPECTED_SHA}" >&2
	echo "  actual:   ${ACTUAL_SHA}" >&2
	exit 1
fi
echo "Checksum verified (sha256: ${ACTUAL_SHA})."

# Extract binary.
tar -C "$TMPDIR_WORK" -xzf "${TMPDIR_WORK}/${ARCHIVE}" "$BINARY"
chmod 755 "${TMPDIR_WORK}/${BINARY}"

# Install into INSTALL_DIR.
DEST="${INSTALL_DIR}/${BINARY}"
if [ -d "$INSTALL_DIR" ] && [ -w "$INSTALL_DIR" ]; then
	mv "${TMPDIR_WORK}/${BINARY}" "$DEST"
elif [ ! -e "$INSTALL_DIR" ] && mkdir -p "$INSTALL_DIR" 2>/dev/null; then
	mv "${TMPDIR_WORK}/${BINARY}" "$DEST"
elif command -v sudo >/dev/null 2>&1; then
	echo "Installing to ${DEST} (requires sudo)..."
	sudo mkdir -p "$INSTALL_DIR"
	sudo install -m 755 "${TMPDIR_WORK}/${BINARY}" "$DEST"
else
	echo "Error: cannot write to ${INSTALL_DIR} and sudo is unavailable. Set INSTALL_DIR=\$HOME/.local/bin" >&2
	exit 1
fi

echo "Installed: ${DEST}"
"$DEST" --version || true

case ":${PATH}:" in
	*":${INSTALL_DIR}:"*) ;;
	*)
		echo "Note: ${INSTALL_DIR} is not in your PATH. Add it with:"
		echo "  export PATH=\"${INSTALL_DIR}:\$PATH\""
		;;
esac
