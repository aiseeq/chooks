#!/bin/bash
# Prepares a cloud machine for this repository's checks. Run as root from the repository.
# Afterwards `dev <command>` runs a command here as an ordinary user with a plain PATH.
set -euo pipefail
repo=$(git rev-parse --show-toplevel)
export DEBIAN_FRONTEND=noninteractive

# Tools the tests expect in /usr/bin. The machine's own git is older than the tests need,
# and the network rules let in its sources but no newer package
need_git=2.54
new_enough() { [ "$(printf '%s\n' "$need_git" "$(/usr/bin/git version | cut -d' ' -f3)" | sort -V | head -1)" = "$need_git" ]; }
apt-get update -qq || true
[ -x /usr/bin/time ] || apt-get install -y -qq time
if ! new_enough; then
  apt-get install -y -qq build-essential libcurl4-openssl-dev libexpat1-dev libssl-dev zlib1g-dev gettext
  src=$(mktemp -d)
  curl -fsSL https://github.com/git/git/archive/refs/tags/v2.56.1.tar.gz | tar xz -C "$src" --strip-components=1
  make -C "$src" -s -j"$(nproc)" prefix=/usr NO_TCLTK=1 all install
fi
new_enough || { echo "prepare: git is still $(git version)" >&2; exit 1; }

# Go of the home machine, where /usr/bin finds it
goroot=$(cd / && GOTOOLCHAIN=go@GO_VERSION@ go env GOROOT)
rm -rf /usr/local/go-home
cp -a "$goroot" /usr/local/go-home
ln -sf /usr/local/go-home/bin/go /usr/local/go-home/bin/gofmt /usr/bin/
# lex reports its version only when built from a git clone
if ! [ -x /usr/local/bin/lex ]; then
  src=$(mktemp -d)
  git clone -q https://github.com/aiseeq/lex.git "$src/lex"
  (cd "$src/lex" && /usr/bin/go build -o /usr/local/bin/lex ./cmd/lex)
fi

# Without these tests are skipped or fail. shellcheck and tsc are the versions of the home machine;
# glint checks files outside every tsconfig with the types of node next to tsc
(cd / && GOBIN=/usr/local/bin /usr/bin/go install github.com/aiseeq/akit/v2/cmd/timeit@latest)
curl -fsSL https://github.com/koalaman/shellcheck/releases/download/v@SHELLCHECK_VERSION@/shellcheck-v@SHELLCHECK_VERSION@.linux.x86_64.tar.xz |
  tar xJ -C /usr/local/bin --strip-components=1 --no-same-owner shellcheck-v@SHELLCHECK_VERSION@/shellcheck
npm install -g --loglevel=error --prefix /usr/local typescript@@TSC_VERSION@ @types/node
# tsc starts node, and node's own folder is not on the PATH of dev
[ -x /usr/local/bin/node ] || ln -s "$(readlink -f "$(command -v node)")" /usr/local/bin/node

# Tests write commits under the system user's full name, and scripts expect bash as sh
id dev >/dev/null 2>&1 || useradd -m -c dev -s /bin/bash dev
ln -sf bash /bin/sh
git config --system --get-all safe.directory | grep -qxF "$repo" || git config --system --add safe.directory "$repo"
{
  echo '#!/bin/bash'
  echo '# Runs a command in the repository as an ordinary user'
  printf 'repo=%q\n' "$repo"
  cat <<'DEV'
chown -R dev: "$repo"
keep=()
for name in HTTP_PROXY HTTPS_PROXY NO_PROXY http_proxy https_proxy no_proxy SSL_CERT_FILE SSL_CERT_DIR GIT_SSL_CAINFO GOPROXY GOSUMDB; do
  [ -z "${!name:-}" ] || keep+=("$name=${!name}")
done
cd "$repo"
exec setpriv --reuid=dev --regid=dev --init-groups env -i HOME=/home/dev USER=dev LOGNAME=dev SHELL=/bin/bash \
  LANG=C.UTF-8 GOFLAGS=-modcacherw PATH=/usr/local/bin:/usr/bin:/bin:/home/dev/go/bin "${keep[@]}" "$@"
DEV
} > /usr/local/bin/dev
chmod 755 /usr/local/bin/dev
parent=$(dirname "$repo")
while [ "$parent" != / ]; do chmod o+x "$parent"; parent=$(dirname "$parent"); done
dev git config --global user.name dev
dev git config --global user.email dev@example.com
dev go mod download

git_version=$(dev git version)
go_version=$(dev go version)
lex_version=$(dev lex --version)
timeit=$(dev which timeit)
shellcheck_version=$(dev shellcheck --version | sed -n 's/^version: //p')
tsc_version=$(dev tsc --version)
user=$(dev id -un)
echo "prepare: done: $git_version, $go_version, $lex_version, $timeit, shellcheck $shellcheck_version, tsc $tsc_version, user $user"
