#!/bin/bash
# Prepares a cloud machine for this repository's checks. Run as root from the repository.
# Afterwards `dev <command>` runs a command here as an ordinary user with a plain PATH.
set -euo pipefail
repo=$(git rev-parse --show-toplevel)
export DEBIAN_FRONTEND=noninteractive

# Tools the tests expect in /usr/bin; the machine's own git is older than the tests need
need_git=2.54
new_enough() { [ "$(printf '%s\n' "$need_git" "$(/usr/bin/git version | cut -d' ' -f3)" | sort -V | head -1)" = "$need_git" ]; }
apt-get update -qq || true
[ -x /usr/bin/time ] || apt-get install -y -qq time
if ! new_enough; then
  add-apt-repository -y ppa:git-core/ppa && apt-get update -qq && apt-get install -y -qq git || true
fi
if ! new_enough; then
  apt-get install -y -qq build-essential libcurl4-openssl-dev libexpat1-dev libssl-dev zlib1g-dev gettext
  src=$(mktemp -d)
  curl -fsSL https://github.com/git/git/archive/refs/tags/v2.56.1.tar.gz | tar xz -C "$src" --strip-components=1
  make -C "$src" -s -j"$(nproc)" prefix=/usr NO_TCLTK=1 all install
fi
new_enough || { echo "prepare: git is still $(git version)" >&2; exit 1; }

# Go of the home machine, where /usr/bin finds it
goroot=$(cd / && GOTOOLCHAIN=go@GO_VERSION@ go env GOROOT)
[ -d /usr/local/go-home ] || cp -a "$goroot" /usr/local/go-home
ln -sf /usr/local/go-home/bin/go /usr/local/go-home/bin/gofmt /usr/bin/
[ -x /usr/local/bin/lex ] || (cd / && GOBIN=/usr/local/bin go install github.com/aiseeq/lex/cmd/lex@latest)

id dev >/dev/null 2>&1 || useradd -m -s /bin/bash dev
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
  LANG=C.UTF-8 PATH=/usr/local/bin:/usr/bin:/bin:/home/dev/go/bin "${keep[@]}" "$@"
DEV
} > /usr/local/bin/dev
chmod 755 /usr/local/bin/dev
parent=$(dirname "$repo")
while [ "$parent" != / ]; do chmod o+x "$parent"; parent=$(dirname "$parent"); done
dev git config --global user.name dev
dev git config --global user.email dev@example.com
dev go mod download

echo "prepare: done: $(dev git version), $(dev go version), $(dev lex --version), user $(dev id -un)"
