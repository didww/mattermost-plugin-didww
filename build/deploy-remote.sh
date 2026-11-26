#!/usr/bin/env bash
# Syncs the working tree (including uncommitted changes) to a remote Docker host
# and runs everything there in a throwaway golang container; nothing is built,
# tested or installed locally.
#
# Usage: build/deploy-remote.sh [check|deploy]
#   check   lint (go vet + golangci-lint) and unit tests with -race
#   deploy  check, then build the bundle and install it with mmctl (default)
#
# Settings come from the environment or a gitignored .deploy.env:
#   DEPLOY_HOST         user@host (required); the user needs docker and sudo
#   DEPLOY_SSH_KEY      private key for ssh (optional)
#   DEPLOY_DIR          source directory on the host, relative to home (default mattermost-plugin-didww)
#   DEPLOY_COMPOSE_DIR  mattermost/docker checkout on the host, relative to home (default docker)
#   DEPLOY_CONTAINER    Mattermost container name (default docker-mattermost-1)
#   GO_IMAGE            build image (default golang:1.26; GOTOOLCHAIN=auto fetches the go.mod version)
set -euo pipefail
MODE=${1:-deploy}
case "$MODE" in check | deploy) ;; *)
	echo "usage: $0 [check|deploy]" >&2
	exit 2
	;;
esac
cd "$(dirname "$0")/.."
if [ -f .deploy.env ]; then
	. ./.deploy.env
fi
: "${DEPLOY_HOST:?set DEPLOY_HOST (user@host), e.g. in .deploy.env}"
DEPLOY_SSH_KEY=${DEPLOY_SSH_KEY:-}
DEPLOY_DIR=${DEPLOY_DIR:-mattermost-plugin-didww}
DEPLOY_COMPOSE_DIR=${DEPLOY_COMPOSE_DIR:-docker}
DEPLOY_CONTAINER=${DEPLOY_CONTAINER:-docker-mattermost-1}
GO_IMAGE=${GO_IMAGE:-golang:1.26}

ssh_cmd="ssh -o BatchMode=yes"
if [ -n "$DEPLOY_SSH_KEY" ]; then
	ssh_cmd="$ssh_cmd -i $DEPLOY_SSH_KEY -o IdentitiesOnly=yes"
fi

echo "==> Syncing sources to $DEPLOY_HOST:$DEPLOY_DIR"
rsync -az --delete -e "$ssh_cmd" \
	--exclude /bin/ --exclude /dist/ --exclude /build/bin/ --exclude /server/dist/ \
	--exclude /server/manifest.go --exclude /.deploy.env --exclude .DS_Store \
	./ "$DEPLOY_HOST:$DEPLOY_DIR/"

remote_env=$(printf 'MODE=%q DEPLOY_DIR=%q DEPLOY_COMPOSE_DIR=%q DEPLOY_CONTAINER=%q GO_IMAGE=%q' \
	"$MODE" "$DEPLOY_DIR" "$DEPLOY_COMPOSE_DIR" "$DEPLOY_CONTAINER" "$GO_IMAGE")

$ssh_cmd "$DEPLOY_HOST" "$remote_env bash -s" <<'REMOTE'
set -euo pipefail
cd ~/"$DEPLOY_DIR"
cache=~/.cache/mattermost-plugin-build
mkdir -p "$cache"

# Lint and test first, so a failing change is never installed. Go tools land in
# ./bin (kept between runs, since rsync excludes it) and caches in $cache.
steps='make check-style && SKIP_DOCKER_TESTS=1 go test -race ./...'
if [ "$MODE" = deploy ]; then
	steps="$steps && make dist MM_SERVICESETTINGS_ENABLEDEVELOPER=1 DEFAULT_GOOS=linux DEFAULT_GOARCH=amd64"
fi

echo "==> Running $MODE on $(hostname) with $GO_IMAGE (log: $cache/last-$MODE.log)"
if ! docker run --rm --user "$(id -u):$(id -g)" \
	-v "$PWD:/src" -v "$cache:/cache" -w /src \
	-e HOME=/cache -e GOCACHE=/cache/go-build -e GOMODCACHE=/cache/mod \
	-e GOLANGCI_LINT_CACHE=/cache/golangci-lint -e GOTOOLCHAIN=auto \
	"$GO_IMAGE" sh -c "$steps" >"$cache/last-$MODE.log" 2>&1; then
	echo "==> FAILED; last lines of the log:"
	tail -40 "$cache/last-$MODE.log"
	exit 1
fi
grep -E '^(ok|FAIL|---)|issues|^[0-9]+ issues' "$cache/last-$MODE.log" | grep -v 'no test files' || true
if [ "$MODE" = check ]; then
	echo "==> Checks passed"
	exit 0
fi

plugin_id=$(./build/bin/manifest id)
bundle=$(ls dist/*.tar.gz)
data=~/"$DEPLOY_COMPOSE_DIR"/volumes/app/mattermost/data
mmctl="docker exec $DEPLOY_CONTAINER mmctl --local"

echo "==> Installing $(basename "$bundle")"
sudo install -o 2000 -g 2000 -m 0644 "$bundle" "$data/plugin-deploy.tar.gz"
trap 'sudo rm -f "$data/plugin-deploy.tar.gz"' EXIT
$mmctl plugin add --force /mattermost/data/plugin-deploy.tar.gz
$mmctl plugin enable "$plugin_id"
echo "==> Deployed $plugin_id: $(sha256sum "dist/$plugin_id/server/dist/plugin-linux-amd64" | cut -c1-16)"
REMOTE
