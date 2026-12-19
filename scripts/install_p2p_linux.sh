#!/usr/bin/env bash
set -euo pipefail

# Installs the forked Ollama P2P RPC Linux amd64 bundle from your GitHub Releases.
# Usage:
#   GITHUB_REPO="your-user/ollama" VERSION="v0.22.1-p2p" sudo -E ./install_p2p_linux.sh

GITHUB_REPO="${GITHUB_REPO:?Set GITHUB_REPO=owner/repo (e.g. your-user/ollama)}"
VERSION="${VERSION:-latest}"
PREFIX="${PREFIX:-/usr/local}"

if [[ "$(id -u)" -ne 0 ]]; then
  echo "Run as root (sudo -E) so binaries can be installed into ${PREFIX}."
  exit 1
fi

if [[ "${VERSION}" == "latest" ]]; then
  BASE_URL="https://github.com/${GITHUB_REPO}/releases/latest/download"
else
  BASE_URL="https://github.com/${GITHUB_REPO}/releases/download/${VERSION}"
fi

TMPDIR="$(mktemp -d)"
trap 'rm -rf "${TMPDIR}"' EXIT

echo "==> Downloading sha256sums.txt from ${BASE_URL}"
curl -fsSL "${BASE_URL}/sha256sums.txt" -o "${TMPDIR}/sha256sums.txt"

if command -v zstd >/dev/null 2>&1; then
  ARCHIVE="ollama-p2p-rpc-linux-amd64.tar.zst"
else
  ARCHIVE="ollama-p2p-rpc-linux-amd64.tgz"
fi

echo "==> Downloading ${ARCHIVE}"
curl -fsSL "${BASE_URL}/${ARCHIVE}" -o "${TMPDIR}/${ARCHIVE}"

echo "==> Verifying SHA-256 checksum"
(
  cd "${TMPDIR}"
  grep " ${ARCHIVE}$" sha256sums.txt | sha256sum -c -
)

echo "==> Extracting to ${PREFIX}"
if [[ "${ARCHIVE}" == *.tar.zst ]]; then
  zstd -dc "${TMPDIR}/${ARCHIVE}" | tar -C "${PREFIX}" -xf -
else
  tar -C "${PREFIX}" -xzf "${TMPDIR}/${ARCHIVE}"
fi

chmod 0755 "${PREFIX}/bin/ollama"
[[ -f "${PREFIX}/bin/ollama-rpc-server" ]] && chmod 0755 "${PREFIX}/bin/ollama-rpc-server"

# Ensure hardened non-login system user with GPU group access exists
if ! id ollama >/dev/null 2>&1; then
  useradd -r -s /bin/false -U -m -d /usr/share/ollama ollama
fi
usermod -aG video,render ollama 2>/dev/null || true

# Write secret template (0600) if not present
mkdir -p /etc/ollama
if [[ ! -f /etc/ollama/p2p-rpc.env ]]; then
  cat <<'EOF' > /etc/ollama/p2p-rpc.env
# Bind RPC listener ONLY to your trusted LAN / WireGuard IP (never public internet!)
# OLLAMA_RPC_LISTEN=192.168.1.10:50052
# OLLAMA_RPC_PEERS=192.168.1.11:50052
# OLLAMA_RPC_SECRET=replace-with-32-byte-random-hex
OLLAMA_RPC_CACHE=true
OLLAMA_RPC_REQUIRE_SECRET=true
EOF
  chown ollama:ollama /etc/ollama/p2p-rpc.env
  chmod 0600 /etc/ollama/p2p-rpc.env
  echo "==> Created template /etc/ollama/p2p-rpc.env (chmod 0600)"
fi

echo "==> Installed binaries:"
ls -lh "${PREFIX}/bin/ollama" "${PREFIX}/bin/ollama-rpc-server" 2>/dev/null || true
echo "==> Done. Edit /etc/ollama/p2p-rpc.env and add EnvironmentFile=-/etc/ollama/p2p-rpc.env to your ollama.service drop-in."
