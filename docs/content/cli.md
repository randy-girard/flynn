---
title: Command Line Interface
layout: docs
toc_min_level: 2
---

# Command Line Interface

The `flynn` CLI is the client for the [controller](architecture.html.md#controller). It deploys and manages applications, routes, and datastores.

Host-level commands (`bootstrap`, `acme`, rolling update, plugin install, …) are on `flynn-host`, which runs on cluster nodes. This page covers the user CLI, with a shorter [`flynn-host` table](#flynn-host) at the end.

This page is a **curated** reference grouped by task, not a generated dump. Every canonical user-facing `flynn` and `flynn-host` command is listed at least once below; flags, defaults, and the full text for each command come from `flynn help <command>` / `flynn-host help <command>`. Nested verbs are written in the canonical `noun:verb` form (`env:get`, `plugin:install`, `volume:gc`). The space form (`flynn env get`) and the older hyphen spellings of nested nouns (`plugin:credentials-set`, `plugin:credentials-show`, `plugin:credentials-unset`, `firewall:peer-add`, `firewall:peer-remove`) are compatibility aliases: they run the same command and print `… is now …` on stderr, and they are not listed separately here. The canonical form prints nothing.

## Installation

Pre-built binaries are published on [GitHub Releases](https://github.com/randy-girard/flynn/releases) for 64-bit Linux, macOS, and Windows (amd64 and arm64 where listed). 32-bit x86 is not supported.

```text
curl -fsSL https://github.com/randy-girard/flynn/releases/latest/download/install-flynn-cli | sudo bash
```

Options:

```text
# specific version (Flynn tags are vYYYYMMDD.N)
curl -fsSL https://github.com/randy-girard/flynn/releases/latest/download/install-flynn-cli | sudo bash -s -- --version v20260919.0

# install into a user-writable directory (no sudo)
curl -fsSL https://github.com/randy-girard/flynn/releases/latest/download/install-flynn-cli | bash -s -- --dir ~/bin
```

Environment variables: `FLYNN_VERSION`, `FLYNN_GITHUB_REPO` (default `randy-girard/flynn`), `FLYNN_INSTALL_DIR` (default `/usr/local/bin`).

`flynn install` (the old cluster installer) is deprecated. Install hosts with the [manual installation](installation/manual.md) script.

## Updating the CLI

`flynn update` downloads the latest published CLI from [GitHub Releases](https://github.com/randy-girard/flynn/releases), verifies `checksums.sha512`, and replaces the running binary.

```text
flynn update
flynn update --check
flynn update --check --force
flynn update --version v20260919.0
```

`flynn update --check` (and the one-line “newer Flynn is available” note on other commands) looks up the latest GitHub release and caches the result in `~/.flynn/update-check-cache.json` for **1 hour**. The cache key is repository + current version + channel (`stable` by default; `prerelease` if `FLYNN_UPDATE_CHANNEL=prerelease` or the running tag looks like an rc/beta/alpha). A fresh cache does not contact GitHub.

Override the lifetime with `FLYNN_UPDATE_CHECK_TTL` (Go duration such as `30m`, integer seconds, or `0` to always refresh). `flynn update --check --force` also bypasses a fresh cache. `FLYNN_UPDATE_CHECK_CACHE` overrides the file path. Lookup failures never abort CLI startup; the notify-on-help line is skipped instead.

If the CLI is installed in a directory you cannot write (often `/usr/local/bin`), run `sudo flynn update`. Private or rate-limited GitHub access can use `FLYNN_GITHUB_TOKEN` or `GITHUB_TOKEN`. Override the repo with `FLYNN_GITHUB_REPO`.

This updates the user CLI only. Cluster hosts still use `flynn-host update` (including `flynn-host update --check` and `--check --force`), which share the same cache file, TTL, and environment variables.

## Adding a cluster

After bootstrap, `flynn-host cli-add-command` prints a `flynn cluster:add` line (TLS pin, no cluster key) and a `flynn login` reminder. You can also generate it on a host:

```text
sudo flynn-host cli-add-command
```

Then:

```text
flynn cluster:add [-f] [-d] [--git-url <url>] [--dashboard-url <url>] [-p <tlspin>] [--token <token>] [--email <email>] [--password <password>] <name> <domain>
flynn login [--email <email>] [--password <password>]
```

`cluster:add` stores the domain, TLS pin, and URLs in `~/.flynnrc`. It does not store the controller cluster key. `--token` stores a personal access token for CI. `--email` / `--password` log in as part of add. Context (`flynn context:use <handle>`) is a remembered default owner for `apps:create` and collaborator commands. It is not an access check.

The TLS pin is stored in `~/.flynnrc` so the CLI can reject man-in-the-middle certificates. `cluster:add` also writes the Flynn CA to `~/.flynn/ca-certs/<name>.pem` and points git at it (`sslCAInfo`), so `git push` and the CLI do not need `--insecure`. Print the CA with `flynn cluster:ca`. After system-route Let's Encrypt, `flynn cluster:refresh --clear` uses public Web PKI. `flynn login` authenticates against `https://auth.<domain>` (password grant, or `--oauth` for browser OAuth). After browser login the cluster redirects to `http://127.0.0.1:8085/` (the CLI callback); the cluster only redirects codes to a loopback address or the out-of-band page, and a browser that is already logged in asks you to press Continue first. On a local cluster, `/etc/hosts` has no wildcards: if `controller.<domain>` works but `auth.<domain>` does not, add `auth.<domain>` with the same IP. Tokens are stored per cluster name in `~/.flynn/tokens/<cluster>/flynn-cli.json`. Login checks the new token with `GET /whoami`, which any user may call, so a non-admin tenant can log in (`GET /.well-known/status` is cluster-admin only). Commands that talk to the cluster require a login.

List and switch clusters with `flynn cluster` and `flynn cluster:default <name>`; drop one with `flynn cluster:remove <name>`. Use `-c <cluster>` or `FLYNN_CLUSTER` to target a non-default cluster. After `flynn-host migrate-domain`, run `flynn cluster:refresh` on each laptop. Pin updates print the new fingerprint and require confirmation; pass `--yes` for scripts. If the controller presents a publicly signed certificate (Let’s Encrypt), refresh verifies it with system CAs before pinning. `--clear` drops the pin so the CLI uses normal TLS verification. If the stored pin is missing or stale and the OS rejects the controller certificate — macOS rejects the long-lived Flynn bootstrap cert as “certificate is not standards compliant” — `cluster:refresh` updates the pin first and retries; when it cannot (declined prompt, or a script without `--yes`), the error prints the exact `flynn cluster:add -f -p …` command to re-pin by hand.

## Usage

```text
flynn [-a <app>] [-r <remote>] [-c <cluster>] [<command>] [<args>...]
```

Global options go **before** the command. After the command they belong to that command (`flynn ps -a` lists all jobs, `flynn scale -r <release>` is a release, `flynn log -r` is raw output).

| Option | Meaning |
| --- | --- |
| `-a <app>` | App name for this invocation |
| `-r <remote>` | Git remote in the current repo; app and cluster come from that remote's URL |
| `-c <cluster>` | Cluster in `~/.flynnrc` |

Precedence (highest first): `-a`, `-r`, `FLYNN_APP`, `FLYNN_REMOTE`, `git config flynn.remote`, the single Flynn remote in the working repo. Flags beat environment, and for each pair the app name beats the remote. If `-a` and `-r` disagree (or `FLYNN_APP` and `FLYNN_REMOTE` disagree), the command fails. `-r` supplies the cluster when `-c` is not given. App-scoped plugin commands (`pg:psql`, `redis`, `scheduler`, …) honour the same overrides. Account-scoped commands (`pipeline`, `enterprise org`, …) reject `-a` / `-r`. Cluster-wide plugin commands (`billing`, `enterprise license`, …) live on `flynn-host`.

Run `flynn` or `flynn --help` for parent commands (including installed plugins under **Plugins:**). `flynn help env` or `flynn env --help` lists that command and its subcommands. Every command also accepts `:help` as `--help` (`flynn env:help`) and `:list` as the bare command (`flynn env:list` is `flynn env`). The same shape applies to plugins: `flynn help redis` / `flynn redis --help` / `flynn redis:help` lists `dump`, `cli`, and `restore`; `flynn redis` and `flynn redis:list` list that app's redis resources. `flynn plugin` / `flynn plugin:list` shows what the current cluster credential can see.

### Apps and deploys

| Command | Purpose |
| --- | --- |
| `apps` / `apps:create` / `apps:destroy` / `apps:info` | App lifecycle (`create`, `delete`, `info` are aliases). `apps:create --region` creates the app on that linked cluster as the logged-in user. It does not label an app on this controller. With no `~/.flynnrc` entry and login for that domain, run `flynn cluster:add` and `flynn login`. `apps:create` and `git push` print the app's HTTP URLs. `apps:info` lists those URLs, an in-progress **Deploy** line (`running` / `pending`) while the deployer is still rolling out that app, and a **Delete** line when a delete failed and is being retried ([Apps — Deleting](apps.md#deleting)). `flynn apps` lists apps the current credential may see: a user token only owned/collaborator apps; the cluster key (cluster-admin) keeps installed plugins and omits platform and system apps unless you pass `--all`. The CLI walks `count` / `before` / `before_id` pages. The same list is used for hosted and self-hosted clusters. Dashboard grants cannot list apps (`403`). Dashboard paths, system apps, plugins, planned plugins, and public-site hosts (`blog`, `docs`, `tos`) are reserved. |
| `stack` / `stack:set heroku-24\|container` | Buildpack vs Dockerfile `git push` |
| `git:remote` | Add or replace the `flynn` git remote for the current app |
| `github` / `github:show` / `github:connect` / `github:deploy` / `github:set` / `github:disconnect` | Connect a GitHub repo and deploy through taffy (requires `flynn-host plugin:install github`). `github` and `github:show` print the connection. `github:connect` takes `--auto-deploy` and `--wait-checks` as flags; `github:set` takes them with a value (`--auto-deploy=on\|off`, `--wait-checks=on\|off`). Pass flags as separate words: a single quoted word such as `"github:set --branch=main"` is refused |
| `pipeline` / `pipeline:create` / `pipeline:add` / `pipeline:remove` / `pipeline:info` / `pipeline:delete` / `pipeline:set` / `pipeline:promotions` / `pipeline:preview` / `pipeline:promote` | Environments and artifact promotion (requires `flynn-host plugin:install pipeline`). Account-scoped commands take a pipeline name or id and reject `-a` / `-r`; `pipeline:promote` uses `-a` for the source app. Pipelines are owned by the account that created them: you see only pipelines you own or have app access to, and adding an app or promoting needs deploy access to the apps involved (read on the promote source). |
| `blueprint` / `blueprint:create` / `blueprint:capture` / `blueprint:slot` / `blueprint:datastore` / `blueprint:connect` / `blueprint:parameter` / `blueprint:plan` / `blueprint:provision` / `blueprint:remove` / `blueprint:destroy` / `blueprint:delete` | Multi-app environments with named env connections (requires `flynn-host plugin:install blueprint`). Apps are `{base}-{slot}`. `blueprint:connect` takes `--value` for a token such as `{{url}}`. `blueprint:provision` takes `--domain`, `--temporary`, `--data=empty\|copy`, `--copy-from`, and `--branch=<slot:name>`. Provision writes every database and connection, finishes a data copy, then applies `flynn-app.json` with `environments.blueprint` (or the root manifest when that block is absent), runs the Procfile release command, runs `scripts.postdeploy` once, and only then scales web. `--branch` reuses a slug only when a release recorded that same commit SHA (`git.commit` or `rev`). A branch name on an older commit is not a match. `blueprint:delete` removes the blueprint after its environments are destroyed and does not delete apps. `blueprint:destroy` deletes that environment's apps and any database used only by them, including one those apps share. Blueprint does not call `pipeline:add`. |
| `docker:push` / `docker:login` / `docker:logout` / `docker:set-push-url` | Deploy a local Docker image through tarreceive; manage the push URL and its credentials |
| `release` / `release:show` / `release:add` / `release:update` / `release:rollback` / `release:destroy` | Release history, inspect or edit release JSON, roll back, delete |
| `deploy` / `deploy:timeout` / `deploy:batch-size` | Deploy history and per-app deploy settings (`deployment` is an alias). `STATUS running` means the deploy is still in progress; `complete` is finished. |
| `scale` / `ps:scale` | Formation (process counts and tags) |
| `ps` / `ps:kill` / `run` / `ps:run` | Jobs (`<process type>.<number>` short names; UUID still works; `kill` is an alias) |
| `metrics` | Latest stored app metrics snapshot (dashboard plugin) |
| `alert` / `alert:add` / `alert:enable` / `alert:disable` / `alert:remove` | App metric alerts, or event alerts with `alert:add --event <code>` (for example `H13` crash, `A10` deploy) (dashboard plugin) |
| `log` | Aggregated stdout/stderr, prefixed `source[web.1]` (`-j` takes a short name or UUID) |
| `env` / `env:get` / `env:set` / `env:unset` | App config (`-t <proc>` scopes to one process type). `env:set` / `env:unset` return after creating the release; if a deploy is already running, the new one is queued and runs next |
| `limit` / `limit:profiles` / `limit:runtime` / `limit:set` | Named runtimes; raw `limit:set` for numeric CPU/memory (when allowed), `max_fd`, `temp_disk`. |
| `meta` / `meta:set` / `meta:unset` | App metadata |
| `apps:export` / `apps:import` | Backup and restore an app (`export` / `import` are aliases). The export holds the release env and database dumps, so `apps:export --file` writes it owner-only (mode 0600) to a temp file beside the destination, then syncs and renames it; a failed export, including a failed final write, exits non-zero and leaves an existing file unchanged. Every resource attached to the app is in the export or the export fails: the built-in `FLYNN_POSTGRES` / `FLYNN_MYSQL` appliances are dumped as before and a plugin Redis is dumped with `redis:dump`; any other plugin database (Postgres, MySQL, MongoDB, ClickHouse, Kafka) fails the export with its name, provider and the plugin command that backs it up, unless `--skip-databases` is passed, which warns and lists it under `databases-skipped` in the archive's `resources.json`. A plugin add-on (`flynn addons` with backend `plugin`, such as `scheduler` and its jobs) cannot be exported either: the export fails and names it unless `--skip-addons` is passed, which warns and lists it in the archive's `addons.json` (and also exports when the add-ons cannot be listed because an add-on plugin is down); `apps:import` then warns that the new app does not have it. Save what the add-on holds first, for the scheduler with `scheduler:list`. `apps:import` restores each dump into a new resource for the new app and never copies the source app's database connection env (`DATABASE_URL`, `REDIS_URL`, `FLYNN_POSTGRES*`, `FLYNN_*_<COLOR>_URL`, …), so the copy cannot read or write the source databases; `--keep-database-env` copies it anyway (the copy then shares them) |
| `apps:create --owner <handle>` / `apps:transfer <app> <handle>` | Set the owning account on create, or transfer an app. The cluster key with no owner leaves the app unowned. A user may create apps only in its own account, an org where it is owner or admin, or an account where it is an admin collaborator; any other `owner_account` is `403`. `created_by` is always the caller for a user token. |

### Routing and resources

| Command | Purpose |
| --- | --- |
| `route` / `route:add http\|tcp` / `route:update` / `route:remove` | HTTP and TCP(/TLS) routes, `--tls-mode`, `--leader`. `route:add http --max-concurrent-requests N` and `route:update <id> --max-concurrent-requests N` set the in-flight HTTP cap for that app on each router (1 through 1000000). Without the flag, add copies the app's current cap or 512, and update leaves the stored value. See [Routes](apps.md#routes). Path-based HTTP routes need `flynn-host route:add` |
| `letsencrypt` / `letsencrypt:list` / `letsencrypt:enable` / `letsencrypt:disable` / `letsencrypt:status` | `letsencrypt`, and `letsencrypt:status` with no argument, print whether cluster ACME is enabled (and, for operators, its contact email); `letsencrypt:status <hostname-or-route-id>` prints whether HTTPS is on for that route. The others list the app's HTTP routes and their Let's Encrypt HTTPS flag, or turn HTTPS on/off for a hostname or HTTP route id of that app (`-a <app>`, `FLYNN_APP`, or the git remote; routes of other apps are not found; with no app, every route your own token may list; runs with your own credentials, not the plugin's, so tenants can use it on their own apps; requires the Let's Encrypt plugin) |
| `addons` / `addons:list` | List this app's add-ons: `NAME` (the instance, such as `postgresql-concave-48291`, or a plugin add-on such as `scheduler`), `TYPE` (the name `addons:create` takes), and `ATTACHMENT` (the `--as` name `addons:detach` takes). `resource` is an alias |
| `addons:types` | List the add-on types the installed plugins provide, with `DESCRIPTION`, `VERBS`, and `RUNTIMES` (the database runtimes `--runtime` accepts, default marked). Official plugins that are not installed are left out. These are the names `addons:create <type>` accepts |
| `addons:create <provider>` / `addons:destroy [<provider>] [<resource>]` | Provision or remove postgres, mysql, mongodb, redis, kafka, clickhouse. `addons:create` returns after the instance is scheduled; the datastore keeps starting in the background. With no `-a` and no flynn git remote, or with `--unattached`, the resource is not attached to an app. `--owner <handle>` sets that owner to a user or an organization; otherwise `flynn context` is used, and with neither the personal account from `whoami` is used. Attach it later with `addons:attach` (`flynn redis:wait`, `pg:wait`, `mysql:wait`, or `flynn resource`). `addons:destroy` asks the provider first; a refusal (a leader with followers) leaves the app's env as it was. After the provider accepted, the attachment env is removed from the owning app and from every other attached app (shared keys another remaining resource provides, such as `FLYNN_MYSQL_TLS_ENABLED`, stay), and the isolated instance is destroyed in the background. With no app selected, `addons:destroy <name>` removes a resource that no app uses (one made with `--unattached`). `addons:destroy` accepts the NAME from `flynn resource` (`pg-orchid-xkhthp`) with or without the provider. A leader cannot be removed while followers are still linked. Detaching or destroying also unsets the app's `FLYNN_<ENGINE>_*` attachment keys whose value is that resource's name (a follower's `FLYNN_REDIS_LEADER` after a failover), so they do not keep the controller from deleting its app. Only an app of the same owner account, or one attached to a resource that names the datastore, can keep it; another tenant's env cannot. Provider errors (instance not found, still has followers) are returned as-is instead of `unknown_error`. `postgres` is the tenant plugin (`flynn-host plugin:install postgres`), not the platform appliance. `--runtime` sizes the new instance from a database runtime (`flynn-host db-runtime`, default `small`; a `--follow` replica without `--runtime`, `--cpu`, `--memory` or `--disk` gets its leader's runtime). Those are not app process runtimes. Raw `--cpu`, `--memory`, and `--disk` work only after `flynn-host db-runtime:allow-custom`; each overrides the runtime's value on its own (runtime `custom`), reaches the instance job's CPU and memory limits for every engine, and memory below the engine minimum is refused (see [Databases](databases.html.md)). `--follow` creates a replica for postgres, mysql, and redis only (with `--unattached` it may follow a leader owned by the same account); mongodb, clickhouse, and kafka have no followers and the CLI rejects `--follow` for them (use `<provider>:scale`) |
| `addons:attach` / `addons:detach` | Attach or detach an existing resource (`--as` sets the env name for postgres). `addons:detach` takes the `--as` name or the add-on NAME or ID; the owning app uses `addons:destroy` |
| `addons:expose` / `addons:unexpose` | Export a datastore on a TCP(/TLS) route in 10000–29999. The cluster firewall opens that one port |
| `pg` / `pg:list` / `pg:info` / `pg:create` / `pg:follow` / `pg:wait` / `pg:promote` / `pg:unfollow` / `pg:upgrade` / `pg:dump` / `pg:backups` / `pg:restore` / `pg:psql` | Tenant Postgres, after `flynn-host plugin:install postgres`. Not built into this CLI. `pg` and `pg:list` list that app's postgres resources. `pg:help` is `pg --help`. `pg:wait` prints live replica copy progress. `pg:upgrade` shows the same while it follows, waits, and promotes. `pg:dump` writes each database to object storage and prints a timestamp. `pg:backups` lists timestamps. `pg:restore` restores the newest, and `pg:restore <timestamp>` restores that one. Pass the instance name (`postgresql-<word>-<digits>`) when the app has more than one Postgres resource. That name alone runs the job on the owning user app; `-a` must name a user app, not the database. `-f` is rejected. The platform database is `flynn-host pg:psql` |
| `autoscale` / `autoscale:enable` / `autoscale:disable` / `autoscale:set` / `autoscale:info` | Web-dyno scale on CPU, memory, host load, or response time (after `flynn-host plugin:install autoscale`; `--metric` selects the trigger, response p95 is the default) |
| `mysql:cli` / `mongodb:cli` / `redis:cli` | Consoles (plugin commands after install). `mysql:dump` / `mysql:restore` and `redis:dump` / `redis:restore` still read and write a file. `mongodb:dump` writes one archive object and prints a timestamp. `mongodb:backups` lists timestamps. `mongodb:restore` restores the newest, and `mongodb:restore <timestamp>` restores that one. `-f` and `-q` are rejected. See [MongoDB](databases/mongodb.md#dumping-and-restoring). `kafka:dump`, `kafka:backups`, `kafka:restore`, `clickhouse:dump`, `clickhouse:backups`, and `clickhouse:restore` do the same for those engines: a timestamp in the blobstore, not a file. See [Kafka](databases/kafka.md#dumping-and-restoring) and [ClickHouse](databases/clickhouse.md#dumping-and-restoring) |
| `mongodb:scale <n> [<resource>]` / `clickhouse:scale <n> [<resource>]` / `kafka:scale <n> [<resource>]` | Change the node count of that cluster resource (`<n>` ≥ 1; plugin commands after install). Each engine starts at 1. MongoDB accepts 1–7 and cannot return to 1. Scale-up adds one member at a time after the previous voter is committed. Scale-down drains the node first; a down member rejoins on its existing volume when the host returns. While `mongodb:availability`, `kafka:availability`, or `clickhouse:availability` is `system`, scale-down below `min(3, hosts)` is refused. Manual scale may place more than one member on a host. See [MongoDB](databases/mongodb.md#scaling-the-cluster), [ClickHouse](databases/clickhouse.md#scaling-the-cluster), [Kafka](databases/kafka.md#scaling-the-cluster) |
| `kafka:topics` / `kafka:topics:create` / `kafka:consumer-groups` / `kafka:consumer-groups:create` | Topics and consumer groups (after plugin install; see [Kafka](databases/kafka.md#managing-consumer-groups)) |
| `clickhouse:cli` / `clickhouse:databases` / `clickhouse:databases:create` | Databases and client (after plugin install) |
| `scheduler` / `scheduler:list` / `scheduler:add` / `scheduler:remove` / … | Cron and interval jobs for an app (after the scheduler plugin is installed). `scheduler` and `scheduler:list` are the same; `scheduler:help` is `scheduler --help` |
| `log-sink` / `log-sink:add` / `log-sink:remove` | Per-app syslog sinks (`flynn-host log-sink` for cluster logs; `flynn-host otel` after installing the otel plugin). `logsink` is an alias. |
| `volume` / `volume:show` / `volume:decommission` | Persistent volumes attached to the app (with their size; `-` when none is recorded) |

### Account

| Command | Purpose |
| --- | --- |
| `cluster` / `cluster:list` / `cluster:add` / `cluster:default` / `cluster:remove` / `cluster:refresh` / `cluster:ca` | Registered clusters in `~/.flynnrc`. `cluster` and `cluster:list` print each cluster's name, controller, dashboard, git, and image URLs and mark the default; they read `~/.flynnrc` only and do not contact a controller. `cluster:add` stores a TLS pin and the Flynn CA (`~/.flynn/ca-certs/<name>.pem`); it does not store the cluster key. git uses `http.<git-url>.sslCAInfo` so `git push` does not need `--insecure`. `cluster:ca` prints that PEM. After Let's Encrypt on system routes, `cluster:refresh --clear` uses public Web PKI. |
| `cluster:backup` / `cluster:migrate-domain` / `cluster:log-sink` | Hidden compatibility commands; they still run but print that the operation moved to `flynn-host backup`, `flynn-host migrate-domain`, and `flynn-host log-sink` |
| `plugin` / `plugin:list` | Plugins installed on this cluster (`VERSION` is the installed GitHub tag; `--check` compares to the newest compatible published tag and shows `UPDATE`/`STATUS`; `--known` lists the first-party catalog and GitHub repos, including `enterprise`; private plugins such as `billing` appear only when GitHub credentials can read that repo; `plugins` is an alias). `plugin:list` is the same as `plugin`; `plugin:help` is `plugin --help` |
| `whoami` | Print the authenticated user, personal account, and whether the credential is a cluster admin |
| `token` / `token:create` / `token:list` / `token:revoke` | Personal access tokens. Create prints the secret once. `token:list` shows each token's expiry and state (`active`, `expired`, `revoked`); a revoked token stays listed. Tokens expire after 90 days by default and at most 365 days (`--expires`; see [Security](security.md)) |
| `context` / `context:list` / `context:use <handle>` | Remember a default owner handle per cluster in `~/.flynnrc`. Not an access check |
| `collaborator` / `collaborator:list` / `collaborator:add` / `collaborator:remove` | Account collaborators, or app collaborators when `-a` is set. Roles: view, deploy, manage, admin. `collaborator:add <email>` creates a non-admin user when the email is unknown, but only for a cluster administrator; other users get a 403 and must have the invitee sign up first (`POST /users` is cluster-admin only) |
| `domain` / `domain:list` / `domain:claim` / `domain:check` / `domain:remove` | Hosted custom domains for the context account (`--owner <handle>` for another; `domain:list --all` for every claim, cluster admin only). `domain:claim <hostname>` prints the TXT record, `domain:check` verifies it, `domain:remove` deletes the claim. `domain:list` shows when the record was last found (`CHECKED`); keep it published, because a verification older than a day is looked up again before a new route and lapses when the record is gone. A claim holds the name for 7 days against other accounts; see [Hosted custom domains](security.md#hosted-custom-domains) |
| `account:suspend` / `account:unsuspend` / `account:quota:set` | Suspend an account (scales its own apps to zero; exits with an error, account still suspended, if a scale-down fails, so run it again) or set explicit quotas. Zero and negative limits are rejected |
| `login` | Password grant against `https://auth.<domain>` (or `--oauth` for browser OAuth). Tokens are stored per cluster. The token is limited to the apps and roles granted to that user (see [App roles](#app-roles)). When the controller refuses a request for lack of an app role, the CLI adds a note about those roles to the error; other refusals (an account you do not administer, an operator-only setting) are printed as the controller sent them. |
| `git-credentials` | Git credential helper (installed into git config by `cluster:add`; not typed by hand). `cluster:add` records a native Flynn CLI. On a Mac with a Vagrant checkout, that is `/usr/local/bin/flynn` (`make vagrant-cli`), not `build-dev/bin/flynn` (a Linux symlink after image builds). |
| `update` | Replace this CLI from GitHub Releases |
| `install` | Deprecated cluster installer stub; use the [manual installation](installation/manual.md) script |
| `version` | CLI version |

### App roles

Dashboard Team roles are the same grants the controller and CLI enforce after
`flynn login`. Selecting a role on an app mints those permissions in the access
token.

| Role | Grant | CLI / controller |
| --- | --- | --- |
| View | `app:read` | Read every app function (overview, logs, metrics, jobs, team list). No mutations. |
| Deploy | `app:deploy` | `POST /apps/:id/deploy` (and read). Cannot scale, env, routes, or team. |
| Manage | `app:write` | Config, scale, routes, releases, and deploy. Cannot manage team. |
| Admin | `app:admin` | Full app access, including Team invites and collaborator roles. |

Those four roles are **fixed** in OSS Flynn. Operators cannot create custom
roles or change built-in permissions. Granular function/action grants
(`app:logs:read`, `app:scale:write`, …) remain the internal expansion of the
aliases and are still enforced on tokens; composing new bundles is an
enterprise-plugin feature. Install it from the catalog
(`sudo flynn-host plugin:install enterprise`) or a checkout
(`sudo flynn-host plugin:install ../flynn-plugin-enterprise`). After install,
`flynn enterprise org` / `team` / `list` manage organizations and Enterprise
accounts (account-scoped; they reject `-a` / `-r`). License, SSO, custom roles,
audit, and policy are `flynn-host enterprise` commands. The dashboard
**Cluster → Enterprise** pages host that UI. On Flynn hosted, a paid **billing**
plan that includes `rbac`/`sso` can unlock those features without pasting a
`flynn-ent` key. `cluster:admin` (the controller
key, or a dashboard cluster administrator) is not an app role; it bypasses app
grants.

Hosted billing (`flynn-host billing`, **Cluster → Billing**) is a private plugin.
It is not in `plugin:install billing`; install `../flynn-plugin-billing` on
company-operated clusters only. `flynn billing` prints the `flynn-host` equivalent.

### Logs

`flynn log` prints each line as `source[name]: message`. `name` is the allocated
short process name (`web.1`, `web.4821`, `typ.N`) when the job has one; older
lines fall back to `processType.host-job-id`. System lines use source `flynn`
(for example `flynn[web.1]: Scaling up web process with command \`bin/web\``). Filter a process with
`flynn log -j web.4821` or the job UUID — filtering uses the host job id, not
the display name.

### Datastore export

`flynn addons:expose <provider>` (alias `flynn resource expose`) creates a
leader TCP route for postgres, mysql, mongodb, redis, kafka, or clickhouse.
The port is the lowest free port in 10000–29999, or `-p` inside that window.
The command prints that the cluster firewall will open that one port:

```text
flynn addons:expose postgres
flynn addons:expose redis --domain redis.example.com --auto-tls
flynn addons:unexpose postgres
```

Default TLS mode is **passthrough** (the backend speaks TLS). `--auto-tls` or
`--tls-cert`/`--tls-key` switches to **terminate**. You can still build the same
thing with `flynn route:add tcp --service postgres --leader --domain
postgres.example.com --tls-mode passthrough`. Do not open 10000–29999 as a
range. `firewall:expose` pins a port that is not a route.

See [Production — Firewalling](production.html.md#firewalling) and
[Databases](databases.html.md).

The CLI is a descendant of Heroku's [hk](https://github.com/heroku/hk).

## flynn-host

Host-level commands run on cluster nodes (`sudo flynn-host …`). `flynn-host` and `flynn-host --help` list parent commands; installed plugin commands appear under **Plugins:** with the same name column as **Commands:**. `flynn-host help plugin` or `flynn-host plugin --help` or `flynn-host plugin:help` lists `install`, `list`, `credentials`, and the rest. Bare `flynn-host plugin` and `flynn-host plugin:list` list plugins; bare `flynn-host volume` and `flynn-host volume:list` list volumes. Every command accepts `:help` as `--help` and `:list` as the bare command.

| Command | Purpose |
| --- | --- |
| `init` / `bootstrap` / `daemon` | Write `/etc/flynn/host.json` (`--peer-ips`, `--discovery`, `--init-discovery`, `--external-ip`, `--tag KEY=VAL`, `--role core\|app`, `--max-processes N`, `--join-token TOKEN`). `--join-token` (or `FLYNN_HOST_JOIN_TOKEN`) is the one-time token that lets a multi-node `bootstrap` on another node set this host's auth key; use the same value on every host. `--tag`, `--role`, and `--max-processes` become daemon `--tags` so a node can be pinned and capped at install. `--role` writes `flynn-role` next to `--tag`. It is not `--tag role=database`. Omitting `--role` keeps an existing `flynn-role`. Omitting `--max-processes` on a new file writes `flynn-max-processes=auto`; the daemon sets the number from host memory and the smallest published app or database runtime, capped by the overlay. An existing file keeps its cap, including no cap. `0` or `unlimited` stays unlimited. The same default applies to hosted and self-hosted clusters. Bootstrap Layer 1 (`--min-hosts`, `--from-backup`, `--admin-email`, `--admin-password`, `--region`). `--region` is a short label. Omitted or empty stores `US`. `--from-backup` keeps the region in the backup. A second region is a separate install, not `--peer-ips` of a distant host. Run the host daemon (systemd) |
| `download` | Fetch `flynn-host` binaries, config, and images for a release from GitHub (`--version`, `--github-repo`; used by the installer) |
| `update` | Rolling host update from GitHub Releases (`--all-nodes`, `--skip-images`, `--recycle-user-apps`, `--check`, `--check --force`, `--force`, `--version`) |
| `rollback` | Restore a previous GitHub tag (`--version` required; implies `--all-nodes --force`). Does not undo user deploys, volumes, or plugin data. |
| `backup` / `migrate-domain` / `cli-add-command` | Cluster backup tarball, domain rename, print the `flynn cluster:add` line for this cluster |
| `cross-app:check` | List formations with running processes and current releases that point at a release minted for another app (left by controllers before CORE-18) from `GET /cluster/cross-app-releases`, with the scale and `release:rollback` commands that clear each row. System apps are hidden unless `--all`. Exits 1 when a non-system row is found. `update --all-nodes` prints a warning instead. See [Production — Cross-app releases](production.html.md#cross-app-releases-left-by-older-controllers) |
| `production:check` | Bordered table of status, check, detail, and what to do for tenancy, blobstore, ZFS, runtime reservation, the host process cap, backups, and the overlay. Long cells wrap. Status is colored on a terminal. Exits 1 when any status is `fail`. `--zpool-name` defaults to `flynn-default`. Hosted Postgres fails and self-hosted Postgres warns. File-backed ZFS fails in either tenancy mode. A block device passes. `blobstore-auth` fails in either tenancy mode when the blobstore release has no `AUTH_KEY`/`CONTROLLER_KEY` and no `ACCESS_TOKEN_KEY` (the blobstore then refuses every object request), or when `BLOBSTORE_ALLOW_UNAUTHENTICATED=1` opens it; it prints key names only. Hosted mode reserves builtin `small`, `medium`, and `large` even when `reserve_resources` is false, so this line stays ok. Self-hosted uses the stored flag and stays ok when it is off. Unknown tenancy fails and is not treated as self-hosted. The host process cap fails in either tenancy mode unless every registered host has a numeric `flynn-max-processes`. `singleton-cap` warns in either mode unless every host has a numeric `flynn-max-persistent-singletons`. `postgres-availability` is ok for `manual` in either tenancy mode, warns for `system` when fewer than two hosts are registered, and does not exit 1 for that warn. A controller error on that line fails and is not treated as `manual`. The backup line fails in either tenancy mode when a Postgres primary or a MongoDB resource has no dump newer than 24h plus 1h. No such resource is a warn. `log-sink` reads `GET /sinks` once and does not dial. Hosted fails and self-hosted warns unless cluster syslog sinks cover system and app logs with `syslog+tls`, format `rfc6587`, and no prefix. `syslog://`, insecure, newline framing, a prefix, and a per-app sink do not count. A sink-list or tenancy read error fails in either mode. Warn does not exit 1. `service-token` warns for a billing `QUOTA_TOKEN` or letsencrypt `ACME_TOKEN` that is expired, unparseable, the wrong scope, or within 30 days of expiry, and adds no row otherwise. `sirenia-formation` fails when a sirenia app's current release runs no engines while the primary's release runs them, warns when the primary is on another release or another release's formation also runs engines, and is ok otherwise. `placement` is ok for `mixed`, fails `split` with no core host, and warns for `split` with no app host or a non-omni job on the wrong role. It does not write the mode or `flynn-role`. Does not migrate, detach vdevs, or set either tag. See [Production — Production check](production.html.md#production-check) |
| `production` / `production:configure` | `production` lists `check` and `configure` and does not start the wizard. `production configure` is `production:configure`. It is safe to re-run. The cluster is the saved progress. There is no progress file. A skipped step is asked again. A step the cluster already satisfies is not applied again. Ctrl-C leaves finished steps in place. A missing TTY does not migrate, delete, reserve, or install. `--zpool-name` defaults to `flynn-default`. `production:check` is unchanged. `blobstore:set --region` is the object-store location and is not written to `cluster_settings.region`. See [Production — Production configure](production.html.md#production-configure) |
| `pg` / `pg:psql` / `pg:dump` / `pg:restore` | Platform Postgres appliance (controller database). `pg` prints the `pg:*` commands. `pg:psql` logs in as the appliance superuser, so `\l` and `\c <name>` reach every platform database. Tenant instances use `flynn pg` from the postgres plugin |
| `pg:status` / `pg:wait` | Platform Postgres replication: each peer's role, `pg_basebackup` percent, and WAL lag behind the primary. A replica that has stopped streaming and replaying WAL shows as `stalled` (it reseeds itself) and is never counted as caught up. `pg:wait [--timeout=30m]` repeats every 2 seconds until every replica is within 16 MB of the primary |
| `list` / `promote` / `demote` / `discover` | Raft membership (`peer` vs `proxy`), promote a node to a peer, demote one (`demote -f` / `--force` when the node is already gone), resolve discoverd services |
| `ps` / `inspect` / `log` / `stop` / `signal` / `run` | Jobs on this host (`ps -a` includes finished jobs; `log <app>` aggregates every job of an app) |
| `volume:list` / `volume:create` / `volume:delete` / `volume:gc` / `destroy-volumes` | ZFS volumes (`gc` removes datasets no running job or live controller record uses; `--dry-run` lists them with sizes and deletes nothing; `--deleted-apps` also removes the volumes of apps deleted at least `--grace` ago (default `24h`) that were never decommissioned, except a volume a running job binds or an app deleted with `flynn-controller.keep-volumes=true`; `destroy-volumes` wipes the local volume store, `--include-data` to destroy backend data) |
| `disk:reclaim` | Free unused host disk: volume GC, leftover image dirs, then ZFS TRIM so a file-backed pool can punch holes (`--host` for one node) |
| `overlay:show` / `overlay:set` | Show or change the flannel overlay on a running cluster (`--network`, optional `--subnet-len`). Existing host leases stay. A repeated CIDR is a no-op. A host that does not apply the CIDR fails the command; fix it and re-run the same command. You cannot shrink under allocated leases. `FLANNEL_NETWORK` is install-time only. Does not change Raft voters or sirenia replica size. See [Production — Overlay](production.html.md#overlay) |
| `tenancy:mode` / `tenancy:network-policy` | Show or set `self_hosted` or `hosted` with the cluster key. The set body is `{"mode": mode}` only. There is no `tenancy:set`. Network policy prints dry-run nftables and does not change job namespaces. `self_hosted` prints nothing. Hosted mode does not enable signup and does not change `reserve_resources`. `hosted` is refused when `production:check` would fail as hosted: the command runs every row first, and the controller runs the rows it can read itself (all but `zfs` and `overlay`) again on `PUT /tenancy`, so a direct PUT is refused too. `tenancy:mode --force hosted` overrides a failing check with the cluster key only, prints the failing rows, and is recorded as `tenancy.force_hosted`. `self_hosted` is refused while the cluster is hosted and a non-system app still has an `owner_account`. That reversal is not safe: quota rows stay, and an account with no quota row becomes unlimited immediately, including while apps are still running. `tenancy:mode --force self_hosted` overrides that refuse with the cluster key only, prints what it does, and is recorded as `tenancy.force_self_hosted` in the controller audit log. On a cluster already in the requested mode `--force` says it has nothing to override. See [Production — Tenancy mode](production.html.md#tenancy-mode) |
| `placement:mode` | Show or set workload placement (`mixed` or `split`) with the cluster key. `placement mode` is the same command. The body is `{"mode": mode}` only. `mixed` is the default and ignores `flynn-role`. `split` places new jobs by that tag and does not stop running jobs or move volumes. `split` is refused unless a host that is not shutting down has `flynn-role=core`. Zero `flynn-role=app` hosts is allowed; new user and tenant jobs stay pending until an app host exists. This is still one cluster, not a region. See [Production — Workload placement](production.html.md#workload-placement) |
| `postgres:availability` | Show or set Postgres continuous availability (`manual` or `system`) with the cluster key. `manual` creates no platform replica. `system` keeps one platform replica per primary when another host can take the volume. Hosted and self-hosted use the same values. Does not deploy the plugin, restart user apps, or change tenancy mode. Cluster admins can set the same value under Cluster → Settings |
| `mysql:availability` | Show or set MySQL continuous availability (`manual` or `system`). Same contract as `postgres:availability`, on MySQL's own setting. Asynchronous GTID. Does not restart user apps |
| `redis:availability` | Show or set Redis continuous availability (`manual` or `system`). Same contract as `postgres:availability`, on Redis's own setting. Asynchronous replication. Does not restart user apps |
| `mongodb:availability` | Show or set MongoDB continuous availability (`manual` or `system`). `manual` starts one member. `system` grows each resource one member at a time up to three when three hosts are registered, and up to the host count on a smaller cluster. It does not shrink when set back to `manual`. Hosted and self-hosted use the same path. Does not restart user apps |
| `kafka:availability` | Show or set Kafka continuous availability. Same floor as `mongodb:availability`. Replication factor and `min.insync.replicas` follow the brokers that have joined (`min(brokers, 3)` and `rf-1`). Two brokers keep one controller voter. Does not restart user apps |
| `clickhouse:availability` | Show or set ClickHouse continuous availability. Same floor as `mongodb:availability`. A two-node set stops replicated writes until the missing node returns. Does not restart user apps |
| `user` / `user:create` / `user:list` / `user:info` / `user:admin` / `user:disable` / `user:enable` / `user:token` / `user:bootstrap-admin` | Create and grant cluster administrators with the local cluster key. This is the only way to add cluster admins after bootstrap. `user` prints the `user:*` commands. |
| `region` / `region:list` / `region:link` / `region:unlink` | `region:list` prints this cluster's region and linked clusters and does not dial them. `region:link --region NAME --domain DOMAIN --tls-pin PIN` stores the peer (region, controller URL, dashboard URL, TLS pin) after the controller checks the pin and reads a response that is only the peer's region name. It does not send `CONTROLLER_KEY` or store the peer's cluster key. Cluster admin only. At most 64 links. `region:unlink` removes that row. Run link on each cluster that should list the other. `flynn cluster:add` is the laptop `~/.flynnrc` entry, not this link. Linking does not require billing. See [Production — Regions](production.html.md#regions) |
| `plugin:install` / `plugin:update` / `plugin:update-all` / `plugin:uninstall` / `plugin:list` | First-party plugins (`--known` lists the catalog, repos, and descriptions, including `enterprise`; private plugins such as `billing` appear only when GitHub credentials can read that repo). `plugin:install hosted` installs the hosted group (dashboard, enterprise, billing) and sets tenancy mode to `hosted` without enabling signup. That set is refused when `production:check` would fail, and the install does not run the check command. `plugin:list` shows the installed `VERSION`; `--check` queries GitHub for the highest compatible tag and prints `UPDATE` and `STATUS` (`current` or `update`). Install/update only accept plugin tags whose `vYYYYMMDD.N` matches this Flynn version; `plugin:update-all` updates every installed plugin (catalog, third-party GitHub source, or `flynn-plugin-<name>`) to the max compatible tag. Layers already on the host (`/var/lib/flynn/layer-cache`) skip GitHub download; Flynn OS layers skip blobstore re-upload when Flynn already has a LayerURL. Plugins whose source is the catalog repo on `github.com` log that they receive cluster secrets; anything else (another git host, another owner/repo, or a local directory with no repo identity) is third-party and prompts (or requires `--yes` when stdin is not a TTY). `plugin:uninstall` confirms before dropping an exclusive platform-postgres database (`--yes` or a TTY); update never replaces that database. |
| `plugin:route <name>` | HTTP/TCP routes for a plugin app |
| `plugin:credentials` / `plugin:credentials:set` / `plugin:credentials:show` / `plugin:credentials:unset` | GitHub token for private/draft plugin releases. `plugin:credentials` prints the three commands. Host is `github` (github.com) or a GitHub Enterprise hostname. `set` reads a paste on a TTY, `--token-file`, or piped stdin (never argv). `show` prints set/unset and a stored API URL, never the token. |
| `token:rotate <app> <env> <scope>` | Mint a new `account:quota` or `acme:issue` token on that app release. The cluster key and signing key stay on the controller. The command does not print the token or the cluster key. `account:quota` refreshes `BILLING_AUTH_HASH`. `acme:issue` refreshes `ACME_AUTH_HASH`. |
| `log-sink` / `log-sink:add` / `log-sink:list` / `log-sink:remove` | Cluster syslog sinks (`--scope system\|apps\|all`, `--app`). `production:check` counts `syslog+tls` with format `rfc6587` and no prefix. `log-sink:list` with no host reads the controller. `log-sink:list <host>` includes the host-managed aggregator and is not retention |
| `metrics` | Live host CPU/memory/disk/load snapshot (`--host` for one node) |
| `alert` / `alert:add` / `alert:enable` / `alert:disable` / `alert:remove` | Cluster metric alerts, or event alerts across every app with `alert:add --event <code>` (dashboard plugin) |
| `otel` / `otel:add` / `otel:remove` | OpenTelemetry metrics exporters (requires `flynn-host plugin:install otel`) |
| `letsencrypt` / `letsencrypt:configure` / `letsencrypt:status` / `letsencrypt:enable` / `letsencrypt:disable` / `letsencrypt:enable-system-routes` / `letsencrypt:disable-system-routes` | Let's Encrypt account, cluster ACME on/off, and system-route TLS (`acme:*` remains as an alias) |
| `blobstore` / `blobstore:status` / `blobstore:set` / `blobstore:credentials` / `blobstore:migrate` | Inspect the blobstore backend, switch to S3-compatible storage, rotate access keys, migrate objects (`--delete` removes them from the old backend). Writes `BACKEND_<name>` and `DEFAULT_BACKEND` on the blobstore app. |
| `github` / `github:setup` / `github:configure` / `github:status` / `github:disable` / `github:installation-owner` | Cluster GitHub App credentials (dashboard and `flynn github:*` need `plugin:install github`). `github:disable` removes the stored private key and secrets. `github:installation-owner <id> <user:id\|org:id>` (or `--clear`) sets which account owns an installation |
| `enterprise` / `enterprise:license` / `enterprise:sso` / `enterprise:roles` / `enterprise:audit` / `enterprise:audit-settings` / `enterprise:audit-set` / `enterprise:policy` / `enterprise:mailer` / `enterprise:mailer-set` / `enterprise:mailer-test` / `enterprise:support` | Cluster license, SSO, custom roles, audit (CSV export, webhook, retention), policy, and the SMTP server for invite emails (requires `plugin:install enterprise`). Organizations and Enterprise accounts stay on `flynn enterprise org` / `team`. |
| `billing` / `billing:processor` / `billing:plans` / `billing:catalog` / `billing:subscribe` / `billing:usage` | Hosted Stripe billing (private plugin; install from a path). `flynn billing` is not an alias. |
| `runtime` / `runtime:create` / `runtime:update` / `runtime:remove` / `runtime:allow-custom` / `runtime:reserve` / `runtime:max-processes` / `runtime:build-limits` / `runtime:max-restarts` / `runtime:job-restart-interval` / `runtime:single-instance-restart` / `runtime:allow-user-scale` / `runtime:allow-user-scale-tags` | Named CPU/memory runtimes for **app processes** (`small`/`medium`/`large` plus custom). `runtime:build-limits [<cluster> <account>]` is how many compiles may be pending or running: cluster default 8, one `owner_account` default 3, and the account number must stay below the cluster number. An empty owner is one shared bucket. The same pair applies in hosted and self-hosted mode. There is no unlimited value. `runtime:max-processes <count>\|unlimited` is how many jobs one process type may run (default 10; an upgrade keeps 10). `unlimited` clears it and `0` is rejected. Self-hosted apps keep this cap, including when an account quota is set. Hosted apps with an owner follow the account process and memory quota instead. Apps with no owner keep the cap in either mode. This is not the per-host `tags:max-processes` tag. New runtimes share host capacity (caps only). `runtime:create --tag KEY=VAL` pins jobs using that runtime to matching hosts. `runtime:allow-user-scale on\|off` lets app operators change process counts (default on). `runtime:allow-user-scale-tags on\|off` lets them set placement tags on `flynn scale TYPE=N,key=val` (default off). Cluster admins can always scale. `runtime:create --reserve` or `runtime:reserve <id>` reserves that runtime. A process that does not fit is blocked. Self-hosted uses the stored flag. Hosted reserves builtin `small`, `medium`, and `large` even when the flag is off. `runtime:max-restarts <count>\|unlimited` caps how many times in a row a crashing app process is restarted (default `unlimited`). `runtime:job-restart-interval <duration>\|off` sets how long a job may run before the scheduler restarts it to release leaked memory (default `24h`, minimum `1h`; `off` or `0` disables). Jobs restart one at a time per app, only while the app is at full strength, and only user apps are restarted (never system apps, plugins, or datastores). Single-instance process types are skipped to avoid downtime unless `runtime:single-instance-restart on` is set (default `off`); a `job_restart` event records each restart. This is not the database instance catalog. |
| `db-runtime` / `db-runtime:create` / `db-runtime:update` / `db-runtime:remove` / `db-runtime:ensure` / `db-runtime:drop-engine` / `db-runtime:allow-custom` | CPU, memory, and disk presets per database engine, published when that database plugin is installed. `--dedicated` reserves that CPU and memory on the host so more than one node-sized runtime can exist (the name is only a label). `--tag KEY=VAL` pins new isolated instances to matching hosts. Not app process runtimes. flynn-host is allowed because it is on the cluster. Plugin install/uninstall hooks call `ensure` / `drop-engine`. The dashboard can create a custom runtime only for a cluster admin. |
| `firewall` / `firewall:sync` / `firewall:peer:add` / `firewall:peer:remove` / `firewall:expose` / `firewall:unexpose` | Host UFW peer IPs and extra TCP ports that are not routes. Live TCP route ports are opened from the route list, one rule each |
| `route:add http --app <app> <domain>[/path]` | Cluster-admin HTTP routes, including path-based routes |
| `domain` / `domain:apex <app>` | `domain` prints the cluster domain, the app domain, and which app serves the apex (root) hostname. `domain:apex <app>` makes that app serve the apex; `--clear` removes the apex route |
| `domain:apps [<domain>]` / `domain:apps --reset` | Store a separate domain for app hostnames (Flynn on `example.com`, apps under `example-apps.com`); `--reset` goes back to the cluster domain and no argument only prints it. Output is the cluster domain, the app domain in effect, and the stored value (`cluster default` when none). Existing routes are not changed. Pipeline preview apps take their hostnames from it, in hosted mode an app may route only its own `<app>.<domain>` under it (other names under it are reserved), and no account can claim it. The `<app>.<domain>` route the controller adds on `apps:create` still uses the controller's `DEFAULT_ROUTE_DOMAIN` |
| `webhooks` / `webhooks:add` / `webhooks:remove` | Host webhooks (job events; `-H` adds headers) |
| `events` / `events:visible` | Which host event codes the dashboard swimlane shows |
| `tags` / `tags:set` / `tags:del` / `tags:max-processes` | Host tags for scheduler placement. Set them at install with `flynn-host init --tag KEY=VAL --max-processes N`, or later with `tags:set` / `tags:max-processes`. `tags:max-processes <host> <n>` caps tenant jobs (user apps and datastore instances) on that node; omni/system jobs are not counted. `unlimited` or `0` removes the cap. `--auto` sets the cap from that host's memory and the current runtime sizes and the daemon keeps it updated. A number does not move when runtimes change. `tags:set <host> flynn-max-persistent-singletons=<n>` caps how many new single-node databases that host will take. `unlimited` removes it. The value is stored in `host.json`. It applies in hosted and self-hosted mode and is not `tags:max-processes`. |
| `fix` | Repair a broken cluster (interactive on a TTY; `--yes` for scripts). `--min-hosts` defaults to the number of hosts discoverd lists. When discoverd does not list any (down, or not settled), a scripted run stops and asks for `--min-hosts`, the prompt has no default, and with a count the hosts are found over their HTTP API (`--peer-ips`). |
| `collect-debug-info` | Logs and host state for bug reports. Writes an owner-only (0600) local tarball by default and sends nothing; `--upload` sends it to a secret GitHub gist (needs `--github-token`, lists the files first). Known cluster secrets and secret-looking values (`*_KEY`/`*TOKEN`/`*PASSWORD` values, URL passwords, `Authorization` headers, password flags) are replaced with `[REDACTED]`; review the output before sharing |
| `version` | Host binary version (`--release` prints the release tag) |
