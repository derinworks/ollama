#!/usr/bin/env bash
set -euo pipefail

# Builds a streamlined Linux amd64 Ollama P2P RPC installation bundle:
#   - dist/release/ollama-p2p-rpc-linux-amd64.tar.zst (primary)
#   - dist/release/ollama-p2p-rpc-linux-amd64.tgz     (fallback)
#   - dist/release/sha256sums.txt
#
# Designed to stay well inside GitHub Actions free-tier runner RAM, disk, and
# 2 GiB release asset limits (skips ROCm, samples, and multi-arch emulation).

VERSION="${VERSION:-$(git describe --tags --always --dirty 2>/dev/null || echo 'v0.0.0-dev')}"
ENABLE_CUDA="${ENABLE_CUDA:-true}"
CUDA_ARCHITECTURES="${CUDA_ARCHITECTURES:-75;80;86;89;120}"
CUDA_NVCC_THREADS="${CUDA_NVCC_THREADS:-2}"
PARALLEL="${PARALLEL:-$(nproc)}"

STAGE_DIR="$(pwd)/dist/stage"
RELEASE_DIR="$(pwd)/dist/release"
rm -rf "${STAGE_DIR}" "${RELEASE_DIR}"
mkdir -p "${STAGE_DIR}/bin" "${STAGE_DIR}/lib/ollama" "${RELEASE_DIR}"

echo "==> [1/4] Configuring native C/C++ GGML + RPC build (CUDA=${ENABLE_CUDA}, ARCH=${CUDA_ARCHITECTURES})"

COMMON_CMAKE_ARGS=(
  -G Ninja
  -DCMAKE_BUILD_TYPE=Release
  -DGGML_RPC=ON
  -DGGML_RPC_NO_RDMA=1
  -DOLLAMA_ENABLE_P2P_RPC=ON
  -DCMAKE_C_COMPILER_LAUNCHER=ccache
  -DCMAKE_CXX_COMPILER_LAUNCHER=ccache
)

if [[ "${ENABLE_CUDA}" == "true" ]]; then
  COMMON_CMAKE_ARGS+=(
    -DGGML_CUDA=ON
    -DCMAKE_CUDA_ARCHITECTURES="${CUDA_ARCHITECTURES}"
    -DCMAKE_CUDA_FLAGS="-t ${CUDA_NVCC_THREADS}"
  )
else
  COMMON_CMAKE_ARGS+=(-DGGML_CUDA=OFF)
fi

BUILD_DIR="build/p2p-linux-amd64"

# Support both upstream's modern llama/server FetchContent layout (v0.22+) and legacy root CMakeLists.txt
if [[ -f "llama/server/CMakeLists.txt" ]]; then
  cmake -S llama/server -B "${BUILD_DIR}" "${COMMON_CMAKE_ARGS[@]}" \
    -DCMAKE_INSTALL_PREFIX="${STAGE_DIR}"

  # Build llama-server plus whichever RPC server target name this llama.cpp version defines
  TARGETS=(llama-server)
  if cmake --build "${BUILD_DIR}" --target help | grep -qE '(^|[[:space:]])ggml-rpc-server(:|$)'; then
    TARGETS+=(ggml-rpc-server)
  elif cmake --build "${BUILD_DIR}" --target help | grep -qE '(^|[[:space:]])rpc-server(:|$)'; then
    TARGETS+=(rpc-server)
  fi

  echo "==> [2/4] Building targets: ${TARGETS[*]}"
  cmake --build "${BUILD_DIR}" --target "${TARGETS[@]}" --parallel "${PARALLEL}"

  # Stage llama-server, RPC worker binary, and shared libs
  find "${BUILD_DIR}" -maxdepth 4 -type f -name 'llama-server*' -executable \
    -exec cp -L {} "${STAGE_DIR}/lib/ollama/" \;
  find "${BUILD_DIR}" -maxdepth 4 -type f \( -name 'ollama-rpc-server' -o -name 'ggml-rpc-server' -o -name 'rpc-server' \) -executable \
    -exec cp -L {} "${STAGE_DIR}/bin/ollama-rpc-server" \;
  find "${BUILD_DIR}" -type f \( -name 'libggml*.so*' -o -name 'libllama*.so*' \) | while read -r lib; do
    cp -a "${lib}" "${STAGE_DIR}/lib/ollama/"
  done
else
  cmake -B "${BUILD_DIR}" "${COMMON_CMAKE_ARGS[@]}" \
    -DCMAKE_INSTALL_PREFIX="${STAGE_DIR}"
  echo "==> [2/4] Building root CMake project"
  cmake --build "${BUILD_DIR}" --parallel "${PARALLEL}"
  cmake --install "${BUILD_DIR}" --strip || true

  # Fallback copies in case install rules omit rpc-server or libggml-rpc
  find "${BUILD_DIR}" -type f -name 'libggml*.so*' -exec cp -a {} "${STAGE_DIR}/lib/ollama/" \;
  find "${BUILD_DIR}" -type f \( -name 'ollama-rpc-server' -o -name 'ggml-rpc-server' -o -name 'rpc-server' \) -executable \
    -exec cp -L {} "${STAGE_DIR}/bin/ollama-rpc-server" \;
fi

# Strip shared libraries to shrink bundle size
find "${STAGE_DIR}/lib/ollama" -type f -name '*.so*' -exec strip --strip-unneeded {} \; 2>/dev/null || true

echo "==> [3/4] Building Ollama Go binary (${VERSION})"
GOFLAGS_LDFLAGS="-s -w -X github.com/ollama/ollama/version.Version=${VERSION#v} -X github.com/ollama/ollama/server.mode=release"
CGO_ENABLED=1 go build -trimpath -ldflags="${GOFLAGS_LDFLAGS}" -o "${STAGE_DIR}/bin/ollama" .

echo "==> [4/4] Packaging installation bundles"
tar -C "${STAGE_DIR}" -cf - bin lib | zstd -T0 -9 -o "${RELEASE_DIR}/ollama-p2p-rpc-linux-amd64.tar.zst"
tar -C "${STAGE_DIR}" -czf "${RELEASE_DIR}/ollama-p2p-rpc-linux-amd64.tgz" bin lib

(
  cd "${RELEASE_DIR}"
  sha256sum ollama-p2p-rpc-linux-amd64.tar.zst ollama-p2p-rpc-linux-amd64.tgz > sha256sums.txt
)

echo "==> Build complete:"
ls -lh "${RELEASE_DIR}"
