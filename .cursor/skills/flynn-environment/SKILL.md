---
name: flynn-environment
description: >-
  Operate the FlynnWorkspace checkouts: dev cluster versus smoke, macOS unit
  tests, plugin e2e, the flynn CLI, and GitHub Actions. Use when working in
  flynn or any flynn-plugin-* repo, booting Vagrant, running make test-unit,
  vagrant-smoke, chaos, cluster/run.sh, building the CLI, pushing main, or
  watching Actions.
---

# Flynn environment

The workspace is a folder of separate git repos, not one repo. Read the current repo's `AGENTS.md` for product rules. Use this skill for how to run things.

A behavior change or bug fix starts with a test that fails for the missing behavior. Run that failure, then change the code, then rerun until the repo's unit tests are green.

Command details and the project-board ids are in [reference.md](reference.md).

## Pick the right check

| Question | Command | Where |
| --- | --- | --- |
| Go unit tests on a Mac | `script -q /tmp/flynn-unit-script.log script/run-unit-tests` | `flynn/` |
| Plugin unit tests | `./script/run-unit-tests` | that plugin |
| Vagrant script contracts, no VMs | `make test-scripts` (CI runs it; `make test-vagrant` for the driver ones only) | `flynn/` |
| shellcheck over `script/**/*.sh` | `make lint-scripts` (CI runs it) | `flynn/` |
| Boot or update the laptop cluster | `script/vagrant.sh` | `flynn/` |
| Acceptance smoke | `script/vagrant-smoke.sh --item quick` | `flynn/` |
| Fault injection on the laptop cluster | `script/vagrant.sh --yes chaos` | `flynn/` |
| Plugin CLI against the live cluster | `FLYNN=/tmp/flynn-cli cluster/run.sh --cli-only` | that plugin |
| GitHub Actions | `gh run list` then `gh run watch <id> --exit-status` | that repo |

`make test-integration` boots a nested cluster and needs Linux, ZFS, and `/dev/kvm`. On macOS, smoke is the stand-in. Do not start it.

The laptop `dev-builder` (VirtualBox on Apple Silicon) has ZFS (`flynn-default`) and does not have `/dev/kvm`. `VBoxManage modifyvm --nested-hw-virt on` does not create that device. `script/run-integration-tests` on that VM still tries to boot nested hosts, and each one dies with `timed out waiting for hosts to start` after 15 minutes. Do not run that suite there. Suites that never call `bootCluster` can run with `-f` against the builder's own cluster. GitHub Actions on Ubuntu runs the ZFS unit tests.

## Two Vagrant worlds

Dev and smoke are separate on purpose. A bare `vagrant up` in `flynn/` boots smoke.

| | Dev (laptop loop) | Smoke |
| --- | --- | --- |
| Entry | `script/vagrant.sh` | `script/vagrant-smoke.sh` |
| State | `.vagrant-dev` | `.vagrant` |
| Subnet | `192.168.57.0/24` | `192.168.56.0/24` |
| Build dir | `./build-dev` | `./build` |
| Domain | `1.localflynn.com` | `upgrade-smoke.localflynn.com` |
| Live node | `dev-node1` at `192.168.57.20` | smoke `node1` |

Default builder RAM is 30000 MB and each node is 6144 MB. The subnets can both be up. Do not start the smoke builder while the dev builder and the dev nodes are running.

Dev update rebuilds on `dev-builder`, halts it, then `flynn-host update` on the running nodes. It does not redeploy plugins. Use `script/vagrant.sh plugin <name>` for a sibling `../flynn-plugin-<name>` checkout.

`build.sh` fetches tags with `flynn_fetch_release_tags` (`script/lib/release.sh`). A github.com SSH remote is checked against GitHub's pinned ed25519 host key in batch mode, then falls back to https, so it cannot sit on a host key prompt. Do not add `ssh-keyscan github.com` output to `known_hosts` on the builder: that trusts whatever key answers first.

## macOS unit tests

`script/run-unit-tests` always passes `docker -t`. From an agent shell with no tty, wrap it:

```bash
script -q /tmp/flynn-unit-script.log script/run-unit-tests
```

Docker Desktop skips ZFS volume tests. GitHub Actions on Ubuntu runs them. Plugin `./script/run-unit-tests` uses that plugin's own dev image and the same Linux-versus-Docker split.

## CLI and plugin e2e

Build a CLI without sudo:

```bash
cd flynn && go build -mod=vendor -o /tmp/flynn-cli ./cli
```

`script/vagrant.sh cli` installs to `/usr/local/bin/flynn` and needs a password. Leave the installed binary in place when sudo is unavailable. Git still calls `/usr/local/bin/flynn git-credentials`.

Point plugin e2e at the binary you built: `FLYNN=/tmp/flynn-cli cluster/run.sh --cli-only`. Web Playwright needs the live dashboard password. `flynn-dev` is not that password, and the dashboard app env does not store it. A 401 on `POST /api/session` is a missing password, not a failed CLI test.

Plugin API tasks (`/bin/flynn-*-api task ...`) run on the user app. For a plugin with `cli.job_token` (every datastore plugin; scheduler, autoscale, github and pipeline for their app commands, NEW-89) the controller mints a per-job token that records the starter's permissions on the app and proxies the task's calls (NEW-44); an API task never gets the plugin release's env. For a plugin without it the CLI copies `CONTROLLER_KEY` from the plugin app's release into that task env only. Account commands (`pipeline:list`) still run on the plugin app and need an admin. An `owned` action (`<plugin>:maintenance`) runs on the user app too, in the plugin app's current release, with the job token or only that key; `flynn-host <plugin>:...` gives a `/bin/flynn-*-api` job on the plugin app the same key (`plugin.APIAuthEnv`). Do not put the cluster controller key on an isolated database release. `flynn run` on a datastore app (`postgres-plugin`, `mysql-plugin`, and the other `*-plugin` datastore apps) stays refused. A client tool or script that runs in the resource's own image (not an API task) can set `min_image_version` against the manifest's `image_version` (NEW-54, stamped on the image artifact as `flynn.plugin.image_version` at install): the controller answers 412 for an older or unversioned resource image and the CLI says to run `<plugin>:maintenance`. Bump `image_version` only with an image change.

## Git and Actions

Each checkout has its own `origin`. Push with `git push`. Never force-push.

A rejected push is usually `ci: update coverage badge [skip ci]` landing on `main` after the previous green run. `git pull --rebase origin main`, then push again. After a green run, `git pull --ff-only` so the new badge commit is local.

Wait for the whole workflow, including the coverage-badge job. `gh run watch <id> --exit-status` from that repo.

These checkouts are not GitHub remotes. Do not push them to `github.com`:

- `flynn-resource-demo` — remote `flynn` is the cluster git. Branch `test` has no upstream.
- `flynn-cursor-agent-test` — remote `flynn` is `git.flynn.linode.randygirard.com`.

Commit shape is in that repo's `AGENTS.md`. One concern per commit. Stage whole files. If a user rule names a different subject style, follow the user rule for the subject and still split concerns.

Plans and reviews go in `FlynnWorkspace/.plans/`, which is not a git repo. Worktrees go in `FlynnWorkspace/.worktrees/`.
