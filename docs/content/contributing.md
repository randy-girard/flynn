---
title: Contributing
layout: docs
toc_min_level: 2
---

# Contributing

Contributions to this Flynn fork are welcome. Please read this page and the [development guide](development.html.md) before opening a pull request.

There are many ways to help besides code: file issues, reproduce bugs, and improve documentation.

## Talk first

Unless you are fixing a known bug, open a GitHub issue (or ask on [Discord](https://discord.gg/VU2ZqrPUay)) before a large change so the work fits the fork's direction.

All patches are reviewed, including patches from maintainers. At least one review is required. Authors are expected to keep the pull request green until it merges.

## Code style

* Go must match `gofmt -s`
* `go vet` must report nothing (`util/commit-validator/validate-govet`; CI runs it)
* `make test-scripts` (the `script/vagrant/test/*.sh` driver contracts and `script/test-*.sh`) must pass; CI runs it
* `make lint-scripts` (`shellcheck -S warning` over `script/**/*.sh`) must report nothing; CI runs it. It needs `shellcheck` on your machine (`brew install shellcheck`)
* Shell scripts should follow the [Google Shell Style Guide](https://google.github.io/styleguide/shell.xml)
* Commit subjects **always** use [Conventional Commits](https://www.conventionalcommits.org/): `<type>(<scope>): <summary>` (for example `feat(cli): …`, `fix(host): …`, `test(router): …`, `docs: …`)

## Commit sign-off

This fork does **not** use the Developer Certificate of Origin. Use plain `git commit` with a Conventional Commit subject; do not add `Signed-off-by` trailers (`git commit -s`).

## Pull request procedure

1. Branch from `main` (not a long-lived personal copy of `master`).
1. Rebase onto current `main`.
1. Run the tests you can (`make test-unit`; `script/vagrant-smoke.sh --item quick` if the change needs a cluster; `singleton`/`ha` before a release).
1. Run `gofmt -s` (or `make install-git-hooks` so pre-commit / pre-push run `validate-gofmt`).
1. Use a Conventional Commit subject on every commit (`<type>(<scope>): <summary>`); no DCO sign-off.
1. Include tests, or explain in the commit message why the change is hard to test.

Target the `main` branch of [randy-girard/flynn](https://github.com/randy-girard/flynn).

## Communication

Use [Discord](https://discord.gg/VU2ZqrPUay) or GitHub issues. The original Freenode `#flynn` channel and `contact@flynn.io` are not used by this fork.

## Conduct

Be kind. Harassment, insults, and exclusionary behavior are not tolerated. If you have a conduct concern, contact a maintainer privately on Discord or GitHub.

Conduct notes live in [`CONTRIBUTING.md`](../../CONTRIBUTING.md) at the repository root.
