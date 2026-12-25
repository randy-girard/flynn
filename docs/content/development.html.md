---
title: Development
layout: docs
toc_min_level: 2
---

# Development

This guide covers how this fork is built, tested, and released.

* Edit and build Flynn
* Run unit, integration, and Vagrant smoke tests
* Cut a GitHub release

## Development environment

The supported loop is an **Ubuntu 24.04** Vagrant VM named **builder**, plus
optional cluster VMs (`node1` … `nodeN`). The box is `bento/ubuntu-24.04`.
Install [Vagrant](https://www.vagrantup.com/) (≥ 1.9), [VirtualBox](https://www.virtualbox.org/),
and the `vagrant-disksize` plugin.

Do **not** run a bare `vagrant up`. That boots the builder and every cluster
node (heavy). See [Vagrant](installation/vagrant.md). For a laptop cluster that
can sit beside smoke, use `script/vagrant.sh` / `make vagrant-setup`
(`.vagrant-dev`, **dev-builder** at `192.168.57.10` compiles images;
**dev-node1** at `192.168.57.20` runs the live cluster). `make vagrant-reload`
(alias `restart`) reboots those VMs one at a time like a node failure: remaining
hosts recover jobs (cluster-monitor restarts a missing scheduler), then
`flynn-host` starts so the node rejoins. Before the next node it waits for
cluster status, every postgres peer, every service back at its formation count
(discoverd instances per active process), and tenant HTTP. A single-node
cluster is down until that VM is back. `make vagrant-monitor` prints a health
sample (Flynn components, dashboard, tenant apps, plugin resources) every 30s;
`make vagrant-chaos` stops random jobs, restarts `flynn-host`, and powers off
nodes, and fails if the cluster does not recover (see
[Vagrant](installation/vagrant.md)).
`make vagrant-stop` (alias `halt`) powers them off; `make vagrant-destroy`
(alias `teardown`) deletes the VMs without touching smoke or `./build-dev`.
Flynn artifacts from that loop land in `./build-dev` on the laptop; smoke
keeps `./build`. Implementation lives in `script/vagrant/`.
`make vagrant-update` builds on the builder, then runs `flynn-host update`
on the running cluster nodes. `make vagrant-plugin PLUGIN=dashboard` builds
the sibling `../flynn-plugin-dashboard` checkout and runs `plugin:install`,
or `plugin:update` when that plugin is already installed.

Clone this fork, then start only the smoke builder (not the laptop loop):

```
$ git clone https://github.com/randy-girard/flynn.git
$ cd flynn
$ vagrant up builder
$ vagrant ssh builder
```

Inside the VM:

```
$ cd /root/go/src/github.com/flynn/flynn
```

The host repo is synced there. `setup.sh` (first provision) installs Go **1.24**,
Docker, ZFS, `ipset`, PostgreSQL for Flynn unit tests, and MariaDB/MongoDB/Redis
so Vagrant smoke can install those engines as plugins. GitHub Actions unit tests
only start PostgreSQL.

You can also work on a native Ubuntu 24.04 machine with the same packages.
macOS is fine for editing and for **Docker-wrapped unit tests**; it cannot run
ZFS, `flynn-host`, or the Vagrant smoke cluster.

Optional plugins live in sibling repos next to this checkout (`../flynn-plugin-postgres`,
`../flynn-plugin-redis`,
`../flynn-plugin-dashboard`, `../flynn-plugin-discovery`, `../flynn-plugin-www`,
`../flynn-plugin-otel`, `../flynn-plugin-scheduler`, `../flynn-plugin-github`,
`../flynn-plugin-enterprise`, `../flynn-plugin-billing`, …). Install catalog
plugins on a cluster host with `flynn-host plugin:install` after bootstrap.
`billing` is private (hosted only): install from the sibling path, not
`plugin:install billing`. See [Plugins](plugins.md).

Go builds use vendored modules (`GOFLAGS=-mod=vendor`). Match `gofmt -s`.
GitHub Actions, `script/run-unit-tests`, and Vagrant smoke all run
`util/commit-validator/validate-gofmt` and fail if changed Go is not formatted.
GitHub Actions and `script/run-unit-tests` also run
`util/commit-validator/validate-govet`, which fails on any `go vet` finding in
discoverd, the edge packages (router, blobstore, gitreceive, logaggregator,
tarreceive, cli, slugbuilder), controller and pkg, and `make test-scripts` (see
[Smoke script regressions](#smoke-script-regressions)).

## Building

### Host binaries

For day-to-day Go work on the builder (or Linux):

```
$ make help
$ make
```

`make help` lists every public target and the `ITEM` / `VM` / `ARGS` variables.
A bare `make` still runs `script/build-flynn`. Binaries land in `build/bin`,
image manifests in `build/image`. `make clean` wipes them. `make release`
stamps a git-derived version. `flynn-test` / `flynn-test-file-server` are omitted unless you pass
`--test-binaries` or set `FLYNN_BUILD_TEST_BINARIES=1`.

### Cluster images

A full production platform build (squashfs layers for system apps and the CLI)
is `build.sh` on the builder. Layer squashfs is written on the VM’s local disk
(`/mnt` is a bind of a host temp dir); `build/log` and the release tarball
still land in the Vagrant share so you can inspect them from the laptop. It does **not** build cluster-test images
(`test`, `test-apps` including MinIO, `controller-examples`). Those are only
for the `test/` integration suite; add `./build.sh test` if you need them.
A previous `build/image/*.json` is not a reason to skip that image: layer IDs
are hashes of the current inputs, and an unchanged squashfs is reused from
`/var/lib/flynn/layer-cache`.
First time, or after Ubuntu/base-package changes:

```
$ ./build.sh --version vYYYYMMDD.N
```

That runs **base** (debootstrap + base squashfs) then **cluster**. If the base
layer already exists:

```
$ ./build.sh cluster
$ ./build.sh --version vYYYYMMDD.N cluster
```

Without `--version`, `build.sh` fetches tags from `origin` and picks the next
unused `vYYYYMMDD.N`. For a github.com SSH remote it checks GitHub's published
ed25519 host key (pinned in `script/lib/release.sh`) in a throwaway
known_hosts file. It never runs `ssh-keyscan` or edits `~/.ssh/known_hosts`.
If the SSH fetch fails (no GitHub key on the builder, or a host key mismatch)
it retries over https. If both fail it warns and uses local tags.

Phases, in order: `prep` → `binaries` → `start` → `toolchain` → `apps` → `stop`.
CI splits those across jobs; locally they must stay on the same machine so
`/var/lib/flynn/layer-cache` and `build/images.json` carry forward.

`script/build-flynn` is the host-binary step inside that pipeline. It is not a
substitute for `build.sh` when you need installable cluster images or a smoke
tarball.

### Incremental rebuilds

`./build.sh cluster` after a code change only redoes what that change touched,
at two levels:

- **Image layers.** Every layer ID is a hash of its declared inputs (the Go
  source files `go/build` resolves for that binary, `go.mod`, `go.sum`,
  `vendor/**`, scripts, copied files) plus the base image manifest. A layer
  whose ID already exists in `/var/lib/flynn/layer-cache` is reused without
  running a job (`<image> layer reuse (cached)` in `build/log/build-*.log`);
  the squashfs is length- and digest-checked first, so a corrupt blob is a
  miss. `build.sh prep` moves the layer cache aside across the
  `install-flynn --remove --clean` it runs, the same way it already preserved
  the base squashfs, so package-install layers (`host-packages`,
  `postgres-packages`, …) and the toolchain images survive between runs.
  Before this the cache was wiped by every `prep`, which is why a one-line fix
  used to cost a full ~10 minute rebuild.
- **Go compilation.** Layers that run `go build`, `cgo build`, `gobin` or
  `protoc` bind-mount a shared Go build cache from the builder's local disk
  (`/var/cache/flynn/go-build`) at `/root/.cache/go-build` and set `GOCACHE`
  to it. Go's cache is keyed by the content hash of each package's sources and
  the toolchain, so a change in `pkg/httpclient` recompiles that package and
  its dependents and links the binary; the rest of `vendor/` and the standard
  library come from the cache. Without this every image job compiled the whole
  dependency tree cold (1.5–4 min each) even when only one file changed.

Layer identity is unaffected by the Go cache: IDs are still derived from the
inputs alone, so a cache hit or miss never changes which image you get, only how
long a layer that has to be rebuilt takes. `root/.cache` is excluded from every
layer squashfs, so nothing from the cache ships in an image.

Knobs:

- `FLYNN_GO_BUILD_CACHE=/path` moves the Go cache; `FLYNN_NO_GO_BUILD_CACHE=1`
  compiles cold (useful when you suspect the cache). Go trims entries unused
  for five days; `sudo rm -rf /var/cache/flynn/go-build` resets it.
- `FLYNN_NO_LAYER_CACHE_KEEP=1` makes `prep` wipe the layer cache as it used
  to. After every `apps` phase `flynn-builder prune` evicts layers that the new
  `build/images.json` does not reference and that have not been used (mtime,
  refreshed on each cache hit) for `FLYNN_LAYER_CACHE_MAX_AGE` (default
  `168h`); `FLYNN_LAYER_CACHE_PRUNE=0` skips it, `flynn-builder prune
  --dry-run` shows what it would drop.
- `SKIP_BUILD=1` on `script/vagrant/suite.sh` reuses the existing
  tarball when nothing changed at all.
- Always go through `build.sh cluster` (or a phase list that starts with
  `prep`) after editing code. `build.sh apps` on its own trusts the previous
  `build/images.json` and skips an image whose recorded layers still exist,
  which with a persistent layer cache means a stale image; `prep` runs
  `make clean`, which removes that file.

What still runs every time: host binaries (`script/build-flynn`, incremental
via the builder's own `GOCACHE`), the local stack start/stop around the image
jobs, per-layer `mksquashfs`, and tarball packaging (`script/release --target
tarball`).

## Running a local cluster

The laptop Vagrant loop (`make vagrant-setup`) installs Flynn on **cluster
nodes** (`dev-node1` by default), not on the builder. That is
`install-flynn` + `flynn-host init --peer-ips` + `flynn-host bootstrap`,
the same path as smoke. The builder only starts Flynn so `flynn-builder`
can compile images.

On a single Linux machine (not the laptop Vagrant loop):

```
$ script/bootstrap-flynn
```

That stops any previous `flynn-host`, starts it again, and bootstraps Layer 1
on TEST-NET interfaces. `--size N` creates extra virtual interfaces on one
machine for a multi-node layout. See `script/bootstrap-flynn -h`.

The last bootstrap lines include `flynn cluster:add …`. On the laptop loop,
host daemon logs are `/var/log/flynn/flynn-host.log` on **dev-node1**, synced
to `./flynn-logs/dev-node1` on the laptop.

## Debugging

```
$ less /var/log/flynn/flynn-host.log
$ journalctl -u flynn-host
$ flynn-host ps
$ flynn-host ps -a
$ flynn-host log $JOBID
$ flynn-host log dashboard
$ flynn-host inspect $JOBID
$ flynn-host stop $JOBID
```

Stopping jobs while the scheduler is up will respawn formations. Stop the
scheduler first if you need a quiet cluster.

For help on Discord, collect logs:

```
$ flynn-host collect-debug-info
```

This writes an owner-only local archive with secrets redacted and prints its path. Read it before you share it. `--upload` sends it to a secret gist instead.

## Tests

There are several layers. CI on pushes and pull requests to `main` (and `develop`, while that
branch exists) runs **gofmt**, **go vet** (discoverd, edge packages, controller, pkg), **bats**, and the **Linux unit suite**. Integration tests and Vagrant
smoke are local (or a dedicated machine). They are the right gate for scheduler,
network, datastore, upgrade, and CLI behavior.

### gofmt

```
$ util/commit-validator/validate-gofmt
```

CI, `make test-unit` / `script/run-unit-tests`, and
`script/vagrant/suite.sh` all run this check. It compares against the
PR base in CI; locally it uses the first of `origin/develop`, `origin/main`,
or `origin/master` that exists (`util/commit-validator/.validate`), so you do
not fail on unrelated historical drift. `FLYNN_TEST_SKIP_CHECKS=1` skips bats only; gofmt and go vet still run.

Install the same check as **pre-commit** and **pre-push** hooks so unformatted
Go never leaves the clone:

```
$ make install-git-hooks
```

That copies `script/githooks/gofmt-check` into `.git/hooks/` (no `git config`
changes). Git does not enable committed hooks automatically; run the installer
once per clone.

### go vet

```
$ util/commit-validator/validate-govet
```

CI and `make test-unit` / `script/run-unit-tests` run `go vet` over
`./discoverd/...`, `./router/...`, `./blobstore/...`, `./gitreceive/...`, `./logaggregator/...`, `./tarreceive/...`, `./cli/...`, `./slugbuilder/...`, `./controller/...` and `./pkg/...` and fail on any finding. Pass package patterns to vet other packages
(`util/commit-validator/validate-govet ./host/...`). Copy a
`discoverd.Instance` with `Copy()` or `Clone()`, not `*inst`: it holds a
`sync.Once`, and vet's copylocks check rejects the plain copy. The same goes
for `ct.ImageManifest` (call `RawManifest` on a pointer), scheduler `Host`
(copy its exported fields) and `tls.Config` (use `Clone()`).

### bats (shell)

```
$ bats script/test
```

Covers installer/git/curl/release helper scripts and `make help`. CI installs
`bats` and runs this before `go test`.

### Unit tests (Go)

```
$ make test-unit
```

`script/run-unit-tests` chooses the runner:

| Host | What runs |
| --- | --- |
| Linux (builder, CI) | Native `make test-unit-root-native`: all packages with `-race`, then `sudo go test ./host/volume/...` (ZFS) |
| macOS / Windows | Docker image `flynn-unit-tests:24.04` with the Linux appliance deps |

Force Docker on Linux with `FLYNN_TEST_DOCKER=1`. Skip ZFS volume tests with
`FLYNN_SKIP_VOLUME_TESTS=1`. Extra `go test` flags: `FLYNN_GO_TEST_FLAGS`.

Unit tests write Go coverage under **`coverage/`** (gitignored): `coverage.out`,
an overview at `coverage/index.html` grouped by package area, and one HTML
page per source file under `coverage/files/`. Open `coverage/index.html` in a
browser. Set `FLYNN_SKIP_COVERAGE=1` to skip the report.

On the builder, MariaDB/MongoDB/Redis stay installed for plugin smoke, not for
Flynn `go test`. Package-level:

```
$ go test -mod=vendor ./router
$ go test -mod=vendor ./controller/...
```

Do not use Docker Desktop as the Linux ZFS gate. Nested Docker cannot load ZFS;
the builder VM (or CI’s Ubuntu runner) can.

`make test` is `test-unit` plus `test-integration`. Skip the second with
`SKIP_INTEGRATION_TESTS=1`.

`pkg/txcheck` is a source check that runs with the unit tests. It reads every
Go file outside `vendor`, `testdata`, `node_modules`, dot directories and
test files, and fails when it finds a function that opens a database
transaction with `Begin()` and has a way out (return, `break`, `continue`,
end of block) with no `Commit` or `Rollback` before it. A leaked transaction
holds a pool connection until the process exits. Add `defer tx.Rollback()`
after the `Begin` error check. A return that hands the open transaction to
something else that closes it (a stream that rolls back in `Close`) carries a
`// txcheck:handoff <who closes it>` comment on the same line or just above.

It is a syntax check, not a proof. It reports code it cannot follow, such as
a rollback done inside a helper or under a condition, or a `Begin` written in
another form than `tx, err := x.Begin()`; a deferred rollback settles the
first two. It does not see a transaction opened by a method or by a function
of another package that returns it. The package comment has the full list.

### Smoke script regressions

These are fast host checks. They do **not** boot VMs. They assert that
`script/vagrant/suite.sh` still contains the behaviors we care about
(datastores, overlay isolation, dockerbuilder, membership, image-slim, …):

```
$ bash script/vagrant/test/cli-functions.sh
# all of them (lists every failing script):
$ make test-vagrant
# plus script/test-apt-retry.sh and script/test-release-notes.sh:
$ make test-scripts
```

GitHub Actions, `script/run-unit-tests` and the unit-test container run
`make test-scripts`. The Vagrant smoke driver runs every
`script/vagrant/test/*.sh` before it starts VirtualBox.

Some checks read the plugin checkouts next to this repo
(`../flynn-plugin-mongodb`, `../flynn-plugin-clickhouse`, …). When a sibling
is not checked out, as in CI (the plugin repos are private) and in the macOS
Docker unit-test run (only this repo is mounted), those checks print
`skip … not checked out` and the rest still run. Run `make test-scripts`
natively in the workspace to cover them.

These scripts use `set -o pipefail`, so do not pipe a file reader (`awk`,
`sed`, `grep`, `cat`, `tar`) into `grep -q`: `grep -q` exits on the first
match, the writer gets SIGPIPE (exit 141) and the pipeline fails. The CI
runner's `mawk` hits this most runs. Use a here-string instead,
`grep -q pattern <<<"$(awk '…' file)"`; `script/test/unit-workflow.bats`
rejects the piped form.

### Integration tests

Full-stack Go tests live in `test/` (not `tests/`). They need a cluster.

```
$ script/run-integration-tests
```

That builds Flynn (including `flynn-test` host binaries), bootstraps a cluster
(`script/bootstrap-flynn`), and runs `bin/flynn-test`. Bootstrap creates the
first administrator as `admin@<domain>` with password `flynn-dev` unless
`FLYNN_ADMIN_EMAIL` and `FLYNN_ADMIN_PASSWORD` are set. The test job logs in
as that administrator and receives `CONTROLLER_KEY` from the running controller
job. When `test/apps` is newer than `build/image/test-apps.json`, the runner
builds the cluster-test images before the suite. Filter:

```
$ script/run-integration-tests -f 'RouterSuite\\.TestAdditionalHttpPorts'
$ script/run-single-integration-test.sh …
```

`--size` / `-n` boots more than one nested host. This path expects Linux with
nested containers/KVM and is much slower than `make test-unit`. Details:
[test/README.md](../../test/README.md).

### Vagrant smoke

This is the cluster acceptance suite used for upgrades, datastores, Docker
deploys, overlay isolation, and node join/drain, and it is the gate before every
release: it needs real VMs, so it cannot run in GitHub Actions. Run it from the
**repo root on the laptop** (it drives Vagrant).

For most day-to-day changes, use the **quick** matrix row (about half the time
of a full 1-node upgrade smoke): one node, git-push + docker-push, no tenant
database on the platform Postgres appliance, no plugin install, no custom
buildpack, no CLI/volume sweep, no upgrade, no backup. The default
(`script/vagrant-smoke.sh` with no `--item`) is core Flynn only: `singleton`
then `ha` — install, git/docker deploys, CLI, volumes, two `--force` updates,
and backup/restore. Plugin e2e lives in each plugin repo (`--item datastores`,
`pipeline`, `minio`, `discovery`).

```
$ script/vagrant-smoke.sh --item quick
```

Configurations live in a matrix document, not a pile of environment variables:

- `smoke-matrix.example.yaml` — committed catalog of layouts (quick, singleton, HA,
  add-node, remove-node, discovery, install-only, minio, pipeline, datastores)
- `smoke-matrix.yaml` — gitignored local copy; used when present
  (`cp smoke-matrix.example.yaml smoke-matrix.yaml`)

```
$ script/vagrant-smoke.sh --list
$ script/vagrant-smoke.sh --item quick
$ script/vagrant-smoke.sh --item singleton
$ script/vagrant-smoke.sh --item ha,add-node
$ script/vagrant-smoke.sh --item pipeline
$ script/vagrant-smoke.sh --item datastores
$ SKIP_BUILD=1 script/vagrant-smoke.sh --item install-only
$ script/vagrant-smoke.sh stop           # halt builder + nodeN (disks stay)
$ script/vagrant-smoke.sh destroy        # delete those VMs (alias: teardown)
$ make vagrant-smoke                     # same as --item quick
$ make vagrant-smoke-stop
$ make vagrant-smoke-destroy
```

`script/vagrant-smoke.sh` is a thin entrypoint over
`script/vagrant/suite.sh`, which still holds the suite (the
name predates the test covering far more than upgrades); options, environment
variables, the matrix files, and the `script/vagrant/test/*.sh` contract
tests are the same for both. Subcommands `status`, `ssh`, `up`, `reload`,
`stop`, and `destroy` (and their aliases) go to `script/vagrant/smoke-env.sh`
and only touch `.vagrant`. Shared lifecycle helpers live in `script/vagrant/lib/`.
After a fix, the rebuild on the builder is incremental (see
[Incremental rebuilds](#incremental-rebuilds)).

Default flow:

1. **Host gate** — all `script/vagrant/test/*.sh`, then a set of
   Darwin-safe `go test` packages (`./cli/`, `./pkg/netpolicy/`, sirenia,
   updater, …) plus `test/apps/upgrade-smoke`. Failures stop before VMs.
2. **Builder gate** — `vagrant up builder`, then the full native Linux unit
   suite via `script/run-unit-tests` on the VM (Redis, Postgres, MariaDB,
   MongoDB, ZFS). Failures stop before cluster nodes.
3. **Build** — cluster images on the builder, tarball in `build/release/`, then
   plugin images if the selected items need them. The builder is **halted**
   after compile (`vagrant halt builder`) so cluster tests do not hold ~30GB
   RAM. Disk and the image layer cache stay. A later compile step starts it
   again (`KEEP_VMS=1` leaves it running; `KEEP_BUILDER=0` destroys it at the
   end).
4. **Matrix items** — enabled rows in the matrix (example default: `singleton`
   then `ha`, i.e. 1-node then 3-node HA). Size `2` is invalid. Named
   topologies: `add` (join `node4` then upgrade), `remove` (drain `node3`
   while HTTP keeps working), and `discovery` (singleton, install the
   discovery plugin, join `node2`+`node3` via the in-cluster discovery API,
   wait for platform postgres to promote to HA, then deploy). Enable
   those in your local `smoke-matrix.yaml` or pass `--item add-node`. After
   upgrades, every topology including `discovery` takes a cluster backup and
   restores with `--from-backup`.
5. On each topology: install the tarball with `--peer-ips` (or `--discovery`
   on extra nodes in the `discovery` topology), bootstrap with `/etc/hosts` for `CLUSTER_DOMAIN`,
   deploy
   `test/apps/upgrade-smoke`, `git push`
   `test/apps/upgrade-smoke-docker` on the **container** stack, `flynn
   docker:push` a pre-built image of the same Dockerfile, probe HTTP,
   exercise `flynn` / `flynn-host`, create a persistent volume, write a
   file, read it after a job restart, and delete the volume, then `flynn-host update --all-nodes
   --tarball --force` twice and re-verify. After that, `flynn-host backup`,
   wipe Flynn (`install --clean`), `flynn-host bootstrap --from-backup`, and
   re-verify the slug/Dockerfile git-push/docker-push apps plus platform postgres.
   Plugin install (`PLUGIN_SMOKE_APPS`) is opt-in via `--item datastores`,
   `pipeline`, `minio`, or `discovery`. When those items run, installed
   plugins restore with postgres (`plugins.json` is the inventory; do not
   `plugin:install` again). Redis, Kafka, ClickHouse, and tenant Postgres
   instance volumes are not in the cluster backup; those engines must come
   back empty. `pg_dumpall` is the platform appliance only.

Logs: `./flynn-logs/{builder,node*}`. Cleared at start unless `KEEP_LOGS=1`.

Useful flags and environment (matrix fields win unless the variable is already
set in the environment):

| Variable / flag | Meaning |
| --- | --- |
| `--item quick` | Contributor smoke: 1-node boot + git-push + docker-push. No tenant database on the platform Postgres appliance |
| `--item minio` | 1-node S3-compatible blobstore (MinIO sidecar) + mysql plugin backup/restore. Extra RAM; disabled in the example matrix. |
| `--item pipeline` | 1-node pipeline create/add/promote into an undeployed production app. Disabled in the example matrix. |
| `--item datastores` | 1-node then 3-node: install every datastore plugin, `resource:add`, seed, follow, teardown (no upgrade/backup/docker). Disabled in the example matrix. |
| `--item singleton` | Run one matrix row (even if `enabled: false`) |
| `--list` | Print matrix items and exit |
| `--matrix PATH` / `SMOKE_MATRIX` | Use a different matrix file |
| `SMOKE_TOPOLOGIES=1,3,5,add,remove,discovery` | Env-driven layouts (skips matrix items unless `--item` is set) |
| `SKIP_UNIT_TESTS=1` | Skip host + builder unit gates |
| `SKIP_BUILD=1` | Reuse `build/release/flynn-${BUILD_VERSION}.tar.gz` |
| `SKIP_UPGRADE=1` | Install and verify only |
| `SKIP_BACKUP=1` | Skip cluster backup + `--from-backup` restore |
| `SKIP_CLI=1` | Skip live CLI probes |
| `SKIP_BUILDPACK=1` | Skip the custom `.buildpacks` git-push app |
| `SMOKE_DATASTORES` | Space-separated providers to attach (default: all six) |
| `SMOKE_BLOBSTORE_BACKEND=minio` | Point blobstore at a MinIO sidecar on node1 (`--item minio`) |
| `KEEP_VMS=1` / `KEEP_VMS_ON_FAIL=1` | Leave VMs up |
| `KEEP_BUILDER=1` (default) | Keep the builder disk after smoke; halt it after compile. `KEEP_BUILDER=0` destroys it |
| `SMOKE_DETAIL=1` | Stream command output |
| `RESUME_AT=bootstrap` or `upgrade` | Continue a partial run (`--item` required if the matrix has several rows) |
| `PLUGIN_SMOKE_APPS` | Plugins to install after bootstrap (default: redis mysql mongodb kafka clickhouse dashboard www discovery otel scheduler pipeline blueprint). Tenant `postgres` is a catalog plugin; it is not in that suite.sh default. |
| `VAGRANT_MEMORY` / `BUILDER_MEMORY` | VM RAM (MB) |

The smoke header in `script/vagrant/suite.sh` lists the rest.

## CI

* **[Unit tests](https://github.com/randy-girard/flynn/actions/workflows/unit-tests.yml)**
  — `push` and `pull_request` to `develop` and `main`, on `ubuntu-24.04`.
  Builds host binaries, `validate-gofmt`, `validate-govet`, `bats script/test`,
  `make test-scripts`, `make test-unit-root-native`. The workflow token is `contents: read` and the
  unit job checks out with `persist-credentials: false`, so test code cannot
  push to the repo. Only the `coverage-badge` job, which runs after a green
  push to `develop` or `main`, gets `contents: write` to commit the badge.
* **[Build and Release](https://github.com/randy-girard/flynn/actions/workflows/release.yml)**
  — manual `workflow_dispatch` only. Its first job calls the Unit tests
  workflow on the dispatched commit; nothing builds unless that passes. Only
  one release runs at a time (concurrency group `flynn-release`, never
  cancelled; GitHub keeps one queued run, so a further dispatch replaces the
  queued one). The workflow token is `contents: read` and the build jobs check
  out with `persist-credentials: false`, so buildpack and image code run as
  root cannot push or start workflows. Only the `publish` job gets
  `contents: write` and `actions: write`. Inputs and event fields reach shell
  steps through `env:`, never pasted into the script, and a **version** that
  is not `vYYYYMMDD.N` fails before the first build step. Builds base + production
  cluster images in phases and publishes GitHub Release assets. Version tags look like
  `vYYYYMMDD.N` (UTC date, then `.0`, `.1`, … for that day). Leave **version**
  empty to pick the next unused tag; fill it in only to override. Omits `test`,
  `test-apps`, and `controller-examples`. Release files are uploaded one at a
  time onto a draft (with retries) so the job logs progress and can resume
  after a cancelled run; the release is published only after every asset is
  present unless you asked for a draft. **draft** is off by default.
  After a non-draft GitHub Release is published, CI posts `@everyone` plus the
  change notes and release URL to the Flynn Discord channel. Set the Flynn-repo
  **secret** `DISCORD_RELEASE_CHANNEL_WEBHOOK_URL` (or `DISCORD_FLYNN_RELEASE_CHANNEL_WEBHOOK_URL`)
  to that webhook. Do not copy the plugin `release-plugins` webhook onto Flynn:
  a repo **variable** of the same name used to override the Flynn secret.
  Plugin repos keep their own `DISCORD_RELEASE_CHANNEL_WEBHOOK_URL` variable.
  Assets are not listed in that message. The publish job fails if Discord does
  not return HTTP 200/204 after retries.
  Packaging copies only squashfs layers listed in `images.json` and **fails**
  if any listed layer is missing from `/var/lib/flynn/layer-cache` (so a
  metadata-only builder cache hit cannot ship a GitHub Release that 404s on
  `flynn-host update`).
  **dispatch_plugins** is on by default so plugin builds are queued after the
  Flynn release exists (`GITHUB_TOKEN` cannot start other workflows from
  `release` events). Uncheck it to skip fan-out.
* **[Dispatch plugin releases](https://github.com/randy-girard/flynn/actions/workflows/plugin-releases.yml)**
  — runs from Build and Release when **dispatch_plugins** is on, when a
  Flynn GitHub Release is **published** from the GitHub UI, or via its own
  `workflow_dispatch`. It refuses a tag or **version** that is not
  `vYYYYMMDD.N`. It queues each plugin repo’s `Build and Release`
  workflow with plugin version `{Flynn tag}.0` and `flynn_version` set to the
  Flynn tag so ubuntu-noble matches Flynn. Plugin-only rebuilds use
  `vYYYYMMDD.N.P` (last number increments) without a new Flynn release.
  Plugin jobs publish only the overlay delta; hosts fetch Flynn ubuntu-noble
  from the Flynn GitHub Release (`flynn.plugin.base`). A published plugin
  release is skipped on re-dispatch; drafts and failed uploads are retried.
  Plugin names for CI dispatch are not hardcoded: set Actions variable
  `PLUGIN_RELEASE_REPOS` (`owner/repo` per line) and secret
  `PLUGIN_RELEASE_TOKEN` (Actions: write + Contents: read on those repos).
  Flynn posts to its own Discord channel (repo secret
  `DISCORD_RELEASE_CHANNEL_WEBHOOK_URL` or `DISCORD_FLYNN_RELEASE_CHANNEL_WEBHOOK_URL`).
  Each plugin repo posts to the plugins channel via its own
  `DISCORD_RELEASE_CHANNEL_WEBHOOK_URL` variable. Drafts skip the post and
  assets are omitted. The publish step fails if Discord does not acknowledge
  the post.
  `flynn-host plugin:install` short names come from
  `pkg/plugin/official-plugins.json`. Empty variable skips dispatch.

## Pull requests

Target **`main`**. Use Conventional Commit subjects and plain `git commit` (no
DCO sign-off). Include tests, or explain why not.

* Pure Go / CLI: `make test-unit` (and gofmt) is the minimum
* Scripts under `script/`: bats and/or the matching `script/test-*.sh`
* Cluster, overlay, datastores, dockerbuilder, upgrades, membership, backup/restore: run
  `script/vagrant/suite.sh` (narrow with `--item` or `SMOKE_TOPOLOGIES` if needed)

See [Contributing](contributing.md).

## Releasing

Build images on the builder (or via the release workflow), then package:

```
$ ./build.sh --version vYYYYMMDD.N cluster
$ ./script/release --version vYYYYMMDD.N --target tarball
$ ./script/release --version vYYYYMMDD.N --target github
```

Cluster-test images are not in that pipeline. Build them only when running `test/`:

```
$ ./build.sh --version vYYYYMMDD.N test
```

`script/release` defaults to a local tarball. GitHub needs `gh` authenticated
against `randy-girard/flynn`. Prefer the Actions workflow for production
assets; it already splits toolchain vs app image builds.

Release notes list **only the commits between the previous `v*` tag and this
one**, by CalVer order, not `git log` on the current branch. Topic-branch
commits that are not in that tag range stay out of the GitHub release body.

Install a built release with
[manual installation](installation/manual.md) or:

```
$ curl -fsSL https://github.com/randy-girard/flynn/releases/latest/download/install-flynn | sudo bash
```
