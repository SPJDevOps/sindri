#!/usr/bin/env bash
# SIN-51: compare Sindri's npm tarball parser with what npm, pnpm and yarn install.
#
# Local only: the clients install tarballs from files, with --ignore-scripts, into
# temp directories. The one network use is fetching the pinned pnpm and yarn from
# npmjs into a temp prefix. Nothing is installed globally and nothing is published.
# Uses the npm on PATH.
#
# Also runs under Git Bash on Windows (SIN-58, .github/workflows/npm-windows.yml).
# There the clients are .cmd shims and native programs, so every path handed to one
# goes through native_path (cygpath -m), and the temp home is set through USERPROFILE,
# APPDATA and LOCALAPPDATA as well as HOME. On macOS and Linux nothing changes.
set -euo pipefail

case "$(uname -s)" in
  MINGW* | MSYS* | CYGWIN*) WINDOWS=1 ;;
  *) WINDOWS=0 ;;
esac

# native_path prints a path in the form a native program reads: C:/Users/x on Windows,
# the path as it is elsewhere. -l gives the long form of a name, so no 8.3 spelling
# such as RUNNER~1 ends up in a path the clients report.
native_path() {
  if [ "${WINDOWS}" = 1 ]; then cygpath -ml "$1"; else printf '%s\n' "$1"; fi
}

PNPM_VERSION="${PNPM_VERSION:-10.34.9}"
YARN_VERSION="${YARN_VERSION:-1.22.22}"

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/sindri-npm-differential.XXXXXX")"
# Go's module cache is read-only, so it must stay at its real location, not under
# the temp home below. The same goes for GOPATH and GOENV, which Go derives from the
# home directory and the config directory, both of which move on Windows.
GOMODCACHE="$(go env GOMODCACHE)"
GOCACHE="$(go env GOCACHE)"
GOPATH="$(go env GOPATH)"
GOENV="$(go env GOENV)"
export GOMODCACHE GOCACHE GOPATH GOENV
trap 'chmod -R u+w "${WORK}" 2>/dev/null || true; rm -rf "${WORK}"' EXIT

TOOLS="${WORK}/tools"
mkdir -p "${TOOLS}" "${WORK}/home" "${WORK}/home/AppData/Roaming" "${WORK}/home/AppData/Local"

# Every client gets a home inside the temp directory, so no cache or config is
# written outside it.
export HOME="${WORK}/home"
if [ "${WINDOWS}" = 1 ]; then
  # Node's os.homedir() reads USERPROFILE, and the clients keep config and caches under
  # APPDATA and LOCALAPPDATA, so HOME alone would leave them in the runner's profile.
  export USERPROFILE APPDATA LOCALAPPDATA
  USERPROFILE="$(native_path "${WORK}/home")"
  APPDATA="$(native_path "${WORK}/home/AppData/Roaming")"
  LOCALAPPDATA="$(native_path "${WORK}/home/AppData/Local")"
fi
export XDG_CACHE_HOME="$(native_path "${WORK}/home/.cache")"
export XDG_DATA_HOME="$(native_path "${WORK}/home/.local/share")"
export XDG_CONFIG_HOME="$(native_path "${WORK}/home/.config")"
export npm_config_cache="$(native_path "${WORK}/home/.npm")"
export npm_config_userconfig="$(native_path "${WORK}/home/.npmrc")"
export npm_config_globalconfig="$(native_path "${WORK}/home/.npmrc-global")"
export npm_config_update_notifier=false
export npm_config_manage_package_manager_versions=false

# On Windows each client is a .cmd shim next to an extensionless shell script of the
# same name. Go can run the shim, and cannot run the script.
SUFFIX=""
if [ "${WINDOWS}" = 1 ]; then SUFFIX=".cmd"; fi
NPM_BIN="$(command -v "npm${SUFFIX}")"
PNPM_BIN="${TOOLS}/node_modules/.bin/pnpm${SUFFIX}"
YARN_BIN="${TOOLS}/node_modules/.bin/yarn${SUFFIX}"

echo "npm   $(npm --version)  ($(native_path "${NPM_BIN}"))"
npm install --prefix "$(native_path "${TOOLS}")" --ignore-scripts --no-audit --no-fund --no-package-lock \
  "pnpm@${PNPM_VERSION}" "yarn@${YARN_VERSION}" >/dev/null
echo "pnpm  $("${PNPM_BIN}" --version)"
echo "yarn  $("${YARN_BIN}" --version)"
echo

export SINDRI_DIFF_NPM SINDRI_DIFF_PNPM SINDRI_DIFF_YARN SINDRI_DIFF_WORK
SINDRI_DIFF_NPM="$(native_path "${NPM_BIN}")"
SINDRI_DIFF_PNPM="$(native_path "${PNPM_BIN}")"
SINDRI_DIFF_YARN="$(native_path "${YARN_BIN}")"
SINDRI_DIFF_WORK="$(native_path "${WORK}/runs")"
mkdir -p "${WORK}/runs"

cd "${ROOT}"
go test -tags differential -count=1 -timeout 25m -v -parallel 4 -run '^TestDifferential_' ./internal/proto/npm/ |
  grep -Ev '^(=== (RUN|PAUSE|CONT|NAME)|\s*--- PASS)'
exit "${PIPESTATUS[0]}"
