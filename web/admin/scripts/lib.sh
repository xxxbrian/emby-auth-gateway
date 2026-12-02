#!/usr/bin/env bash
# Shared helpers for the admin/audio/subtitle e2e runners. Source, do not run.
#
# Env:
#   ADMIN_E2E_EMAIL / ADMIN_E2E_PASSWORD  shared superuser credentials
#   E2E_SKIP_SPA_BUILD=1                  reuse the already built internal/adminui/dist
#   E2E_GATEWAY_BINARY=<path>             use a prebuilt gateway instead of go build
#   SKIP_BROWSER_INSTALL=1                skip `npx playwright install chromium`
# Runners must not run concurrently (they share npm ci and the embed dir); the
# lock below only serializes the SPA build.

E2E_LIB_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
E2E_ADMIN_DIR="$(cd "${E2E_LIB_DIR}/.." && pwd)"
E2E_ROOT="$(cd "${E2E_ADMIN_DIR}/../.." && pwd)"

export ADMIN_E2E_EMAIL="${ADMIN_E2E_EMAIL:-admin@test.local}"
export ADMIN_E2E_PASSWORD="${ADMIN_E2E_PASSWORD:-adminpass123}"

e2e_go() {
  if command -v mise >/dev/null 2>&1; then
    # mise.toml pins the same toolchain as go.mod's toolchain line.
    mise exec -- go "$@"
  else go "$@"; fi
}

# e2e_build_spa: npm ci + check + e2e typecheck + build, under an mkdir lock.
e2e_build_spa() {
  if [[ "${E2E_SKIP_SPA_BUILD:-0}" == 1 || "${SUBTITLE_E2E_SKIP_ADMIN_BUILD:-0}" == 1 ]]; then
    echo "Skipping SPA build (E2E_SKIP_SPA_BUILD)"
    return 0
  fi
  local lock="${TMPDIR:-/tmp}/eag-e2e-spa.lock" waited=0
  until mkdir "${lock}" 2>/dev/null; do
    # A runner killed mid-build (Ctrl-C, SIGKILL) never removes its lock;
    # take over a lock whose owner is gone instead of waiting it out.
    local owner
    owner="$(cat "${lock}/pid" 2>/dev/null || true)"
    if [[ -n "${owner}" ]] && ! kill -0 "${owner}" 2>/dev/null; then
      echo "Removing stale ${lock} (owner ${owner} is gone)" >&2
      rm -rf "${lock}"
      continue
    fi
    sleep 1; waited=$((waited + 1))
    if [[ ${waited} -ge 600 ]]; then echo "Timed out waiting for ${lock}" >&2; return 1; fi
  done
  echo "$$" > "${lock}/pid"
  local rc=0
  (
    cd "${E2E_ADMIN_DIR}"
    if [[ -f package-lock.json ]]; then npm ci; else npm install; fi
    npm run check
    npx tsc --noEmit -p tsconfig.e2e.json
    npm run build
  ) || rc=$?
  rm -rf "${lock}"
  return ${rc}
}

# e2e_gateway_binary <dest>: copy E2E_GATEWAY_BINARY or build a fresh one.
e2e_gateway_binary() {
  local dest="$1" prebuilt="${E2E_GATEWAY_BINARY:-${SUBTITLE_E2E_GATEWAY_BINARY:-}}"
  if [[ -n "${prebuilt}" ]]; then cp "${prebuilt}" "${dest}"
  else (cd "${E2E_ROOT}" && e2e_go build -o "${dest}" ./cmd/gateway); fi
}

e2e_install_browser() {
  if [[ "${SKIP_BROWSER_INSTALL:-0}" != 1 ]]; then (cd "${E2E_ADMIN_DIR}" && npx playwright install chromium); fi
}
