# Contributing to Proxai

Thanks for helping improve Proxai. Bug fixes, documentation, tests, translations and usability improvements are welcome. English and Russian are both fine for issues and pull requests.

## Before you start

- Search [existing issues](https://github.com/Nexonm/proxai/issues) for the problem or idea.
- For a larger change to routing, the daemon, server provisioning or update behavior, discuss the approach in an issue before implementing it.
- Read the [README](README.md), [development guide](go/README.md) and [release checklist](docs/release-checklist.md).
- For security-sensitive problems, follow [SECURITY.md](SECURITY.md) instead of filing a public issue.

## Development workflow

1. Work in a branch based on `main` and keep the change focused.
2. Add or update tests for changes in behavior. Use synthetic routes and disposable servers; never test against another person's server without permission.
3. Format Go files with `gofmt` and run the relevant checks from `go/`:

   ```bash
   go test ./...
   go test -race ./...
   node --experimental-vm-modules --test cmd/clp-gui/frontend-tests/*.test.mjs
   python3 tests/gui-bundle-test.py
   ```

4. For app packaging changes, verify an isolated build with `./gui-build.sh --package "$(mktemp -d)"`. This doesn't replace the installed app. Privileged and external-server tests require an isolated test environment.
5. Open a pull request describing the problem, your solution, and how you tested it. If the change affects configuration or service installation, describe upgrade and rollback behavior.

Use the Go version from `go/go.mod`, Xcode command line tools, Node.js and Python 3. Prefer simple changes that fit the existing architecture.

## Project boundaries

- Keep GUI, CLI and the background service compatible where possible.
- Preserve user routes, private keys and profiles when handling upgrades.
- Do not silently relax host-key verification, file permissions or OS security controls.
- Don't include real routes, private keys, passwords, tokens, server addresses or raw user logs in source, screenshots, tests or reports.
- Retain relevant third-party license notices when adding dependencies. Document how new dependencies are distributed in packages.
- Update both README languages when changing user-facing setup instructions.

By contributing, you confirm that you have the right to submit your changes under the repository's [MIT License](LICENSE). See [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md) for community expectations.
