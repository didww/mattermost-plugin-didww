# Contributing

Thanks for helping to improve the plugin. For a bug or an idea, open an issue. For a security problem, follow [SECURITY.md](SECURITY.md) instead.

## Setting up

You need Go (the version in `go.mod`), `make` and, for the integration tests, Docker. The plugin has a Go server part only; there is no webapp to build.

```bash
make apply                                  # generates server/manifest.go from plugin.json
SKIP_DOCKER_TESTS=1 go test -race ./...     # unit tests
make check-style                            # go vet and golangci-lint
make dist                                   # builds dist/<plugin-id>-<version>.tar.gz
```

A fresh checkout doesn't compile until `make apply` has run. `make help` lists the other targets. The README describes the package layout and how to deploy a build to a test server.

## Making a change

- Keep a pull request to one change, and add a test for it. Use the fakes in `server/testutil` and `server/store/kvstore/kvstoretest`; `server/AGENTS.md` says when a different kind of test fits.
- `server/AGENTS.md` also lists the security rules the code follows: permission checks, webhook authentication, validation, audit records, and what may be logged. A change that touches any of these should say so in its description.
- `plugin.json` is the source of truth for the plugin's ID, version and settings. Don't edit the generated `server/manifest.go`.
- Don't use plugin API methods newer than `min_server_version` in `plugin.json` without raising it, and call that out.
- Run `make check-style` and the tests before you push.
- Give the commit a short subject line that says what changed.
- Add a line to [CHANGELOG.md](CHANGELOG.md) for anything a user or admin would notice.

## Testing against DIDWW

SMS and call tests need a DIDWW account. Messages you send are real and are billed to it. To try SMS replies without DIDWW, turn on Mattermost's developer mode and point the SMS OUT endpoint at a local mock server, as the README describes.

Never put real API keys, trunk passwords, webhook secrets, phone numbers or message text in issues, pull requests, tests or logs.

## Releasing

1. In a pull request, set the version in `plugin.json` and give its `CHANGELOG.md` section a date: `## 0.1.0 (2026-12-01)`.
2. Once that's merged, run `make patch`, `make minor` or `make major` on an up-to-date `master`. It works out the next version, asks for confirmation, and pushes a signed `vX.Y.Z` tag, so git needs a signing key. `DRY_RUN=1` only prints the version. The `-rc` variants tag a release candidate.
3. The tag starts the `release` workflow. It checks the tag against `plugin.json` and the changelog, builds the bundle, and drafts a GitHub release with the bundle, its SHA-256 checksum and the changelog section as notes.
4. Look the draft over and publish it.

## License

By contributing you agree that your work is released under the [Apache License 2.0](LICENSE).
