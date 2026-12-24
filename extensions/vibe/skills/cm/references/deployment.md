# `cm` Deployment & Integrity Pin

This file records the verified `cm` binary metadata installed by `scripts/install.sh --vibe`.

## Installed Artifact

- **Binary path**: `$HOME/.local/bin/cm`
- **Release tag**: `UNPINNED (run scripts/install.sh --vibe to pin)`
- **Target platform**: `<os>/<arch>`
- **Expected SHA-256**: `<run scripts/install.sh --vibe to populate from SHA256SUMS.txt>`
- **File type requirement**: Regular executable file (`0755`, not a symlink)

## Manual Verification

```bash
CM_BIN="$HOME/.local/bin/cm"
test -f "$CM_BIN" && test ! -L "$CM_BIN" && test -x "$CM_BIN"
sha256sum "$CM_BIN"   # macOS fallback: shasum -a 256 "$CM_BIN"
"$CM_BIN" --version
```

When `scripts/install.sh --vibe` (or `--all`) runs, it downloads the release binary and `SHA256SUMS.txt`, verifies the digest, installs the binary atomically as a regular `0755` file, copies this plugin into `${VIBE_HOME:-$HOME/.vibe}/plugins/cm`, and overwrites this file with the exact installed version, path, platform, and verified SHA-256.
