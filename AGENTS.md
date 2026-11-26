# AGENTS.md

Mattermost DIDWW plugin, built from the Mattermost plugin starter template: a Go server plugin (`server/`) only, with no webapp. See `README.md` for features, setup and the package layout.

**Before editing `server/`, read `server/AGENTS.md`.**

## Commands

Don't build, test or install toolchains on the local machine. Edit sources locally, then run everything on the dev server in a throwaway golang container:

```bash
./build/deploy-remote.sh check    # sync, lint, unit tests with -race
./build/deploy-remote.sh          # sync, check, build, install with mmctl
```

The host and SSH key come from the gitignored `.deploy.env`. The full log of the last run is in `~/.cache/mattermost-plugin-build/last-<mode>.log` on the server. For a narrower command, run it the same way the script does (`docker run ... golang:1.26 sh -c '...'` in `~/mattermost-plugin-didww` on the server).

The underlying commands, which run inside that container:

While iterating, run the narrow command; `make test` and `make check-style` reinstall Go tools first, and `make test` also rebuilds the bundle.

```bash
SKIP_DOCKER_TESTS=1 go test ./server/...       # server unit tests only
go test ./server/sms -run TestHandleInbound     # single test
go vet ./... && golangci-lint run ./...        # server lint
make test                                      # full check before pushing
```

`make help` lists the rest (deploy, watch, release bumps, debugger attach).

## Architecture

- `plugin.json` is the source of truth for ID, version, and settings. `make apply` generates `server/manifest.go` from it; it is gitignored, so never edit them. A fresh checkout doesn't compile until `make apply` runs. Never edit `dist/` or `server/dist/`.
- Project-specific make targets go in `build/custom.mk`.
- `min_server_version` is 11.7.0, the oldest supported ESR. Don't use plugin API methods newer than that without bumping it. CI runs the integration tests against that server version.

## Rules that apply everywhere

- The server only authenticates plugin requests. Every route and command that touches data checks the user's permission on that object, on the server; hiding UI is not a check.
- Anything that changes state uses POST, PUT, PATCH or DELETE. The server's CSRF check doesn't cover GET.
- Never send internal errors to clients or write secrets, tokens or message content to logs.
- Don't add dependencies the host, Compass or the standard library already provide. Fix CodeQL alerts instead of adding exclusions to `.github/codeql/codeql-config.yml`; the only one is `go/log-injection`, which the server excludes too.
- In GitHub workflows, pin third-party actions to a commit SHA with the version in a comment, and start from `permissions: {}`.

## Pull requests and commits

- Commit subject: one succinct line. Don't add a `Co-Authored-By` line for the agent.
- In the PR description, call out any change to permissions, authentication, secrets or `min_server_version`.
