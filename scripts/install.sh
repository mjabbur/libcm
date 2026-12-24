#!/usr/bin/env bash
set -euo pipefail
umask 022

REPO_SLUG="mjabbur/libcm"
REPO_URL="https://github.com/${REPO_SLUG}"
BIN_DIR="${HOME}/.local/bin"
VERSION=""
INSTALL_AGY=0
INSTALL_VIBE=0

TMP_DIR=""
STAGED_BIN=""
SRC_ROOT=""

cleanup() {
  if [ -n "${STAGED_BIN}" ] && [ -e "${STAGED_BIN}" ]; then
    rm -f "${STAGED_BIN}"
  fi
  if [ -n "${TMP_DIR}" ] && [ -d "${TMP_DIR}" ]; then
    rm -rf "${TMP_DIR}"
  fi
}
trap cleanup EXIT

log() {
  printf '[cm-install] %s\n' "$*"
}

warn() {
  printf '[cm-install] warning: %s\n' "$*" >&2
}

die() {
  printf '[cm-install] error: %s\n' "$*" >&2
  exit 1
}

usage() {
  cat <<'EOF'
Install prebuilt `cm` binary (SHA-256 verified) and optional AI agent plugins.

Usage:
  install.sh [OPTIONS]

Options:
  --agy             Install the Antigravity plugin (`agy plugin install`)
  --vibe            Install the Mistral Vibe plugin into `${VIBE_HOME:-$HOME/.vibe}/plugins/cm`
  --all             Install both Antigravity and Mistral Vibe plugins
  --version vX.Y.Z  Release tag to install (default: latest GitHub release)
  --bin-dir DIR     Target binary directory (default: $HOME/.local/bin)
  -h, --help        Show this help message and exit

Examples:
  ./scripts/install.sh --agy
  ./scripts/install.sh --vibe --version v0.5.0
  ./scripts/install.sh --all --bin-dir "$HOME/.local/bin"
EOF
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --agy)
      INSTALL_AGY=1
      shift
      ;;
    --vibe)
      INSTALL_VIBE=1
      shift
      ;;
    --all)
      INSTALL_AGY=1
      INSTALL_VIBE=1
      shift
      ;;
    --version)
      [ "$#" -ge 2 ] && [ -n "$2" ] || die "--version requires a value (e.g. v0.5.0)"
      VERSION="$2"
      shift 2
      ;;
    --version=*)
      VERSION="${1#*=}"
      [ -n "$VERSION" ] || die "--version requires a value (e.g. v0.5.0)"
      shift
      ;;
    --bin-dir)
      [ "$#" -ge 2 ] && [ -n "$2" ] || die "--bin-dir requires a directory path"
      BIN_DIR="$2"
      shift 2
      ;;
    --bin-dir=*)
      BIN_DIR="${1#*=}"
      [ -n "$BIN_DIR" ] || die "--bin-dir requires a directory path"
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      printf '[cm-install] error: unknown option: %s\n\n' "$1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

fetch_text() {
  local url="$1"
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL "$url"
  elif command -v wget >/dev/null 2>&1; then
    wget -qO- "$url"
  else
    die "Neither curl nor wget is installed."
  fi
}

download_file() {
  local url="$1"
  local dest="$2"
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL -o "$dest" "$url"
  elif command -v wget >/dev/null 2>&1; then
    wget -q -O "$dest" "$url"
  else
    die "Neither curl nor wget is installed."
  fi
}

compute_sha256() {
  local file="$1"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$file" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$file" | awk '{print $1}'
  else
    die "Neither sha256sum nor shasum is available to verify SHA-256."
  fi
}

