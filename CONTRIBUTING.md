# Contributing to ClusterAid

Thanks for helping. You don't need a cloud account to work on ClusterAid: the unit tests need nothing but Go,
and you can try most changes on a local cluster in Docker.

Everyone taking part follows the [Code of Conduct](CODE_OF_CONDUCT.md). Found a vulnerability? Don't open an
issue; [report it privately](SECURITY.md).

## Ways to help

- [Report a bug](https://github.com/Obmondo/clusteraid/issues/new?template=bug_report.yml), with the command you ran
  and the part of the log that shows the error. Take secrets out first.
- Fix the docs. A small fix can go straight to a pull request.
- Take a [good first issue](https://github.com/Obmondo/clusteraid/labels/good%20first%20issue), any other
  [open issue](https://github.com/Obmondo/clusteraid/issues), or something from the [roadmap](ROADMAP.md).

For a new feature or a large change, open an issue first so the approach is agreed before you write the code.

## Your first pull request

1. Fork the repository on GitHub, then clone your fork:

   ```sh
   git clone https://github.com/<you>/clusteraid.git
   cd clusteraid
   git switch -c fix/short-description
   ```

2. Set up the tools. With [Nix](https://github.com/DeterminateSystems/nix-installer) and
   [direnv](https://direnv.net/), `direnv allow` gives you all of them. Without Nix, install Go (the version in
   [`go.mod`](go.mod)), `make` and version 2 of [golangci-lint](https://golangci-lint.run/).

3. Make the change. The [code map](docs/architecture/architecture.md#code-map) shows where things live.
   [DEVELOPMENT.md](docs/development/DEVELOPMENT.md) shows how to add a config field or an Argo CD app, and how
   to try it on a local cluster.

4. Run what CI runs:

   ```sh
   make format
   make lint
   make test
   ```

   `make test` takes several minutes, most of them in the prompt tests. The first run takes longer, because it also
   downloads about 630 MB of Go modules. While you work, `go test ./pkg/<package>/...` is quicker.

   If you changed a config struct, a command or a flag, also run `make run-generators` and commit what it
   changes.

5. Commit with a sign-off, push, and open the pull request against `main`:

   ```sh
   git add <files>
   git commit -s -m "fix(<area>): <what you fixed>"
   git push -u origin fix/short-description
   ```

   If it isn't a fix, use another type, such as `docs` or `feat`: see [Commit messages](#commit-messages). In the pull
   request, say what was wrong or missing and how you tested the change, and link the issue.

## Code

- Follow Google's [Go style decisions](https://google.github.io/styleguide/go/decisions).
- Add tests for new code. Some packages have a minimum coverage in [`testcoverage.yaml`](testcoverage.yaml);
  `make check-coverage` checks it. Don't lower one.
- Start a new Go file with the license header the others have. The
  [pre-commit hooks](docs/development/DEVELOPMENT.md#commit-hooks) add it.
- Keep a pull request to one change. Put unrelated cleanup in another.

## Commit messages

CI checks that every commit follows [Conventional Commits](https://www.conventionalcommits.org/). Releases and
the changelog are made from them, so pick the type with care:

```text
feat(config): add the sealed-secrets bucket's endpoint, region and keys
fix(helm): don't crash the failure report on a release with CRDs
docs(recover): list the provider table
```

Sign off every commit with `git commit -s`. It certifies that you wrote the change or may pass it on, as described in
the [Developer Certificate of Origin](https://developercertificate.org/).

`feat` raises the minor version and `fix` the patch version. Add `!` after the type or scope for a change that
breaks existing users, as in `feat(bootstrap)!:`. See [the release process](docs/development/release.md).

## Documentation

- Write for someone who hasn't seen the project. Short sentences, and the command before the explanation.
- Check commands, flags and defaults against the code, and never paste output you haven't seen.
- Draw diagrams in [Mermaid](https://mermaid.js.org/), without a `%%{init}%%` theme, so that GitHub can switch
  them between light and dark. Give any color you set both a `fill` and a `color`.
- Don't edit [`config-reference.md`](docs/reference/config-reference.md) or
  [`cli-reference.md`](docs/reference/cli-reference.md). `make run-generators` writes them from the code.

## Review

A maintainer reviews and merges the pull request. [MAINTAINERS.md](MAINTAINERS.md) lists who looks after which
part, and [GOVERNANCE.md](GOVERNANCE.md) says how decisions are made.

Stuck? Ask in `#clusteraid` on the [CNCF Slack](https://cloud-native.slack.com/archives/C0BLNEHJY8K), after getting an
invite at [slack.cncf.io](https://slack.cncf.io/).