detect_platform() {
  local raw_os raw_arch
  raw_os="$(uname -s)"
  raw_arch="$(uname -m)"

  case "$raw_os" in
    Linux) OS="linux" ;;
    Darwin) OS="darwin" ;;
    MINGW*|MSYS*|CYGWIN*) OS="windows" ;;
    *) die "Unsupported operating system: ${raw_os}" ;;
  esac

  case "$raw_arch" in
    x86_64|amd64) ARCH="amd64" ;;
    arm64|aarch64) ARCH="arm64" ;;
    *) die "Unsupported architecture: ${raw_arch}" ;;
  esac

  if [ "$OS" = "windows" ]; then
    if [ "$ARCH" != "amd64" ]; then
      die "Unsupported Windows architecture: ${raw_arch} (only amd64 experimental builds exist)"
    fi
    ASSET_NAME="cm-windows-amd64.exe"
    BIN_NAME="cm.exe"
    warn "Windows prebuilt binaries are experimental (cross-compiled, not tested on native Windows CI)."
  else
    ASSET_NAME="cm-${OS}-${ARCH}"
    BIN_NAME="cm"
  fi
}

resolve_tag() {
  if [ -n "$VERSION" ]; then
    case "$VERSION" in
      v*) TAG="$VERSION" ;;
      *) TAG="v${VERSION}" ;;
    esac
    return 0
  fi

  local api_url="https://api.github.com/repos/${REPO_SLUG}/releases/latest"
  local response tag
  if ! response="$(fetch_text "$api_url")"; then
    die "Failed to query latest release from ${api_url}. Re-run with --version vX.Y.Z."
  fi

  tag="$(printf '%s\n' "$response" | grep -m1 '"tag_name":' | sed -E 's/.*"tag_name":[[:space:]]*"([^"]+)".*/\1/' || true)"
  if [ -z "$tag" ]; then
    die "Could not determine latest release tag from GitHub API. Re-run with --version vX.Y.Z."
  fi
  TAG="$tag"
}

install_binary() {
  local base_url="${REPO_URL}/releases/download/${TAG}"
  local asset_path="${TMP_DIR}/${ASSET_NAME}"
  local sums_path="${TMP_DIR}/SHA256SUMS.txt"

  log "Downloading ${ASSET_NAME} (${TAG})..."
  download_file "${base_url}/${ASSET_NAME}" "$asset_path" || die "Failed to download ${base_url}/${ASSET_NAME}"
  download_file "${base_url}/SHA256SUMS.txt" "$sums_path" || die "Failed to download ${base_url}/SHA256SUMS.txt"

  local expected_sha actual_sha
  expected_sha="$(awk -v name="$ASSET_NAME" '$2 == name || $2 == ("*" name) { print $1; exit }' "$sums_path")"
  [ -n "$expected_sha" ] || die "No SHA-256 entry found for ${ASSET_NAME} in SHA256SUMS.txt"

  actual_sha="$(compute_sha256 "$asset_path")"
  if [ "$actual_sha" != "$expected_sha" ]; then
    die "SHA-256 mismatch for ${ASSET_NAME}: expected ${expected_sha}, got ${actual_sha}"
  fi
  ACTUAL_SHA="$actual_sha"
  log "Verified SHA-256: ${ACTUAL_SHA}"

  mkdir -p "$BIN_DIR"
  TARGET_BIN="${BIN_DIR}/${BIN_NAME}"
  STAGED_BIN="${BIN_DIR}/.${BIN_NAME}.tmp.$$"

  install -m 0755 "$asset_path" "$STAGED_BIN"
  mv -f "$STAGED_BIN" "$TARGET_BIN"
  STAGED_BIN=""
  log "Installed binary to ${TARGET_BIN}"
}

resolve_source_root() {
  if [ -n "$SRC_ROOT" ]; then
    return 0
  fi

  local script_dir="" candidate=""
  if [ -n "${BASH_SOURCE[0]:-}" ] && [ -f "${BASH_SOURCE[0]}" ]; then
    script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
    candidate="$(cd "${script_dir}/.." && pwd)"
    if [ -f "${candidate}/extensions/agy/plugin.json" ] && [ -f "${candidate}/extensions/vibe/plugin.json" ]; then
      SRC_ROOT="$candidate"
      return 0
    fi
  fi

  command -v tar >/dev/null 2>&1 || die "'tar' is required to extract agent plugins from release archive."
  local tarball_url="${REPO_URL}/archive/refs/tags/${TAG}.tar.gz"
  local tarball_path="${TMP_DIR}/source.tar.gz"
  local extract_dir="${TMP_DIR}/src"

  log "Fetching plugin files from ${TAG} archive..."
  download_file "$tarball_url" "$tarball_path" || die "Failed to download ${tarball_url}"
  mkdir -p "$extract_dir"
  tar -xzf "$tarball_path" -C "$extract_dir"

  candidate="$(find "$extract_dir" -mindepth 1 -maxdepth 1 -type d | head -n 1)"
  if [ -z "$candidate" ] || [ ! -f "${candidate}/extensions/agy/plugin.json" ] || [ ! -f "${candidate}/extensions/vibe/plugin.json" ]; then
    die "Extracted archive ${TAG} is missing extensions/agy or extensions/vibe."
  fi
  SRC_ROOT="$candidate"
}

install_agy_plugin() {
  if ! command -v agy >/dev/null 2>&1; then
    die "Antigravity CLI ('agy') was not found on PATH. Install 'agy' first or run without --agy."
  fi
  resolve_source_root
  log "Installing Antigravity plugin from ${SRC_ROOT}/extensions/agy..."
  agy plugin install "${SRC_ROOT}/extensions/agy"
}

install_vibe_plugin() {
  resolve_source_root

  local vibe_home="${VIBE_HOME:-${HOME}/.vibe}"
  local plugin_dir="${vibe_home}/plugins/cm"
  local refs_dir="${plugin_dir}/skills/cm/references"

  mkdir -p "$refs_dir"
  chmod 0755 "${vibe_home}" "${vibe_home}/plugins" "$plugin_dir" "${plugin_dir}/skills" "${plugin_dir}/skills/cm" "$refs_dir" 2>/dev/null || true

  install -m 0644 "${SRC_ROOT}/extensions/vibe/plugin.json" "${plugin_dir}/plugin.json"
  install -m 0644 "${SRC_ROOT}/extensions/vibe/skills/cm/SKILL.md" "${plugin_dir}/skills/cm/SKILL.md"

  local ref_file
  for ref_file in "${SRC_ROOT}/extensions/agy/skills/codemode/references/"*.md; do
    [ -f "$ref_file" ] || continue
    install -m 0644 "$ref_file" "${refs_dir}/$(basename "$ref_file")"
  done

  local bin_version=""
  bin_version="$("$TARGET_BIN" --version 2>/dev/null || printf '%s' "$TAG")"

  cat > "${refs_dir}/deployment.md" <<EOF
# \`cm\` Deployment & Integrity Pin

Generated by \`scripts/install.sh --vibe\`.

## Installed Artifact

- **Binary path**: \`${TARGET_BIN}\`
- **Release tag**: \`${TAG}\`
- **Reported version**: \`${bin_version}\`
- **Target platform**: \`${OS}/${ARCH}\`
- **Expected SHA-256**: \`${ACTUAL_SHA}\`
- **Checksum source**: \`${REPO_URL}/releases/download/${TAG}/SHA256SUMS.txt\`
- **File type requirement**: Regular executable file (\`0755\`, not a symlink)

## Manual Verification

\`\`\`bash
CM_BIN="${TARGET_BIN}"
test -f "\$CM_BIN" && test ! -L "\$CM_BIN" && test -x "\$CM_BIN"
sha256sum "\$CM_BIN"   # macOS fallback: shasum -a 256 "\$CM_BIN"
"\$CM_BIN" --version
\`\`\`
EOF
  chmod 0644 "${refs_dir}/deployment.md"

  log "Installed Mistral Vibe plugin to ${plugin_dir}"
}

main() {
  TMP_DIR="$(mktemp -d)"
  detect_platform
  resolve_tag
  install_binary

  if [ "$INSTALL_AGY" -eq 1 ]; then
    install_agy_plugin
  fi
  if [ "$INSTALL_VIBE" -eq 1 ]; then
    install_vibe_plugin
  fi
  if [ "$INSTALL_AGY" -eq 0 ] && [ "$INSTALL_VIBE" -eq 0 ]; then
    log "Binary installed. Pass --agy, --vibe, or --all to install agent plugins."
  fi

  case ":${PATH}:" in
    *":${BIN_DIR}:"*) ;;
    *) warn "${BIN_DIR} is not currently on your PATH." ;;
  esac
}

main
