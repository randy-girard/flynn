---
title: Plugins
layout: docs
toc_min_level: 2
---

# Plugins

Plugins are first-party cluster apps the operator installs with **`flynn-host`**,
not the user `flynn` CLI. A plugin can be a resource provider (Redis, MariaDB, …)
or any other system app (`kind: app` or `kind: scheduler`). Flynn ships
`pkg/plugin/official-plugins.json` (embedded in `flynn-host`) so short names
know which GitHub repo to use. Install itself is still generic: it reads
`flynn-plugin.json` from that repo and does not special-case behavior by
plugin name.

```text
sudo flynn-host plugin:list --known
flynn plugin:list --known
sudo flynn-host plugin:install mysql
```

A path, git URL, `--github-org`, or `/etc/flynn/plugins.json` overrides the
catalog. The built-in Postgres appliance (`appliance/postgresql`, system app
`postgres`) stays in Flynn. It is the platform database for the controller
and other system apps, not a catalog plugin and not the tenant Postgres
product. Tenant Postgres is `flynn-plugin-postgres` (provider `postgres` at
`postgres-plugin.discoverd`). `flynn addons:create postgres` provisions one
isolated instance on that plugin. It does not provision a database on the
platform appliance.

Plugin controller apps are named `<plugin>-plugin` (`dashboard-plugin`,
`mongodb-plugin`, …). That is what `flynn-host ps` prints
(`flynn-controller.app_name`). The catalog install name stays `dashboard` /
`mongodb`. Resource provider names stay `mongodb` so `flynn addons:create mongodb`
still works.

## Add-on types

`flynn addons:*` is the user lifecycle for anything an installed plugin offers
as an add-on. Prose says "add-ons". The dashboard tab stays **Resources**.
Core owns listing, ownership, attach, detach, `--as` env naming, destroy
confirmation, and `addons:types`. The plugin owns the type: verbs, create
options, runtimes, expose defaults, and destroy rules.

Declare one type in `flynn-plugin.json` under `addon`. Install stamps it on
the plugin app as `flynn-plugin-addon`. The controller serves the installed
types and plugin CLI specs on `GET /plugin-catalog`, which is what
`flynn addons:types`, `flynn addons:create --help`, and plugin commands
read, for a tenant as well as a cluster admin. In `hosted` mode a tenant
does not see a provider without `tenant_safe`. A controller without that
route is read the old way, from `GET /apps?all=true`, which only a cluster
admin can use. Official plugins that are not installed are not listed. `addons:create <type>` for a missing type tells the operator
to run `flynn-host plugin:install <type>`.

```json
{
  "addon": {
    "type": "postgres",
    "description": "Isolated Postgres instance",
    "aliases": [],
    "verbs": ["create", "destroy", "attach", "detach", "expose"],
    "backend": "resource",
    "create": "[--follow <resource>] [--runtime <name>] [--replication <mode>] [--auto-failover] [--cpu <milli>] [--memory <bytes>] [--disk <bytes>]",
    "wait": "pg:wait",
    "env": {"prefix": "FLYNN_POSTGRESQL_", "conventional": "DATABASE_URL"},
    "runtimes": {"source": "catalog", "engine": "postgres", "default": "small", "custom_sizing": true},
    "expose": {"protocol": "tcp", "tls_modes": ["passthrough"], "default_tls": "passthrough", "hostname": "SERVICE.CLUSTERDOMAIN"},
    "destroy": {"follower_env": ["FLYNN_POSTGRES_LEADER", "POSTGRES_LEADER"]},
    "requires": [{"flag": "--auto-failover", "needs": "--follow", "message": "--auto-failover requires --follow"}],
    "instance_port": true
  }
}
```

`backend` is `resource` (controller provider provision) or `plugin` (the
plugin's own HTTP API). Scheduler is `plugin` at `http://scheduler.discoverd`
with verbs `create` and `destroy` only. It keeps its `scheduled_apps` rows.
Core proxies `GET`/`PUT`/`DELETE /apps/{app}/addon` and does not store a
second copy. `GET` answers `200` with `{"added": true}` or `{"added": false}`, or
`404` for an app that the plugin does not have. A plugin that could not find out
answers `5xx`, never `404`: `apps:export` trusts the list, and would leave the add-on
out without a warning. A third-party plugin uses the same block. No flynn binary
change is required.

A type is of one plugin. `plugin:install` refuses a plugin whose `type`,
`aliases`, `provider`, or CLI command belongs to another installed plugin:
uninstall that one first. `plugin:update` refuses a name that it adds. If an older
Flynn installed two plugins with one type, both can still be updated, and the one
that was installed first has the type and the command.

`create` is a docopt options fragment. Flags the type rejects (`--follow` on
mongodb, kafka, and clickhouse) go in `reject` with the plugin's message.
`--runtime` is recognized by core only when `runtimes` is set. `source:
catalog` uses the cluster database-runtime catalog (`flynn-host db-runtime`).
The catalog has sizes for the six
engines that Flynn knows only (see `env` below), so `plugin:install` refuses another
`engine`. `source: list` is the plugin's own names. Custom `--cpu` / `--memory` /
`--disk` stay admin-gated and only for types with `custom_sizing`.

`env` names the variables of an add-on. Flynn has its own rules for the six
older engines (PostgreSQL, Redis, MySQL, MongoDB, Kafka, ClickHouse). For every
other engine create, attach, detach, destroy, and the lock of `env:set` go by
this block:

```json
"env": {
  "prefix": "FLYNN_RABBITMQ_",
  "conventional": "RABBITMQ_URL",
  "instance": ["FLYNN_RABBITMQ"],
  "client": ["FLYNN_RABBITMQ_TRUSTED_CERT"]
}
```

| Field | Meaning |
| --- | --- |
| `prefix` | Starts the attachment URLs: `FLYNN_RABBITMQ_<COLOR>_URL`. |
| `conventional` | Is set too when an add-on is created and the app does not have it yet. It is `DATABASE_URL`, which several engines can use, or it is named after `prefix` or an `instance` name: `RABBITMQ_URL`, `RABBITMQ_AMQP_URL`. |
| `instance` | Holds the name of the instance, the current name first. The default is `dashboard.resource.env.instance`, then the prefix without the last `_`. |
| `client` | Is copied to the app with the URL, for example a CA. Each starts with `prefix` or with an `instance` name. It can be a URL (`FLYNN_RABBITMQ_PRIMARY_URL`), but not that of an attachment (`FLYNN_RABBITMQ_AMBER_URL`). The default is `dashboard.resource.env.client`. |

The provision response must have the connection URL (under the `conventional`
name) and an `instance` variable. If it has an attachment URL
(`FLYNN_RABBITMQ_AMBER_URL`), the word must be one of Flynn's colors; name any
other URL (`FLYNN_RABBITMQ_ADMIN_URL`) under `client`, or the app does not get
it. Without `prefix` or without these two the
app gets no variables. The `client` variables belong to Flynn while the add-on
is attached. When an app has two add-ons of the engine and one goes, these
variables get the values of the other. Every other variable that starts with the
prefix belongs to the tenant and stays.

An app reaches the instance as `leader.<name>.discoverd`, where `<name>` is the
name of the instance's app. For an engine other than the six this needs:

- The connection URL in the provision response has `leader.<name>.discoverd` as its
  host. The `instance` variable alone does not give the app access.
- The plugin creates the instance's app with the cluster key and with
  `"flynn-system-app": "true"` and `"flynn-datastore": "true"` in `meta`. A
  tenant cannot set these. An app without them gets no DNS answer.
- The process type of the engine is not `web`.
- The release declares the client port in `ports`, with the name of the app as the
  service: `{"port": 5672, "proto": "tcp", "service": {"name":
  "rabbitmq-harbor-48291", "create": true}}`. Apps can open this port, and so can
  other engines: a follower in an app of its own replicates on it. The port must ask
  for a password or a key. Give an admin port another service name or none, and it
  stays closed. Engines in the same app can open every port of each other.
- The name has only `a-z`, `0-9` and `-`, and is not the name of a Flynn service
  (`controller`). Its first word is not one of the six or a short name of them:
  `postgres-`, `postgresql-`, `pg-`, `mysql-`, `mariadb-`, `redis-`, `mongodb-`,
  `mongo-`, `kafka-`, `clickhouse-`.

If all add-ons share one instance, the same rules hold for its app. The ports of
the six (3306, 5432, 6379, 8123, 8443, 9000, 9092, 9440, 16379, 27017) are open to apps on
every engine, so do not put an admin port on one of them. A release that is
running gets the name on its next deploy. During a cluster update the instance
can be reached when the controller and every host have the new version.

A plugin can only name its own variables. `plugin:install` and `plugin:update`
refuse a prefix that is not `FLYNN_<NAME>_`, a URL that is not named after the
engine (`AMQP_URL` for `FLYNN_RABBITMQ_`), and names that belong to Flynn
(`FLYNN_APP_*`), to one of the six engines, or to another installed plugin. A
plugin with the prefix of one of the six must have its type and its
`conventional`. The rule is the same with and without a `dashboard.resource`
block.

If an older Flynn installed such a plugin, its `env` block is ignored, and
`plugin:uninstall` still runs its hook. Of two installed plugins with the same
names the one that was installed first keeps them. It can be updated with these
names; the other one must take other names first.

An add-on that was created before the controller knew this block has no
URL in its resource record, so it cannot be attached: create a new one.

`expose` opts the type into `addons:expose` / `addons:unexpose`. Flynn can expose
only the six engines: `plugin:install` refuses the verb for a plugin with a
`prefix` of its own. `flynn apps:export` includes the data of such an engine if the
plugin has the [actions `export` and `import`](#data-in-an-app-export). Otherwise it
fails and says how to dump it, or leaves it out with `--skip-databases`. The route
port is the lowest free port in 10000–29999 unless `-p` is set inside that
window. The printed URL is the client URL on the node IP and that port, including when the add-on is
already exposed. The cluster firewall opens and closes that TCP route port on
every host (the existing 15-second route reconcile). This command does not
follow the job onto one node.

Attachment names (`--as ANALYTICS`, or the color `AMBER`) are stored on the
app as `flynn-addon-attachments`. `addons:detach` takes that name, or the
add-on NAME or ID of a resource the app is attached to (that removes every
attachment of it from the app), not the env var. `addons:destroy` takes the
add-on name and is owner-only. It asks the provider first; only after the
provider accepted does it unset the attachment env, on the owning app and on
every other attached app. Shared keys that another resource on the same app
still provides stay. PostgreSQL, MySQL and Redis refuse the destroy of an old primary
(409) while an app uses its name and a promoted follower serves it: the answer has the
`addons:attach` commands that give the app the URL of the new primary. A promote leaves two resources with the promoted
instance's name. Every command then refuses the name and prints both IDs with
what tells them apart, and takes the ID. While one of the two stays on an app,
destroying the other unsets nothing that the instance serves (a shared key such
as the ROLE takes the remaining resource's value). The last one also unsets every
`*_URL` that points at the instance. `addons:detach` of one of the two unsets
the variables with that resource's login, `DATABASE_URL` too, and leaves those
of the other. With no app selected it removes a resource no app uses
(`addons:create --unattached`).

Space form (`flynn addons create postgres`) stays an alias. `resource:*` is
gone.

## First-party catalog

`plugin:list --known` is the first-party catalog. Those names
(`redis`, `dashboard`, `enterprise`, …) are what
`flynn-host plugin:install <name>` resolves. A path, git URL,
`--github-org`, or `/etc/flynn/plugins.json` override can still point at a
different source. The public catalog is listed without talking to GitHub.
Private first-party plugins stay in `official-plugins.json` but
`plugin:list --known` prints them only when the current GitHub credentials
(`plugin:credentials`, `FLYNN_PLUGIN_GITHUB_TOKEN`, or `GITHUB_TOKEN`) can
read that repo — or when the repo is public.

The **enterprise** plugin (`../flynn-plugin-enterprise`) is in that catalog.
Install it with `flynn-host plugin:install enterprise`. After install it
advertises `http://enterprise.discoverd/`, which unlocks dashboard granular
RBAC, and serves **Cluster → Enterprise** pages (roles, OIDC or SAML 2.0 SSO, audit,
policy, license). Catalog CLI: `flynn enterprise org` / `team` / `list` (account-scoped) and
`flynn-host enterprise license` / `sso` / `roles` / `audit` / `policy`. Uninstalling it returns the cluster
to the four built-in app roles. On Flynn **hosted**, a paid billing plan that
includes `rbac` / `sso` / `audit` / `policy` also unlocks those features
(enterprise probes `http://billing.discoverd/entitlements`).
An expired `flynn-ent` key keeps working for a 14-day grace period. During
the grace period, and after it ends, the plugin's dashboard pages show a
warning banner and `flynn-host enterprise` / `license` print a warning.
The plugin pushes its policy to the controller (`PUT /cluster/policy`), and
the controller enforces it on new releases; see
[Apps → Cluster policy](apps.md#cluster-policy). Uninstalling the plugin
keeps the last pushed policy for a reinstall but stops enforcing it.
The plugin also copies the controller's audit log (`GET /cluster/audit`; see
[Security → Controller audit log](security.md#controller-audit-log)) into its
own every minute, exports it as CSV, POSTs new events to an optional signed
webhook, and applies an optional retention period to both copies
(`flynn-host enterprise audit-set`).
It stores `[redacted]` for the value of any field named like a secret in a
controller entry, and applies the same rule to what it shows, exports and
sends.
Organization and Enterprise account invites are emailed when an SMTP server
is set with `flynn-host enterprise mailer-set`.

## Private plugins

`private_plugins` in `official-plugins.json` are first-party plugins that exist
but are **not** installable with `flynn-host plugin:install <name>`.
`plugin:list --known` prints them only when this process can access that
GitHub repo (public, or private with a token that can read it). Without
access, the name is omitted from the list. Install from a path, private git
URL, or `/etc/flynn/plugins.json` override. That list is for Flynn’s hosted
control plane, not self-hosted OSS.

| Name | Path from `flynn/` | Notes |
|------|--------------------|--------|
| `billing` | `../flynn-plugin-billing` | Hosted Stripe billing, plans, dyno-hour metering, feature paywalls. **Cluster → Billing**. |

```text
sudo flynn-host plugin:install ../flynn-plugin-billing
```

Add `randy-girard/flynn-plugin-billing` to the Flynn repo **variable**
`PLUGIN_RELEASE_REPOS` so Flynn **Build and Release** fan-out queues this
plugin’s Build and Release workflow. The repo is private.

Self-hosted clusters without billing are not paywalled. GitHub and pipeline
plugin UIs are gated only when billing is installed, Stripe is configured, and
the subscribed plan does not include those feature ids.

Plugin HTTP APIs and CLIs should trust the Flynn cluster CA (or Let's Encrypt
on system routes) the same way `flynn` does. Do not document `--insecure` or
TLS skip-verify as the normal way to talk to plugin or controller endpoints.

## Local sibling checkouts

Development layout (relative to the Flynn repo):

| Alias | Path from `flynn/` | Provider (`flynn addons:create`) |
|-------|--------------------|----------------------------------|
| `postgres` | `../flynn-plugin-postgres` | `postgres` (tenant instances; not the platform appliance) |
| `redis` | `../flynn-plugin-redis` | `redis` |
| `mysql` / `mariadb` | `../flynn-plugin-mysql` | `mysql` |
| `mongodb` | `../flynn-plugin-mongodb` | `mongodb` |
| `kafka` | `../flynn-plugin-kafka` | `kafka` |
| `clickhouse` | `../flynn-plugin-clickhouse` | `clickhouse` |
| `dashboard` | `../flynn-plugin-dashboard` | (none; `kind: app`; Cluster → Settings shows workload placement and does not write it; workspace **Datastores** after a tenant database plugin is installed) |
| `discovery` | `../flynn-plugin-discovery` | (none; `kind: app`) |
| `www` | `../flynn-plugin-www` | (none; `kind: app`) |
| `otel` / `opentelemetry` | `../flynn-plugin-otel` | (none; `kind: app`) |
| `letsencrypt` / `acme` / `le` | `../flynn-plugin-letsencrypt` | (none; `kind: app`) |
| `scheduler` | `../flynn-plugin-scheduler` | (none; `kind: scheduler`) |
| `autoscale` | `../flynn-plugin-autoscale` | (none; `kind: app`; web dyno scale on CPU, memory, load, or response time; `flynn autoscale` / `autoscale:enable` / `autoscale:disable` / `autoscale:set` / `autoscale:info`) |
| `github` | `../flynn-plugin-github` | (none; `kind: app`; dashboard **Deploy** and **Cluster → GitHub**) |
| `pipeline` | `../flynn-plugin-pipeline` | (none; `kind: app`; dashboard **Pipelines** and app **Settings**; `flynn pipeline` / `pipeline:create` / `pipeline:add` / `pipeline:promote`; each pipeline has an owner account, only the owner or a cluster admin can change or delete it, adding or moving an app needs deploy access to that app, and promote needs read on the source and deploy on every target) |
| `blueprint` | `../flynn-plugin-blueprint` | (none; `kind: app`; dashboard **Blueprints**; `flynn blueprint` / `blueprint:create` / `blueprint:provision` / `blueprint:delete` applies `flynn-app.json` with `environments.blueprint` after databases and a data copy, then migrates and seeds before web scales. Each blueprint and environment has an owner account; the dashboard shows and changes them only for the owner or a cluster admin, `source_app` and `--copy-from` must be apps the user can see, and apps are created with the user's own token. `--branch` reuses a slug only for the same commit SHA. Add `randy-girard/flynn-plugin-blueprint` to `PLUGIN_RELEASE_REPOS` so Flynn release fan-out builds it.) |
| `enterprise` | `../flynn-plugin-enterprise` | (none; `kind: app`; **Cluster → Enterprise**; `flynn-host plugin:install enterprise`) |
| `billing` (private) | `../flynn-plugin-billing` | (none; `kind: app`; hosted only; **Cluster → Billing**; not in `plugin:install billing`) |
| `hosted` (group) | dashboard + enterprise + billing | Installs those three plugins and sets cluster tenancy mode to `hosted`. Public signup stays off. `billing` resolves only from `plugins.json` plus `plugin:credentials`. |

The **otel** exporter API (`GET`/`POST`/`DELETE /exporters`) requires the
cluster key. `flynn-host otel` sends it (HTTP Basic, empty username).
Collector `--auth` on `otel:add` is for the OTLP endpoint only.

The discovery plugin serves the `/clusters` API on the cluster. `POST /clusters` and `GET /.well-known/cluster` require `CONTROLLER_KEY` and fail closed when it is unset. They do not publish the join token on an unauthenticated request. The install ready hook writes `/etc/flynn/discovery-token` mode 0600 and does not print the token. Instance register/list require the cluster token as `Authorization: Bearer`. A public caller must register its own IP as the instance URL host; a hostname is refused. `flynn-host init --init-discovery` sends `CONTROLLER_KEY` on `POST /clusters`. `flynn-host init --discovery` and `flynn-host bootstrap --discovery` send that token as the bearer.

Override aliases and the GitHub org in `/etc/flynn/plugins.json` (see
[Production](#production)). `PLUGIN_REPO_ROOT` (default `..`) is the parent of
plugin checkouts that contain `flynn-plugin.json` (`flynn-plugin-*`). A local
checkout with `flynn-plugin.json` wins; if it is missing, the alias uses the
official catalog (then `flynn-plugin-<name>`).

From the Flynn checkout, on a cluster host:

```text
sudo flynn-host plugin:install ../flynn-plugin-postgres
sudo flynn-host plugin:install postgres
sudo flynn-host plugin:install ../flynn-plugin-redis
sudo flynn-host plugin:install redis
sudo flynn-host plugin:install ../flynn-plugin-dashboard
sudo flynn-host plugin:install ../flynn-plugin-discovery
sudo flynn-host plugin:install ../flynn-plugin-www
sudo flynn-host plugin:install ../flynn-plugin-otel
sudo flynn-host plugin:install ../flynn-plugin-scheduler
sudo flynn-host plugin:install ../flynn-plugin-autoscale
sudo flynn-host plugin:install ../flynn-plugin-github
sudo flynn-host plugin:install ../flynn-plugin-pipeline
sudo flynn-host plugin:install ../flynn-plugin-blueprint
sudo flynn-host plugin:install blueprint
sudo flynn-host plugin:install enterprise
sudo flynn-host plugin:install ../flynn-plugin-enterprise
sudo flynn-host plugin:install hosted
```

`plugin:install hosted` is a plugin group. It installs `dashboard`, `enterprise`,
and `billing`, then sets the cluster tenancy mode to `hosted`. It does not
turn on public signup. `billing` is private: the group install fails, and
names `billing`, if `plugins.json` does not point at that repo. Configure
`plugin:credentials` the same way as any other private GitHub clone. The
install does not skip a member it cannot resolve.

Resource providers may set **`provider.tenant_safe`**. The key goes inside
the `provider` object of `flynn-plugin.json`; a top-level `tenant_safe` is
ignored:

```json
"provider": {
  "name": "redis",
  "url": "http://redis-plugin.discoverd/clusters",
  "tenant_safe": true
}
```

The controller stores it on the provider. Install creates the provider with
the flag, and every later install or update sets the stored flag and the stored
URL to the manifest's values (`PUT /providers/:id`, cluster key only), so a change
in a new plugin release takes effect on update. That happens when the new release is
ready and has become the current one, so an update that fails or is interrupted before
leaves the old URL with the old release. The stored URL and flag stay, with a warning,
when another plugin has the same provider, or when the URL leads to another system app
or to the platform database. A controller that is older than this rule changes only the
flag. In `hosted` tenancy
mode, a non-operator can provision only providers with `tenant_safe` true,
and `GET /plugin-catalog` leaves the others out of that user's catalog.
`self_hosted` ignores the flag. Leave it false until the provider has
per-resource credentials and limits. The official Postgres, MariaDB, MongoDB,
Redis, Kafka, and ClickHouse providers set it.


Install reads `flynn-plugin.json` only. A `service_token` object mints
`env` with `scope` (`account:quota` or `acme:issue`) from the controller
signing key, then deletes every name in `strip` so that release does not
keep `CONTROLLER_KEY`. Update keeps the stored token only while it is valid
for that scope and more than 30 days from expiry; otherwise it mints a new
one, and it recomputes `auth_hash_env` from the current cluster key. Catalog plugins log that their jobs
receive `CONTROLLER_KEY`, `DISCOVERD_AUTH_KEY`, and access-token keys
(cluster-admin equivalent) and continue. Billing and ACME are the
exceptions: after install their releases have the service token instead. A third-party source (path, git
URL, or `--github-org` that is not Flynn's catalog) prompts on a TTY;
non-interactive installs must pass **`--yes`**. Manifest **`setup`** prompts run on a TTY
(or from `FLYNN_PLUGIN_SETUP_<ENV>` / `setup.default` / `setup.generate` when
stdin is not a TTY). **`resources`** attaches existing providers on first install.
Core Flynn plugins attach **`platform-postgres`** (the built-in appliance),
not the tenant **`postgres`** plugin. **`routes`** creates HTTP routes (`${CLUSTER_DOMAIN}`
is expanded). If cluster ACME is already enabled (`flynn-host letsencrypt:configure`
and `flynn-host letsencrypt:enable`), HTTP plugin routes get Let's Encrypt at install
automatically. Operators can also list HTTP routes and turn HTTPS on later with
`flynn -a <app> letsencrypt:list` and `flynn -a <app> letsencrypt:enable <hostname>`
(each command only sees and changes routes of that app; same as the old
`flynn route:add http --auto-tls` flag, which remains as a hidden alias). That covers the
dashboard plugin and any other HTTP plugin; Flynn does not special-case a
name. Set **`auto_tls`** on an HTTP route to request TLS even when you are
not passing `--auto-tls`: without ACME, install logs a warning and leaves
the route HTTP. Pass **`flynn-host plugin:install --auto-tls`** to fail if
ACME is not enabled.

After install, operators manage those routes with the same shape as
`flynn route`, scoped to the plugin:

```text
sudo flynn-host plugin:route dashboard
sudo flynn-host plugin:route dashboard add http --auto-tls
sudo flynn-host plugin:route dashboard add http --auto-tls dashboard.example.com
sudo flynn-host plugin:route dashboard update http/<id> --auto-tls
sudo flynn-host plugin:route redis add tcp --leader --domain redis.example.com --tls-mode passthrough
```

The **www** plugin also registers the cluster apex (`$CLUSTER_DOMAIN` with no
subdomain) so `https://flynncluster.com` and `https://www.flynncluster.com` can
serve the same homepage. Operators pick a different apex app with
`flynn-host domain:apex <app>`. See [Apps — cluster apex](apps.md#cluster-apex-root-domain).

`<plugin>` is the installed app name (or its `cli.command`). Flynn does not
special-case dashboard. Omit `<domain>` on `add http` when the plugin has
exactly one HTTP route (typical after install). `kind: app` system plugins
are not published on the user `flynn` CLI (no `flynn dashboard …`); operators
use `flynn-host plugin`. A `kind: app` plugin that should be a user command
sets `"cli": { "user": true }`. Resource-provider plugins stay on `flynn`
the same way as Redis. Installed plugin apps stay `flynn-system-app`; the
dashboard lists them for cluster administrators and keeps them hidden from
scoped collaborator tokens.
**`webhooks`** registers the same host endpoints as
`flynn-host webhooks:add` (URL/headers expand `${KEY}`; `secret_env` sets
`X-Flynn-Webhook-Secret` from generated release env). Optional **`hooks.install`**
runs after the app is deployed and the wait URL succeeds (or after routes when
there is no wait), for anything the manifest cannot express. Optional
**`hooks.ready`** runs after that so the plugin app can already be serving. GitHub installs
unpack **release assets only** (not a git checkout), so a declared hook must be
published next to `image.json`. GitHub asset names cannot contain slashes:
`script/install.sh` is uploaded as `script-install.sh` (basename `install.sh`
is also accepted). Install fails if the hook is declared but missing; it is
not skipped.

Uninstall reverses install without special-casing a plugin name:

```text
sudo flynn-host plugin:uninstall dashboard
sudo flynn-host plugin:uninstall redis
sudo flynn-host plugin:uninstall redis --force
```

It runs optional **`hooks.uninstall`**, removes host webhooks whose IDs were
created for that plugin, then deletes the plugin app. `DeleteApp` already
drops HTTP/TCP routes and exclusive resources. An exclusive
**platform-postgres** database (dashboard metrics and sessions) is only
dropped after you confirm on a TTY or pass `--yes`. Plugin **update**
never provisions a replacement database over an existing `DATABASE_URL`.
Resource-provider plugins refuse unless `--force` when any provider
resource is attached to another app or attached to no app at all (only
resources attached solely to the plugin app are ignored), and when the
resource list cannot be read. When the app is gone, uninstall deletes the
provider (`DELETE /providers/:id`, cluster key only). The provider stays, and the
output says why, while one of its resources exists (`--force`), when another plugin
has the same provider or its URL leads to another system app, and with an older
controller. The uninstall does not fail because of it. A declared uninstall hook that is
missing fails; if the original source cannot be resolved, uninstall logs a
warning and continues.

If `dist/image.json` (and layers) are missing, install runs that repo’s
`script/plugin-build` first. Already-built `dist/` is reused unless `--rebuild`.
`--no-build` fails instead of compiling. GitHub URL installs never build on the
cluster.

On macOS, `script/plugin-build` uses Docker Desktop (linux/amd64). Vagrant
cluster nodes are not the image builder: smoke builds on the laptop if needed,
syncs plugin checkouts (`flynn-plugin-*`) into `/opt/flynn-plugins/`, then
runs `flynn-host plugin:install` on node1. Default `PLUGIN_SMOKE_APPS` is
`redis mysql mongodb kafka clickhouse dashboard www discovery otel scheduler pipeline blueprint` (matches `script/vagrant/suite.sh`; Let's Encrypt is omitted because Vagrant has no ACME; tenant `postgres` is a catalog plugin but is not in that default list). Smoke starts a dummy OTLP/HTTP
listener on the host (`:14318`) so the otel plugin has something to POST
`/v1/metrics` to; it is not a real collector.

After install, `flynn`, `flynn --help`, and `flynn help` against that cluster
list **resource-provider** and **scheduler** plugin **parent** commands under a **Plugins:**
section (from the manifest stored on the plugin app, not a compiled-in `flynn`
handler). Nested plugin verbs (`redis:dump`, `kafka:topics:create`) show up on
`flynn help <plugin>` / `flynn <plugin> --help`, not on the root list. `kind: app`
system plugins are installed and listed by `flynn plugin:list`
but do not add a user `flynn` command unless they set `cli.user`. `flynn
addons:create <provider>` works for `kind: resource-provider`. After the scheduler plugin
is installed, add it to an app from dashboard Resources (**Provision resource** →
Scheduler) or by creating a job (`flynn -a <app> scheduler:add`). Then
`flynn -a <app> scheduler` lists, adds, and removes cron/interval
jobs for that app, 100 at most. Installing the plugin does not put Scheduler on every app. Each scheduled occurrence is claimed so only one scheduler
replica fires it, even when more than one web process is running. The shortest interval is one minute. A run
that could not be started is tried again for up to 10 minutes. While the run before is still active, a run is skipped,
unless the job was added with `--allow-overlap`. The jobs of a deleted app are removed. Upgrade smoke
schedules `echo scheduler-smoke` every minute on
the uploaded `upgrade-smoke` app and waits for `last_run_at` / `last_job_id`.
After the autoscale plugin is installed, `flynn -a <app> autoscale` shows the
web-dyno policy. `autoscale:enable` turns it on, `autoscale:disable` turns it
off, and `autoscale:set` changes min, max, metric, threshold, window, and cooldown.
Only `web` and `*-web` process types move. The trigger is a web-instance metric
(CPU, memory, host load, or response p50/p95/p99; response p95 is the default).
The formation scales up by one when that metric stays above the threshold for
the window, and down by one when it stays at or below. Minimum is 1.
The window counts only fresh readings: after a metrics gap, a sample from
before the gap does not stand in for the window, and the window must hold at
least half the 15-second polls that fit in it before it can trigger a step.
A manual scale is applied
immediately; the next autoscaler decision still enforces min and max and does
not undo a manual change during cooldown. Scale-up stops inside the controller
formation PUT, at the account quota when the app has an owner and a real limit,
and at `runtime:max-processes` for a self-hosted app or an app with no owner.
A nil limit is unlimited. `flynn-host runtime:max-processes unlimited` clears
the per-type cap. An empty owner is not a refusal. A refused scale-up leaves
the count, records a decision, and waits for cooldown. A scale-down that
shrinks the account totals still succeeds when the account is already over
its quota. One app's controller error does not stop the loop for the other
apps, and a policy whose app was deleted (controller 404 for the app) is turned
off. The plugin runs one web process. `flynn-host plugin:uninstall autoscale`
stops the loop and leaves formations where they are.

```text
flynn plugin:list
flynn plugin:list --check
flynn plugin:list --known
sudo flynn-host plugin:list
sudo flynn-host plugin:list --check
sudo flynn-host plugin:list --known
```

`plugin:list` prints the installed `VERSION` (the GitHub tag stamped at install). `--check` asks GitHub for the highest tag compatible with this Flynn release and adds `UPDATE` (that tag) and `STATUS` (`current`, `update`, or `-` when the plugin has no GitHub source). Plugins with `STATUS=update` can be upgraded with `flynn-host plugin:update <name>` or `flynn-host plugin:update-all`. `--known` is the first-party catalog `plugin:install <name>` resolves (including `enterprise`). Private first-party plugins such as `billing` stay in that JSON but appear in `--known` only when GitHub credentials can read the private repo.

## User CLI

The `flynn` binary does not ship Redis (or other extracted plugin) commands.
Those commands appear only after `flynn-host plugin:install` stamps
`flynn-plugin-cli` metadata on the plugin app.

`flynn-plugin.json` `cli` holds:

- `command` / `usage` — name and one-liner for `flynn help`
- `doc` — full docopt usage for leaf `flynn help <command>:<action>` and argv parsing.
  Two subcommands may use one long option in different forms (a flag for
  `github:connect --auto-deploy`, a value for `github:set --auto-deploy=<on|off>`):
  declare both under `Options:` and the CLI parses each subcommand with only its
  own usage lines and the matching declaration
- `actions` — how each subcommand runs
- `actions[].args` — cluster job argv in the plugin/resource image
- `actions[].append` — an argument or an option of the usage, such as `<database>`
  or `--runtime`. The job gets its value after `args`, without the name of the
  option. `--auto-failover` and `--force` need none: the CLI always passes them on.
  The `follow` action of a database plugin needs `"append": "--runtime"`. Without
  it `flynn` refuses the option, because the follower would get the size of its
  leader
- `actions[].flynn` — built-in laptop command scoped to the plugin app
  (`flynn redis` job CLIs stay on the user CLI; HTTP plugins that need
  Flynn’s route CLI on a cluster host use
  `flynn-host plugin:route <name> add http --auto-tls`).
  A `kind: app` plugin only appears on `flynn help` when `"user": true`.
- `scope` — `app` (default; honours `flynn -a` / `-r`), `account` (stays on
  `flynn`, rejects `-a` / `-r`), or `cluster` (served by `flynn-host` under the
  same command name). The legacy `cluster: true` flag is treated as
  `scope: cluster` when `scope` is omitted.
- `passthrough` — append the user argv after the plugin command (nested CLIs).
  A `restore [<resource>] [<timestamp>]` action uses it too and reads the backup
  with `tenantbackup.RestoreTimestamp`, not `"append": "<timestamp>"`: an older
  `flynn` CLI loses the timestamp after a resource name, and the newest backup
  would be restored
- `release_env` — copy the appliance release env into the job (TLS material).
  The controller honours it only for a cluster admin on a plugin job; a
  tenant's job never gets another app's release env
- `job_token` (on `cli`) — the plugin API accepts plugin CLI jobs through the
  controller (see [Plugin CLI jobs](#plugin-cli-jobs)). Without it the
  `/bin/flynn-*-api task` and owned actions, and every app action of a plugin
  without `resource_env` (scheduler, autoscale, github, `pipeline:promote`),
  keep the operator path: the CLI reads the plugin release and copies its key
  (and its env for `release_env`), which a tenant cannot do
- `account_api` (on `cli`) — the plugin's API runs the `account` actions itself,
  for the user who calls (see [Account commands](#account-commands)). Without it
  they run as a job on the plugin's own app and need a cluster admin
- `image_version` (top level, an integer) — the version of what this plugin's
  image offers to the actions that run in a resource's image. The installer
  stamps it on the image artifact as `flynn.plugin.image_version`. Bump it
  with the image change a client tool or script needs (it describes the
  image, so bump it only together with a change to the image). Set it to 1 in
  the first version of a plugin: an image without it counts as older than any
  minimum, so the first `min_image_version` would refuse every resource
- `actions[].min_image_version` — the oldest `image_version` an action that
  runs in a resource's image needs (see [Resource image versions](#resource-image-versions)).
  Allowed only on such actions (not `owned`, `flynn`, `account` or `cluster`
  actions, which run in the plugin's current image) and at most the
  manifest's `image_version`

`flynn` and `args` are mutually exclusive on one action. Web system plugins
should not ship a user `flynn` command; operators manage HTTP/TCP routes with
`flynn-host plugin:route <name>`. Set `"user": true` only for a `kind: app`
plugin that is meant for app developers the same way as a resource provider.

Sirenia appliances may set `app.strategy`, `app.scale` (use `0` for the data
process until first provision), and `generate_env` (random secrets such as
`MYSQL_PWD`, preserved across plugin upgrades).

An update keeps every env key of the previous release that the new manifest does not
set. `remove_env` names the keys of an earlier version that have to go:

```json
"remove_env": ["DB_PWD", "DB_HOST", "SIRENIA_PROCESS"]
```

A key that the manifest also sets is an error, and so is one that the installer sets
(`CONTROLLER_KEY` and the other keys of the cluster, `DATABASE_URL`, `PG*`, the service
token). When the new manifest has no sirenia
process (no `app.strategy: sirenia` and no `SIRENIA_PROCESS`), a successful update also
changes the app's strategy from `sirenia` to the one of the manifest, or `all-at-once`.
The controller deploys no `sirenia` app without a database process, so `env:set` would
fail.

The update keeps both the keys and the strategy while a process that the new manifest
does not have is in use: a formation asks for it, a job runs it, or it has a volume that
is not decommissioned. It also keeps them when the controller cannot tell. The output
says which one it was, and the next `plugin:update` looks again. The update still stops a
removed process that runs, because the new release does not have it; its volumes stay. To give up the data of
the removed process, use `flynn -a <plugin app> volume:decommission <id>`, and then run
`plugin:update` again.

A `flynn-host` from before `remove_env` ignores it and keeps the keys and the strategy.
The first update with a newer one removes them. After an update back to the old plugin
version, that version gets new values for its `generate_env` keys; the app keeps the
strategy `all-at-once`.

The laptop never executes plugin binaries. With the user’s existing controller
credentials, `flynn redis …` asks the controller to run a job on the user's app
with argv from the stored spec. The CLI names the plugin and, for a client
tool such as `redis-cli`, `psql` or a dump, the attached resource
(`"plugin": {"plugin": "redis-plugin", "resource": "redis-..."}` on
`POST /apps/:id/jobs`); the controller checks that the resource is that
plugin's and attached to the app and runs the job in the resource's current
release. The CLI does not read a system app's release for these, so a tenant
can run them. An action whose templates read `${resource.ENV}` (an appliance
key) still reads the resource release and needs an operator; the bundled
plugins have none left (`redis:restore` and `clickhouse:databases` moved to
plugin API routes that use the appliance key server side, NEW-90). Templates
allow `${app.ENV}`, `${resource}`, `${resource.ENV}`, and
`${app.ENV|leader.${resource}.discoverd}`; env values are inserted once and not
re-expanded.

### Data in an app export

`flynn apps:export` and `flynn apps:import` run two actions of the plugin's CLI, if
it has both:

```json
{"name": "export", "args": ["/bin/flynn-example-api", "task", "export", "${resource}"],
 "env": {"DATABASE_URL": "${app.DATABASE_URL}"}, "stdout_file": "<file>", "scope": "app"},
{"name": "import", "args": ["/bin/flynn-example-api", "task", "import", "${resource}"],
 "env": {"DATABASE_URL": "${app.DATABASE_URL}"}, "stdin_file": "<file>", "scope": "app"}
```

- `export` writes everything in the resource to stdout, or fails. Its stderr is the
  reason that the user reads. It must also fail for what `import` could not load
  with the login of a new resource: the user finds that out when the source is gone.
  Flynn does not run it for a follower (the variable `<resource_env>_ROLE` is
  `follower`).
- `import` loads that from stdin into a new resource. It waits until the instance
  answers, and it runs once. It must refuse a resource that has data.
- A line on stderr that starts with `WARNING: ` is shown to the user when the action
  worked. Say there what is left out, such as the users of a database.
- Use the login of the app, as above, and no route of the plugin's API: then the
  actions cannot read or write more than the app can.
- `/tmp` of a job is small and in memory. With `"data": true` the job has a volume
  at `/data`, of 20 GiB unless the host has another default.
- Leave them out of the usage text. They are not commands of their own.

`tenantbackup.Stream` does this for an engine with several databases.

### Resource image versions

A resource keeps the image it was created with until `<plugin>:maintenance`
moves it to the plugin's current image, but its CLI actions come from the
plugin's current manifest. A client tool or script that runs in the
resource's image can therefore be newer than that image (NEW-54: an older
`flynn-mongodb-api` started its server on an unknown console subcommand and
the job hung; an older `flynn-clickhouse-cli` still put the password on the
argv). Such an action sets `min_image_version`. The CLI sends the action's name
with the job (`"plugin": {"plugin": ..., "resource": ..., "action": "client",
"min_image_version": 1}`), and the controller takes the minimum from the
plugin's stored manifest (or the one in the request, if that is higher). The
action in the request decides which minimum that is: the check spares users a
job that cannot work, it is not an access check.
The controller reads the image the resource runs now (its current release's
first artifact) and, when that image's `flynn.plugin.image_version` is lower
or missing (installed before image versions), refuses the job with `412
precondition_failed` before anything starts (detail: `field`
`plugin.min_image_version`, `resource`, `image_version` when known,
`min_image_version`). The CLI prints:

```text
clickhouse:cli needs a newer clickhouse image: clickhouse-lake-41016 runs an image that records no image version (installed before image versions); this needs image version 1 or newer.
To upgrade the resource, run `flynn -a shop clickhouse:maintenance clickhouse-lake-41016` to move it to the plugin's current image, then try again (an operator can also run `flynn-host clickhouse:maintenance clickhouse-lake-41016`)
```

An action without `min_image_version` runs on any image, whatever it records.
Plugin API tasks are not affected: they run in the plugin's current image.
The legacy operator path (an action that reads `${resource.ENV}`) makes the
same check in the CLI. An older controller ignores the field and runs the job.

An older `flynn` CLI sends no action name (before NEW-97), no minimum (before
NEW-54), or the resource's release id instead of the plugin (before NEW-44).
The controller then compares the job's argv with the `args` in the stored
manifest: every CLI builds its argv from them. For a passthrough action it also
looks at the action's name after them. If two actions fit equally, the higher
minimum counts, so give actions with different minimums different `args`. The
refusal then also says which `maintenance` command to run, because an older CLI
does not add it. The controller cannot recognize an action in a command of the
user's own (`sh -c "/bin/flynn-clickhouse-cli ..."`). By release id it checks
only an instance that is attached to the app, and not a job that brings its own
artifacts.

A tenant can see that a resource needs maintenance before an action is refused.
`redis:info`, `mysql:info`, `pg:info` and `kafka:info` print an `image` line, and
the Overview page of all six datastore plugins says the same: `1 (current)`,
`1 (needs maintenance)` or `unversioned (needs maintenance)`. `GET /version` has
it for each resource, next to the engine `version`: `plugin_image_version` (left
out when the image records none) and `needs_maintenance`. The `image_version` at
the top of that answer is something else, the engine version that the plugin
ships. A resource needs maintenance when it runs another image than the plugin's
current one, or lacks something that maintenance adds, or when an upgrade stopped
before all its Kafka brokers or ClickHouse nodes were on the new image. What
cannot be read is `-`, and left out of `GET /version`.
The card of the plugin (`/dashboard/card`) has the names of the app's instances that
need it in the detail `needs_maintenance`, with commas in between, and the command in
`maintenance`. The dashboard shows both on the Resources tab.

Every resource-provider plugin (Postgres, Redis, MariaDB, MongoDB, Kafka,
ClickHouse) publishes the same `doc`/`actions` contract. Those commands stay
hidden on `flynn help` until the matching plugin is installed on the cluster.

## Dashboard addon pages

The dashboard plugin is a host/shell. When it has an access-token signing
key it reads each subscribed app's controller events with an `events:read`
token. See [Security](security.md). Plugin UIs live on each plugin’s
cluster-level `web` process (Heroku add-on style): the dashboard shows a
resource card, and opening it renders pages the plugin serves. While an app
deploy is in progress, the app page shows a banner on every tab and the Deploy
tab polls deployer status (`running` / `pending`, including `git push`). Deleting
an app from Settings returns to Apps immediately without listing that app
(controller `DeleteApp` only queues `app_deletion`). Settings lists each HTTP
route's in-flight cap (512 when the API omits it). Changing that number updates
every HTTP route of the app. After any
tenant datastore plugin is installed, Workspace also lists **Datastores**
(cluster-wide database resources, with Add to provision onto an existing app).

`flynn-plugin.json` may include a `dashboard` block. Install stamps it on the
plugin app as `flynn-plugin-dashboard` meta (and inside `flynn-plugin-record`)
so the dashboard discovers capabilities from the cluster catalog, not a
compiled-in list.

```json
{
  "dashboard": {
    "base_url": "http://redis.discoverd/dashboard",
    "surfaces": ["app.resources"],
    "card": {
      "title": "Redis",
      "description": "In-memory cache and datastore",
      "icon": "redis"
    },
    "routes": [
      {"path": "/", "title": "Overview"},
      {"path": "/console", "title": "Console"},
      {"path": "/backup", "title": "Backup"},
      {"path": "/metrics", "title": "Metrics"}
    ]
  }
}
```

- `base_url` is a discoverd HTTP URL. The dashboard reverse-proxies it at
  `/api/plugin-ui/:plugin/...` (Resources, Deploy, and Cluster mounts) and does
  not give the browser `CONTROLLER_KEY`.
- Every proxied request carries a short-lived ES256 SSO token (`iss=flynn-dashboard`,
  `aud=flynn-plugin-ui`, `exp`, `kid`, and `plugin` set to the plugin the request
  is for). Plugins verify it with `github.com/randy-girard/flynn/pkg/pluginui`
  (`NewVerifier(jwksURL, "<plugin>")`): the signature, `kid`, `iss`, `aud`, a
  required `exp` and `plugin` must all match, so a token handed to one plugin
  is refused by every other. JWKS keys are cached for five minutes (3 second
  fetch timeout). Write routes use `pluginui.RequireWrite` / `CanWrite`, which
  deny a session with no permissions. A datastore dump
  (`/dashboard/api/dump`) is POST only and needs `app:resources:write`; GET
  gets 405, so a link or prefetch cannot start one. The dashboard has always minted all of
  these claims, so a plugin that enforces them works with any dashboard
  version and a new dashboard works with older plugins; the order of
  dashboard and plugin updates does not matter.
  `pluginui.ServeDump` streams a dump download. When the dump fails halfway it
  logs the reason and breaks the connection, so the browser does not keep a
  short file. `pluginui.ServeDumpOr` is the same for the form of a plugin page:
  an error before the first byte gets the page again, with the reason.
  `pluginui.ReadDumpUpload` with `pluginui.MaxDumpUpload` (512 MiB)
  reads a whole upload to a file in `/tmp` before the restore starts, and
  answers a larger one with 413. The dashboard proxy passes a dump and the file
  of `api/restore` on while they arrive; for other routes it takes up to 16 MiB
  of request body. `/tmp` in a job is memory and counts against its limit, so
  give the API process a volume there:
  `"volumes": [{"path": "/tmp", "delete_on_stop": true}]`. An update of a
  plugin that runs a process with a data volume stops the old jobs first. A
  volume that is deleted with its job does not count, so an API with two jobs
  keeps serving. The postgres, mysql, mongodb, clickhouse and redis plugins use
  these helpers.
  The Kafka API has the same volume.
- The dashboard shows a plugin page without its scripts: it removes `<script>`,
  `on…` attributes and script addresses, and the proxy forbids scripts on the
  dashboard's origin. To ask before an action, put the question in
  `data-confirm` on the form, the submit button or the link; the dashboard asks
  it. A name in that attribute needs HTML escaping only. A plugin page that is
  opened by itself sends no form.
- `surfaces` is one or more of `app.resources` (Resources tab card),
  `app.deploy` (Deploy tab mount), `cluster.settings`, or `cluster.nav`.
  GitHub-style integrations use deploy/settings, not a Resources card.
- The plugin authenticates a short-lived dashboard SSO JWT (ES256, JWKS at
  `http://dashboard.discoverd/.well-known/jwks.json`) that carries app id,
  user, and permissions.
- `cluster.nav` pages get app id `cluster` for every signed-in user. Only
  cluster-wide users get `*` in permissions, so admin-only pages must check
  for `*`, not just app id `cluster`. `cluster.settings` is already limited
  to cluster-wide users by the dashboard.
- The dashboard takes markup out of a plugin page and shows it with its own
  styles. It keeps structure, tables, form fields, simple SVG, and `class`,
  `style`, `data-*` and `aria-*` attributes. Scripts, style sheets, event-handler
  attributes, frames, `javascript:` links and pictures from other sites are
  dropped. For a question before a form is sent, use
  `data-confirm="Delete this role?"` on the form or its button (an inline
  `onsubmit="return confirm('…')"` is read as the same). Forms, `data-name-check`
  and `data-provision-advance` may only name paths of the plugin itself; use
  relative ones.
- All plugin pages share one stylesheet and one set of buttons, in
  `github.com/randy-girard/flynn/pkg/pluginui`. Put `pluginui.Style()` in the
  head of the page, not a copy of the CSS. `pluginui.AddLink` opens the page or
  side panel that adds something, `pluginui.SubmitButton` sends a form, and
  `pluginui.Toolbar(left, actions...)` is the head of a section with its actions
  at the top right. What adds something is called `Add <thing>` on the button, in
  the title of the panel and on its submit button. It and what sends a side panel is
  `btn btn-primary btn-sm`; `pluginui.Button` makes the other small buttons.
  `pluginui.Failed(task, started, reason)` tells at the top of a page that a task in
  the background failed: no answer to a request told the user. A `<button>` without a class has no style in the dashboard. In a test,
  `pluginuitest.CheckButtons(t, page, "Add follower")` checks a rendered page.
- `CheckButtons` refuses a button that only a script of the page uses: a
  `<button type="button">`, and an `onclick` on what has no link or submit button in it.
  The dashboard drops the script, so the button would do nothing. Send a form, or make it
  a link. The dashboard has its own scripts for a rich select (`data-rich-select`), for
  rows of variables (`data-env-add`, `data-env-remove`) and for the ports of a graph.
- `pluginui.Select` is a list whose options have a description, for one value or for more,
  and the user can add a value if `Add` is set. A page that a browser also opens by itself
  needs `pluginui.SelectScript()` at its end.
- A route that gets a form of a page (`pluginui.FromPage`) answers with the page, and
  `pluginui.Notice` says on it what was done or why not. Others get JSON.
  `tenantbackup.Page` is the page "Backup" of a plugin whose backups are in the object
  storage. `pluginui.DumpForms` are the two forms of a plugin whose dump is a file. The
  dashboard sends the file of a form with `enctype="multipart/form-data"`, and saves an
  answer of `api/dump` or `api/restore` that is an attachment.
- `CheckButtons` also checks the forms of the page, because a browser says nothing
  about these faults. Each submit button is in a form or names one with the attribute
  `form`. Each field with a name belongs to a form. No form is inside of another one:
  a browser ends the outer form where the inner one ends and does not send the later
  fields. `pluginuitest.Sent(t, page, "policy-form")` returns what a browser sends, so
  a test can change one field and send the form. A handler must not take a missing
  field for an empty one when empty allows more.
- Write a question that contains a name with `pluginui.Confirm`, not with
  `html.EscapeString` inside of `confirm('…')`: the name `bob's` ends that text, so
  nobody is asked, and the rest of the name runs as a script.
- Uninstalled plugins do not appear as a broken iframe; the dashboard shows
  an install hint (`sudo flynn-host plugin:install <name>`).
- Datastore plugins emit **per-app resource metrics as events** (app id,
  resource id, timestamp, series) once a minute on the minute boundary, not
  only when someone opens the Metrics page. Each sample goes to every app the
  resource is attached to, keyed by the controller resource id. The dashboard
  stores at most one sample per app, plugin, resource, and minute on
  `POST /webhooks/plugin-metrics` (canonical plugin names `postgres`, `redis`,
  and `mysql`) so a plugin Metrics page can chart that app’s resource and the
  Alerts catalog can threshold the same keys. Counters such as `xact_commit`
  are charted as change per minute. The plugins expose live diagnostics plus
  slow queries/commands at `/dashboard/api/diagnostics`. Metric names belong
  in the plugin README so alerts can hook them. The dashboard Alerts catalog
  lists Redis and Postgres series only when that plugin is installed; those
  add-on Metrics pages use the same timeframe, chart rules, and **Add alert**
  control as app metrics, with Slow commands / Slow queries on a sibling tab
  (Redis `SLOWLOG`, Postgres `pg_stat_statements`, MySQL `performance_schema`
  statement digests).
- Every data source page shows its tabs in one order, whatever order the
  manifest `routes` use: Overview, Metrics, Slow queries, Databases, Users,
  plugin-specific pages (Kafka topics, consumer groups), Backup, Followers,
  Settings. Followers apply to Postgres, MySQL, and Redis only. MongoDB,
  ClickHouse, and Kafka have no followers: each resource is one cluster whose
  node count changes with `flynn mongodb:scale` (1–7), `flynn clickhouse:scale`
  (1–9), or `flynn kafka:scale` (1–9). `flynn-host mongodb:availability system`
  (and `kafka:availability`, `clickhouse:availability`) grows each resource one
  member at a time up to three when three hosts are registered. `manual` leaves
  scale to the operator. Hosted and self-hosted use the same path. Scale-down
  drains the node first; a down member rejoins on its existing volume when the
  host returns. Their
  topology changes appear as events `P19` (node added), `P20` (node removed),
  and `P21` (node rejoined); MongoDB adds `P22` (primary elected) and Kafka
  adds `P22` (active controller changed) and `P24` (the broker of a destroyed
  resource could not be removed yet). Their pages show Overview (with
  Nodes or Brokers), Metrics, Databases or Topics/Groups, Users (MongoDB
  only), and Backup.
- Metrics charts mark each deployment with a dashed line. Hovering the line
  shows the deploy (app, time, status, Code/Config type, short release id),
  and clicking it opens that release's page in the app.

### Datastore pages (`dashboard.resource`)

The dashboard draws the pages of a datastore itself: Overview, Databases, Users,
Followers or Scale, Backup, Metrics, Settings. What it says and offers there
comes from the `resource` block, so a new datastore plugin needs no change in
the dashboard. The names come from the rest of the manifest. With a `resource`
block these fields have rules of their own:

| Field | Rule |
|---|---|
| `name` | The name of the engine. Lower-case letters, digits and `-`, as for `addon.type`, `addon.provider` and `addon.aliases`, which are other names for it. |
| `dashboard.card.title` | The title on the pages. One line, and not the title of another engine. |
| `addon.env.prefix` | Required. The rule for the name is in [Add-on types](#add-on-types). |
| `addon.env.conventional` | Required. The rule for the name is in [Add-on types](#add-on-types). |

Attach and detach use `env.instance` and `env.client` of this block too, unless
`addon.env` has its own.

```json
{
  "dashboard": {
    "base_url": "http://rabbitmq-plugin.discoverd/dashboard",
    "surfaces": ["app.resources"],
    "card": {"title": "RabbitMQ", "description": "One RabbitMQ cluster per resource"},
    "routes": [
      {"path": "/", "title": "Overview"},
      {"path": "/exchanges", "title": "Exchanges"}
    ],
    "resource": {
      "noun": "queue server",
      "description": "RabbitMQ queues for this app.",
      "sizes": "RabbitMQ instance sizes",
      "env": {
        "instance": ["FLYNN_RABBITMQ"],
        "user": "RABBITMQ_USER",
        "host": "RABBITMQ_HOST",
        "client": ["FLYNN_RABBITMQ_TRUSTED_CERT"]
      },
      "commands": {"connect": "rabbitmq shell {instance}"},
      "sections": ["users"],
      "scale": {"field": "nodes", "noun": "node", "path": "/clusters/{instance}/scale", "count_key": "nodes"},
      "metrics": {
        "overview": ["queue_length", "nodes"],
        "alert": "queue_length",
        "alerts": [{"key": "queue_length", "label": "Queue length", "description": "Messages that wait"}]
      }
    }
  }
}
```

| Field | Meaning |
|---|---|
| `noun`, `description` | Required. The noun follows the title, as in "Delete RabbitMQ queue server". |
| `sizes` | One line for this engine on the cluster's database runtimes page. An engine without it is not on that page. |
| `env.instance` | Required. Names of variables with the instance name, all with `FLYNN_`, the current one first. |
| `env.database`, `user`, `host` | Variables with the database, the user and the host. The pages show their values. So a name for an address or a secret is refused (`..._URL`, `..._PASSWORD`, `..._KEY` and the like). |
| `env.client` | Variables that are copied to the app with the URL, such as certificates. Each must start with `addon.env.prefix` or an `env.instance` name. |
| `env.legacy_prefix` | Old start of the variable names, when it is not `prefix` without `FLYNN_`. |
| `env.overview` | URL variables on the Overview page. Without it the page shows all of them. |
| `commands` | `connect` is required; `dump`, `restore` and `backups` are optional. Each is what follows `flynn -a <app>`. The last word may be `{instance}`. |
| `sections` | Pages drawn from the JSON API of the plugin: `databases`, `users`, `followers`, `topics`, `groups`. Other names are ignored. |
| `create_databases` | One server has many databases and a user can add one. |
| `user_roles` | Roles for a new database user, the default first: `[{"name": "monitor", "description": "See the queues."}]`. |
| `attach_existing` | **Attach existing** offers instances of this engine from other apps. |
| `backup` | Adds the Backup page. `file` is the name of the download. With `scheduled` the page lists backups by time. `note` is a line of help. |
| `scale` | Adds the Scale page. The dashboard posts `{"<field>": n}` to `path` below `base_url`, and reads the current count from the metric `count_key`. See [Scale](#scale-dashboardresourcescale). |
| `slow_queries` | Adds a page for `/dashboard/api/diagnostics`: `title`, `empty`, and `source` and `otherwise` for the line that says where the rows come from. |
| `metrics` | `overview` is the order of the values on the Overview page, `alerts` are the series an alert can watch, `alert` is the one a new alert starts with, `empty` is the text without samples. |

A tab in `routes` that the dashboard does not draw, such as `/exchanges`, shows
the plugin's own page. All values are plain text or names: a text is one line of
at most 500 bytes, a list has at most 64 entries, and `path` cannot leave the
plugin. `plugin:install` refuses a wrong value.

The block is optional, and the order of updates does not matter. The dashboard
has its own copy for the six older engines (PostgreSQL, Redis, MySQL, MongoDB,
Kafka, ClickHouse) and uses it for an installed plugin without the block. A new
engine needs the block, a Flynn version that knows it (an older one drops it at
install) and a dashboard version that reads it.

The dashboard checks a block again, against the other engines on the cluster and
the six it knows. It does not use a block that has

- the name, an alias or the title of another engine,
- a prefix that starts with another engine's prefix, or the other way round,
- a variable of another engine in `env.database`, `user`, `host`, `client`,
  `overview` or `legacy_prefix`, such as `REDIS_HOST`. Only
  `addon.env.conventional` may be the same, as `DATABASE_URL` is for three engines.

Of two new plugins that claim the same, the first by name keeps its pages. The
other one shows only the pages it draws itself, and no page says why. The log of
the dashboard does (`flynn -a dashboard log`):
`plugin "zoo": dashboard.resource is not used: variables FLYNN_FOO_* belong to foo`.
A page reads the variables of a resource only for the resource's own engine.

#### Scale (`dashboard.resource.scale`)

With `base_url` `http://rabbitmq-plugin.discoverd/dashboard` and `path`
`/clusters/{instance}/scale` the dashboard calls
`/dashboard/clusters/<instance>/scale` on the plugin, with the user's session. It
does not call a route at the root: those take the plugin's key and know no tenant.
The plugin checks the session, that it has `app:resources:write`, and that the
instance is attached to the session's app. An instance of another app and one that
does not exist get the same 404. When the controller does not answer, the plugin
answers 503: the page takes a 404 for the end of the scale.

Every app that has the instance attached can read how a scale goes and can scale
it, not only the app that owns it. That includes a scale that deletes something.
The scale commands of the CLI have the same rule.

The dashboard's proxy waits 30 seconds, and a scale takes minutes. So the plugin
answers before the work starts, and `GET` on the same path tells how it goes:

| Request | Answer |
|---|---|
| `POST {"nodes": 3}` | 202 `{"state": "running", "nodes": 3, "previous": 1, "warning": "..."}`, or 4xx `{"error": "..."}` |
| `POST`, when the scale would delete something | 409 `{"error": "...", "can_force": true, "confirm": "<hash>"}`. The page shows the text and asks. |
| `POST {"nodes": 3, "force": true, "confirm": "<hash>"}` | The user has agreed to that text: 202. When something else would be deleted by now, another 409 with another `confirm`, and the page asks again. |
| `GET` | `{"state": "running", "nodes": 3, ...}`, then `done`, or `failed` with `error`. Both have `ended`, a time in RFC 3339. `failed` can have `can_force` and `confirm` too, when the plugin needed longer than its answer to POST could wait. `""` when there was no scale. |

`confirm` is a hash of what would be deleted. An older dashboard does not send it
back, so it shows the text of the 409 and does not scale: update the dashboard
plugin. An older plugin has no `confirm`, and takes `"force": true` for whatever
would be deleted.

The next scale starts when `GET` has the end of the last one. The page stops asking
when the session has ended or the user may not see the app any more, and says that
the scale may still run.

`pkg/pluginkit/dashscale` in Flynn does this, and `pluginkittest.DashScale` calls
the path of `flynn-plugin.json` in a plugin's tests. A plugin that answers POST
with 200 when it is done works too, for as long as it needs less than 30 seconds.

Tenant Postgres is `flynn-plugin-postgres` and stamps its own `dashboard`
block (`base_url` on `postgres-plugin.discoverd`). The dashboard also keeps a
first-party module for the **platform** `platform-postgres` appliance (system
apps only). Uninstalled tenant Postgres shows the same install hint as other
plugins (`sudo flynn-host plugin:install postgres`).

### Resource metrics line

A resource instance job reports engine samples through flynn-host instead of
writing its own log line. The plugin API sets `FLYNN_METRICS_PORT` on the
instance release, and the instance serves `GET /metrics/log` on that port with
one `text/plain` line of fields:

```text
flynn-postgres source=postgresql-swamp-20980 addon=d656964b37dc4e69 sample#service-available=1 sample#tables=11
```

On every minute boundary flynn-host reads that line (2 s timeout) and writes a
single system line to the job's log: the container `metrics` fields followed
by the plugin fields. If the request fails, the line has container fields
only. Postgres, Redis, and MySQL use the `flynn-postgres`, `flynn-redis`, and
`flynn-mysql` prefixes.

MongoDB, ClickHouse, and Kafka instance jobs also serve `GET /metrics/log` on
`FLYNN_METRICS_PORT=9180`; an unreachable MongoDB or Kafka node reports
`service_available=0 errors=1`. Their series are listed in
[MongoDB](databases/mongodb.md#metrics), [ClickHouse](databases/clickhouse.md#metrics),
and [Kafka](databases/kafka.md#metrics).

The platform `postgres` system app does the same: its `postgres` peers set
`FLYNN_METRICS_PORT=9180` and report `flynn-postgres source=postgres
addon=postgres …`. `flynn-host update` adds the variable to clusters
bootstrapped before this change and redeploys the peers.

## Caller identity on controller-proxied calls

When the controller forwards a client's API request to a plugin (today the
`/github/...` and `/apps/:id/github...` routes go to the GitHub plugin), it
authenticates to the plugin with the cluster controller key, whoever the user
is. The key on its own therefore says nothing about the caller. The controller
adds two headers:

- `X-Flynn-Origin: user` when the caller is not a cluster admin (PLG-04).
- `X-Flynn-Caller`: the caller's identity, signed. It carries `admin`,
  `user_id`, `account` (the personal account, `user:<id>`), and `app_grants`
  (the per-app permissions the controller resolved for the caller), bound to
  the request method and URI and valid for two minutes. The value is
  authenticated with HMAC-SHA256 keyed by the controller key, so only a holder
  of that key can mint one, and a value copied from one request does not
  verify on another route. It does verify again on the same route until it
  expires; [account commands](#account-commands) use a stricter one.

The controller drops any client-supplied `X-Flynn-Origin` or `X-Flynn-Caller`
before it forwards, so a client cannot claim to be someone else. A plugin reads
the identity with `github.com/randy-girard/flynn/pkg/plugincaller`:

```go
caller, err := plugincaller.FromRequest(r, controllerKey)
switch {
case errors.Is(err, plugincaller.ErrNoCaller):
	// An older controller, or a direct call with the key. Use X-Flynn-Origin
	// to tell an operator from a user; a user without an identity sees nothing
	// account-scoped.
case err != nil:
	// Present but invalid (forged, expired, or signed for another request):
	// refuse the request.
case caller.Admin:
	// A cluster admin.
default:
	// caller.UserID, caller.Account, caller.Can(appID, "app:github:write"),
	// caller.AppIDs("app:github:write")
}
```

`Can` and `AppIDs` apply the controller's own permission implications
(`app:write` covers `app:github:write`, and so on), so a plugin does not keep a
copy of them. A plugin that scopes data to an account should fail closed when
the identity is missing for a non-admin call, so an older controller never
widens what a tenant sees.

## Plugin CLI jobs

`flynn redis:info`, `redis:wait`, `pg:promote`, `<plugin>:maintenance` and the
other `/bin/flynn-*-api task` actions call the plugin's API, and so does every
app action of a plugin without resources (`flynn scheduler:list`,
`autoscale:set`, `github:connect`, `pipeline:promote`: the plugin's own CLI
binary). For a plugin whose manifest sets `cli.job_token: true` the CLI sends
`"plugin": {"plugin": "<plugin app>", "api": true}` and no release. The
controller then:

- runs the task on the user's app in the plugin app's current release, without
  that release's env (even for a cluster admin, and whatever `release_env`
  says) and in the user partition;
- mints a token for that one job (`plugin:job` scope, one grant on the app,
  30 minutes at most) that also records who started it: the user id, or that
  a cluster admin did, and that user's fine permissions on the app. It sets
  `FLYNN_PLUGIN_TOKEN`, `FLYNN_PLUGIN_URL`
  (`http://controller.discoverd/apps/<app id>/plugin-api`) and
  `FLYNN_PLUGIN_LEADER_URL` (`.../plugin-api-leader`) in the job env, and
  marks the job so its network allows it to resolve and open the controller
  and nothing else beyond a user job's datastores;
- serves `/apps/:id/plugin-api/*path` to that token only: it refuses the token
  on every other controller route and on another app, refuses every other
  credential (the cluster key too), refuses the token once its job is down, and
  forwards the request to `http://<service>.discoverd/<path>` (the service the
  plugin's web process registers, such as `scheduler` or `redis-plugin`; the
  plugin app's name when it names none) with the request's `Content-Type`,
  `Accept` and `Last-Event-Id` headers, no controller key, and an
  `X-Flynn-Caller` whose `plugin_job` names the app, its
  owner account, the job, the plugin app id and the starter (`user_id`,
  `started_by_admin`), and whose one app grant is `plugin:job` plus the
  starter's permissions on that app (so `caller.Can(appID, "app:scale:write")`
  is the starter's own right);
- serves `/apps/:id/plugin-api-leader/*path` the same way, forwarded to
  `http://leader.<service>.discoverd/<path>`, for calls a plugin serves
  only on the discoverd leader of its API (kafka, clickhouse and mongodb
  maintenance and scale);
- streams both bodies without buffering or a timeout, so a dump or a restore
  of any size passes through and progress lines reach the job as they are
  written;
- answers `503` when the plugin does not. The error has `retry: true` when the
  plugin cannot have got the request, or when it was a `GET` or `HEAD`. The
  reason is in the controller's log, not in the answer.

A task uses `github.com/randy-girard/flynn/pkg/pluginjob` so the same binary
works with a job token and with the plugin key (`flynn-host`):

```go
base := pluginjob.APIBase("http://redis-plugin.discoverd")
req, _ := http.NewRequest("GET", base+"/instances/"+name, nil)
pluginjob.SetAuth(req) // the job token, or the plugin key

// A call only the API's discoverd leader serves:
leader := pluginjob.LeaderAPIBase("http://leader.kafka-plugin.discoverd")
```

The plugin API accepts the key as before (an operator) and otherwise the job
caller, which may act only on resources attached to its app:

```go
job, err := pluginjob.FromRequest(r, controllerKey, os.Getenv("FLYNN_APP_ID"))
if err == nil && !pluginjob.Attached(controllerClient, job, "FLYNN_REDIS", name) {
	// 403: not this app's resource
}
```

Refuse a job caller on every route a tenant task does not need (provision,
cluster-wide maintenance with `all`, admin routes), and check any app named in
a body against `job.AppID`/`job.AppName`. A plugin without resources accepts
the job caller only for the app in the path when it is `job.AppID` (or its
name), and checks the permission the route needs with the caller's grant
(`pluginjob.CallerFromRequest`, then `caller.Can(caller.PluginJob.AppID,
perm)`). Set `job_token` only once the plugin's API
does this: a CLI sends job tokens to any plugin that declares it.

### Account commands

An account action (`scope: account`, such as `pipeline:create`) has no user app
to run a job on. For a plugin whose manifest sets `cli.account_api: true` the CLI
starts no job. It sends the command's arguments to `POST /plugin-api/<plugin>/cli`
on the controller (`ct.PluginCommand`: `{"args": ["create", "shop"]}`) and prints
what the plugin answers (`ct.PluginCommandResult`: `output`, and `error` when the
command failed). The controller:

- takes a user's login token or personal access token, or a cluster admin's
  credential. It refuses every other token: that of a plugin job, a build or a
  service, one with app grants and no user, and one of a user who was deleted;
- answers 404 for an app that is not an installed plugin with `account_api`;
- forwards the arguments, at most 64 KiB, to `POST /cli` of the plugin's API with
  a signed `X-Flynn-Caller` and nothing else of the request. The caller is
  `plugincaller.FromToken`: `user_id`, `account` and the app grants of that user,
  or `admin`. No other path of the plugin's API can be reached this way;
- sends a command one time. When the connection breaks after that, the user is
  told that the command may have run. Only a plugin that does not listen gives a
  `503` with `retry: true`, and the CLI then tries again for 10 seconds;
- waits 9 minutes and 30 seconds. The router waits 10 minutes for an answer to
  begin, so let a command that waits for a job give up before that. A command
  that takes longer goes on in the plugin and the user is told so;
- records `plugin.command` in the [audit log](security.md#controller-audit-log).

The value of this `X-Flynn-Caller` comes from `plugincaller.SignOnce`. It also
covers the body and holds a nonce, so whoever receives a command cannot run it
again or run another one with it. `plugincaller.FromRequest` refuses such a value.
It names a permission set once for all the apps that have it: about 5,000 apps
fit. A user with more gets a `412` that says so.

The plugin has to check the caller itself:

```go
// use records a nonce where every instance of the plugin sees it, and reports
// whether it is new. plugincaller.Nonces does that in the memory of one process.
c, err := plugincaller.FromRequestOnce(r, controllerKey, 64<<10, use)
if err != nil {
	// 401. The key alone or an access token does not open /cli.
}
if c.PluginJob != nil || (!c.Admin && c.UserID == "") {
	// 403: not a user.
}
// Run the command with c.Account, c.Can(appID, perm) and c.Admin.
```

Set `account_api` only once the plugin's API does this. The pipeline plugin does.
For a plugin without it (blueprint, enterprise) account actions keep running as a
job on the plugin's own app with its key. They need a cluster admin; a tenant is
told to use the plugin's dashboard page. A `flynn` CLI from before `account_api`
does the same for every plugin.

### Service names

The controller calls a plugin at `http://<service>.discoverd`, where `<service>` is
what the plugin's current release declares. It is often not the name of the
plugin's app (`pipeline-plugin` serves `pipeline`). An app may declare a service with
its own name, so a user app `pipeline` would get some of the calls. The controller
prevents that:

- the names, aliases and `<name>-plugin` of all known plugins are reserved: no user
  app can be created with one or renamed to one;
- a service that an installed plugin's current release declares is refused as an app
  name, in a release and in a route. A cluster admin may still use it. This also
  covers a plugin that Flynn does not know;
- an app that had the name first keeps running, but its owner cannot create or set a
  release, or create a route, that uses the service. While such an app exists the
  plugin's account commands and CLI jobs get a `409`, and nothing is sent.

The names of the instances that a plugin makes are kept free in the same way:

- mark the app of an instance as `flynn-system-app` and `flynn-datastore`. No tenant can
  then use its name or `<name>-*` for an app;
- when an instance also serves the name of another one, put that name in an environment
  variable of its release that ends in `_SERVICE_ALIAS`. The controller reads it from the
  current release, and gives the name to no app, service or route of a tenant, also when
  the other instance is deleted. flynn-host reads it from the env of the job, and opens the
  engine to the apps that have the other instance attached;
- creating the app of an instance fails with a validation error when a user app has a
  service or a route with its name. Try again with another number.

`flynn-host production:check` lists such apps (`plugin-service`), also those that
have the name of a known plugin that is not installed yet. Look at it before you
install a plugin. An app that was deployed cannot be renamed: its owner deploys it
under another name and deletes the old app.

## Shared datastore helpers

Datastore plugins (redis, postgres, mysql, mongodb, kafka, clickhouse) import
these from Flynn instead of keeping their own copies. Each plugin has a unit
test that calls `pkg/plugincheck.SharedHelperCopies` on its repo and fails if
a local copy comes back (an `adminauth.go`, `keepdata.go`, `envguard.go`,
`instance_log.go`, `backup_client.go` or `backup_schedule.go` file, a function
or type of the same name, a `crypto/subtle` key compare, or `rfc6587` syslog
framing).

- `pkg/appliancehttp`: the instance admin HTTP key. `IsolateInstanceEnv`
  strips `CONTROLLER_KEY`, `AUTH_KEY` and the access-token keys from a new
  instance's release and sets `APPLIANCE_KEY` (the leader's key for a
  follower, otherwise a new random one). On the instance, `InstanceKey()`
  reads `APPLIANCE_KEY` only: there is no fallback to the cluster key, so an
  instance without `APPLIANCE_KEY` refuses every admin call except
  `GET /.well-known/status`. Maintenance gives it one (`Backfill` below). `Authorized` compares in constant time and takes
  HTTP basic, `Authorization: Bearer` or `Auth-Key`; `AuthTransport` adds the
  key to peer calls. The plugin API itself (`Key()`) still takes the cluster
  key.
  The admin port takes TLS only: serve `RequireTLS(handler)` on
  `TLSListener(ln, cert)` with the certificate of the instance. The health check
  of the host comes without TLS, and only that gets an answer. The plugin
  calls the port with `https` and `DialAdmin`, which checks the CA of the
  instance before it sends the key, and uses plain HTTP only for an instance
  that can still have an image from before.
- `pkg/datastoreguard`: whether an instance app may be deleted (upgrade
  after-drop, orphan follower reap). `NewControllerSource(client)` gives the
  guard the plugin's controller client. It lists apps and resources once and
  reads releases only for apps of the instance's owner account (plugin-created
  apps have none) or apps attached to a resource that points at the instance.
  Another account's env that merely names the instance does not hold its data
  back. An old primary that rejoined as a follower (`*_ROLE` `follower`) does not
  count as used by the apps on its name while the primary that it follows serves
  that name (`*_SERVICE_ALIAS`); another follower of it does. A retired one
  (`deposed`) stays. A lookup error refuses the delete.
- `pkg/pluginkit`: the rest of the plugin API code they share.
  - Maintenance targets: `MaintenanceAuto` (`MAINTENANCE_AUTO`),
    `ParseMaintenanceTargets` (`--all` or a comma-separated list; an empty
    list is an error), `MaintenanceSelected`, `MaintenanceMissing`.
  - Old instances (`Backfill`): what maintenance adds to the release of an
    instance that an older plugin made: an `APPLIANCE_KEY` (one per group,
    `ForGroup` or `GroupKey`) instead of the cluster's keys, the limits of its
    runtime, and the engine memory settings. `Missing` says what a release
    lacks; an instance that lacks something is not current. `Apply` adds only
    that, so what an operator set stays. `Unknown` is the error when the
    runtimes could not be read and the release may lack its limits.
  - The answer of maintenance (`Refreshed`): what moved, what failed and why. Its
    `Skipped` corrects the lines of the engine upgrades, which call an instance
    `already current` (`AlreadyCurrent`) when only its image is old.
  - Swap copies (`SwapCopy`): the follower that a swap of a primary onto a new
    image made and that did not take over yet. A resource or a failover replica
    is never one.
  - Restart in place (`InPlace`): for a primary that no follower can replace.
    `Restart` runs it on a changed release and goes back to the old one when it
    does not serve. `Settle` ends a restart whose process died.
  - Image status (`Images`): `Of(app)` is the `image_version` of an instance and
    whether it needs maintenance, for `GET /version`, `<plugin>:info` and the
    Overview page (`HTML`), and for the card in the dashboard (`Card`). A plugin that
    replaces instances one at a time sets `Unfinished`.
  - Adopt (`Adoption.Adopt`): an upgrade, image refresh, follower replace or
    switchover starts the replacement instance under a temporary app name;
    at the switch the original app is renamed `<name>-retired1`, the
    replacement takes the original name and restarts on a copy of its
    release with the name rewritten in env, service and args (and, for a TLS
    instance, a new server certificate for the original name) at its
    original process counts. Optional hooks make this a switchover: `Stopped`
    (the original is stopped; has the replacement its last writes?),
    `Prepare` (change the release, for example from follower to primary) and
    `Verify` (a last check under the original name). `Promote` does the same
    without the names: it stops the primary and restarts its replica as the
    primary. An error undoes every step, so that both apps run as before. There
    are three exceptions, and in all of them the error says so: `ErrKept` (the
    replacement stays, because clients may have written to it), `ErrUnsettled`
    (not finished and not undone; delete neither app), and an undo that failed
    itself.
  - Switches that survive the plugin's job (`Adoption.Resumable`): the switch
    is stored on the original app (`flynn-switch`) before the first step, and
    another job of the plugin ends it with `Settle`. The caller removes the
    record with `Done` after its own work. The hooks: `Holding` runs before each
    step (use `Lock.Check`; after an error nothing more is done), `Served` tells
    whether clients can have used the replacement, and must keep it closed when
    not, and `Back` names the release on which the replacement runs after an
    undo. Refuse to remove a resource while its app is part of a stored switch
    (`SwitchOf`). Postgres uses all of them.
  - Resource locks (`NewLocks`): the jobs of a plugin API exclude each other
    when they scale, upgrade, fail over or repair a resource. `Acquire`
    registers a discoverd instance for the resource; the oldest one holds the
    lock, and it goes with the job. `AcquireAll` takes several, for example the
    primary and the replica of a promote. A job that cannot reach discoverd for
    10 seconds loses the lock while it still works, so call `Check` before each
    step that must not run twice (delete a job, change a formation). `Index` tells
    which of two locks of a resource came later, without the clocks of the hosts.
    Tests use `pluginkittest.Discoverd`.
  - Work next to a watch (`Tasks`): one task at a time for each instance, so that a
    failover that takes minutes does not delay the look at another primary. It knows
    nothing of the other jobs: a task that changes an instance takes its lock. A tick
    that has more than one thing to do on an instance joins them first (`Together`):
    of two tasks with the same instance the second one is left out, in each tick. Redis
    and MySQL use it.
  - Failover evidence (`Sightings`): how far each primary was when an API process read it
    last, in memory and in discoverd for the other processes. `Last` is for a primary
    whose job is gone. `CrashFailover` is for one that starts and ends again and again:
    its job waits, the scheduler counts three or more restarts in a row, and nobody got
    a position for two minutes. Store the try with `MarkCrashFailover` right before you
    stop the primary, ask `CrashStopped` after that, and show `CrashNote` in
    `<plugin>:info`. A read of a primary that takes no writes yet returns
    `ErrStarting`; one that serves and does not say its position returns
    `ErrNoPosition`.
  - Controller requests (`NewControllerClient`, `ControllerGET`): one request may
    take 30 seconds (`ControllerTimeout`), with its body. `controller.NewClient`
    limits only the wait for the headers, and `http.DefaultClient` nothing: a
    failover watch that waits for such an answer does nothing for any primary.
    Event streams and provisions are not limited.
  - Instances in the list of apps (`IsInstance`): a tenant can name an app like
    an instance (`redis-evil-33333`), and give it any env and most metadata.
    Only the platform can set `flynn-system-app`, so ask for that too, before
    you read the env or a record of such an app, or write anything to it.
    `InstanceApp` reads the app of an instance by its name. It is
    `ErrNoInstance` when a tenant took the name of an instance that was
    destroyed: then the instance is gone, and a destroy changes nothing and
    says so. `AppsToDelete` is which apps a destroy may delete.
  - Destroy of an instance: the controller answers the `DELETE` of an app at once
    and deletes the app later. It deletes no instance that another app names in its
    env, and tries again until none does. The apps of the add-on lose their
    variables only after the plugin has answered its own `DELETE`, so do not wait
    for the deletion there. Ask `AddOns.Destroy(resources, id).UsedElsewhere` first
    and answer 409 with its `InUseError`: an app that is not attached, or that has
    another add-on of the instance, keeps its variables, and so does an attached app
    with a variable of its own (`DB_HOST=leader.<instance>.discoverd`). It names no
    app of another account. Then ask for the deletion with `AppToDelete.Request`, and
    delete the backups only when that gave no error for any instance that goes. The
    controller does not send the `DELETE` with the next ID after a 409.
  - Instance releases (`Releases`): each API process has its own memory, and
    what another one did to an instance (promote, unfollow, failover) is only in
    the instance's release. `Reader` lists the apps and reads only the releases
    that are new since the last pass, so a request or a watch can look at every
    instance. Do not trust a release while `Locks.Held` names its app: that
    change can still be undone.
  - Retired apps (`RetiredReaper`): Adopt stamps the app it puts aside
    (`flynn-retired-at`). `Reap` deletes it after 7 days, unless it runs, an
    attached app still points at it, or `Serving` does not say that the app
    under its old name does its work; without `Serving` it deletes nothing.
    When no app has the old name, it goes only when no resource names it any
    more. While an app that is no instance has the old name, it stays. `Of`
    lists those of one instance, to delete them with the resource. Postgres,
    MySQL and Redis use both.
  - Resources of one instance (`AddOns`): after a promote the resource of the
    old primary is on the promoted instance, which has a resource of its own.
    A DELETE of either one takes the instance only when `Destroy.Last` says that
    no other resource names it; also give it the service name that the instance
    took over in a failover. `Destroy.Instance` is the app that the resource is on
    now, which need not be the one of its external ID. When the instance stays,
    save `Destroy.Note` as its app's metadata: the controller drops a resource
    only after the plugin's answer. `Destroy.Named` tells a follower that is a
    resource from one that only belongs to its primary.
  - Instances and what they replaced (`Places`): `Replaced` lists the retired
    primaries whose place an instance has, the oldest first. Delete them in that
    order and before the instance: the controller does not delete an app that
    another release still names. `Successor` is the instance that has the place of
    an old one now, also when its promote stopped before it moved the resource.
  - Last sightings of the primaries (`Sightings`): a failover watch promotes a
    follower only when it has the position that the primary had when it was last
    seen. Every API process runs `SampleEvery` with the primaries that have a
    failover target, also those that the controller lists as down. Run it beside the
    loop of the watch, not in it: the rest of a tick asks the controller, which can
    hang for longer than a position may be old. It reads the position with the
    function that the plugin gives it: by name and, when the controller lists no job
    or does not answer, also at the last address (`Resolve` finds that). The function
    returns an error that wraps `ErrNoPosition` when the server answers but has no
    connection left, and an empty position when the server is no primary. Set `Later`
    to say which of two positions is the later one.
  - What a process saw goes into a record of its own in the metadata of the plugin's
    failover service in discoverd (`Store`): all primaries in one write, about every
    20 seconds for all processes together, and each process once more when a primary
    does not answer. While a primary answers that the controller lists as down, each
    process that reads it writes that every 20 seconds. The clocks of the hosts can
    differ, and be set. A process converts the times of the others to its own clock when
    it sees them write. It cannot do that for a process that ended before it started, so
    keep the clocks within a minute. When a clock jumps ahead because it was set or
    the machine was paused, what its process read before counts as that much older.
    What another process wrote before such a pause looks younger by as much as the
    clock of that one was ahead.
  - `Sightings.Last` gives the sighting that counts for a failover now. It returns
    `ErrRunsOn` while the primary answers any of the processes, also one for which
    the controller does not list the jobs: do not promote, and do not advise to
    force it. When that process ends without a word that the primary went quiet, its
    answer counts for 2 minutes after the others heard it. `Last` returns
    `ErrNoSighting` when nothing shows what the primary had shortly before it
    stopped. Any other error comes from discoverd, also in the 15 seconds after it was
    away: try again. Ask only when the primary has been down for 30 seconds, because
    the others have to see that first. When the scheduler gave up the host of the primary, nobody saw it
    stop, and the first `Look` without an answer counts. What the primary
    acknowledged after the sighting can be lost, so give `Last` a small maximum age.
    Call `Look` and `Last` once more under the lock, right before you stop the
    primary, and refuse on any error but `ErrNoSighting`. Refuse also while the
    follower is still connected to the primary. When the primary is stopped, list its
    jobs again. `RanSince` tells whether it ran after the list with which you decided,
    because its host was back. Undo the failover then. Postgres and MySQL do all this.
  - Attached env (`RejectAttachedEnvChange`): while a resource is attached,
    no key its attachment injects can be set or unset, whatever its name.
    Detach frees them. `flynn env:unset` also takes a `FLYNN_<ENGINE>_*`
    variable of an app without an add-on of that engine (a preview app has a
    copy of its base app's env). `flynn env:set`/`env:unset` and every datastore
    plugin's `POST /<resources>/:id/env-set` (`EnvSetHandler`, body
    `{"app", "vars", "unset"}`) apply this one rule.
  - Instance log (`ResourceLog`): topology notes go into the instance app's
    own log as Flynn system lines (HOSTNAME `<plugin>-plugin`, never a host
    ID) on every logaggregator. Outside a Flynn job (no `DISCOVERD`) nothing
    is looked up.
- `pkg/pluginkit/pluginapi`: who may call the plugin API. `Reject` lets through
  the plugin's key and a plugin CLI job whose user has `app:resources:read` on
  the app, or `app:resources:write` for anything but a `GET` or a wait. The
  plugin's own function then checks the route and that the resource is attached
  to the app (`MaintenanceAllowed` for `POST /cluster/maintenance`). `PeekJSON`
  reads a small body and puts it back. `Do` is a task's call to that API, and
  `Maintenance` the `<plugin>:maintenance` task.
- `pkg/pluginkit/pluginhttp`: the server of a plugin, with nothing but the standard
  library behind it. `Run(addr, handler)` replaces `http.ListenAndServe`: it closes a
  connection that sends no complete header or stays idle, and on `SIGTERM` it takes no
  new request and gives the running ones 25 seconds to end (`flynn-host` kills the job
  after 30). There is no limit for a whole request, because of event streams, dumps and
  uploads. A loop that `Run` gets as its third argument has the same 25 seconds after
  its context ends; other goroutines end with the process. `KeyMatches` compares a key in
  constant time, and an empty key matches nothing. `LimitBody` lets a handler read at
  most 1 MiB of a request. `pluginhttptest.MainEnds` tests that
  the program of a plugin ends cleanly, and `MainRefuses` that it does not start
  without its key.
- `pkg/pluginkit/dashres`: Provision, Detach and Destroy of the plugin's
  dashboard, with the token of the user. For a new engine they take the names of
  the variables from the installed manifest (`addon.env`), so the plugin passes
  none. Without them each returns an error, and Detach and Destroy change
  nothing.
- `pkg/tenantbackup`: the scheduled tenant backups of postgres, mongodb,
  kafka, clickhouse, redis and mysql. An engine supplies a `Policy` (which names may be an
  object key segment: `IdentPolicy` with its reserved names) and a
  `DumpClient` (list, dump and restore one segment); the rest is shared.
  - The controller's catalog takes the names `ValidCatalogName` takes: letters,
    digits, `_` and `-`, not starting with a digit or `-`, at most 128
    characters. `RunBackup` skips and reports any other name, also when the
    `Policy` allows it, and `Stream.Export` fails. `tenantbackuptest.Status`
    applies the same rule.
  - `RunBackup` takes the catalog lock (`POST /tenant-backups/:id/begin`,
    heartbeat every 30s, stale after 2 minutes), runs the optional `Prepare`
    step under the lock (so its failure is a recorded failed attempt with
    backoff), streams each segment to
    `backups/<owner>/<resource>/<timestamp>/<segment>` in the blobstore,
    where `<owner>` is the account that owned the resource when the backup
    started (the catalog keeps it, because a transfer does not move objects;
    for backups from before it did, that is the account at the time of the
    update, so those of an app transferred earlier are not found),
    and deletes a partial timestamp. It stops when 90 seconds passed since the
    last heartbeat that worked, before another may take the lock. It keeps the
    newest 7. Before it records
    the success, still under the lock, it deletes older ones and the objects
    that no catalog row names, which an attempt that never finished left. A
    timestamp whose object delete fails keeps its catalog row and is retried
    by the next backup. A blobstore that is not object storage records a
    failure and stores nothing.
  - `RunRestore` restores only a catalogued timestamp. Before it replaces the
    first database, it asks the blobstore for the object of every database, and
    refuses the restore when one is missing or empty. When your `DumpClient` is
    also a `DumpChecker`, it gets each dump to read first and can refuse one
    that is cut. It holds a restore lock
    (`POST /tenant-backups/:id/restore/begin`, `heartbeat`, `end`) that
    excludes backups and other restores of the resource. It goes stale like
    the backup lock. It leaves the record of the last attempt alone, except
    that a backup whose heartbeat stopped, and whose lock it takes, has
    failed. A
    controller without that route serves the restore without a lock.
    After a promote two resources can be on one instance: give it the others in
    `Target.Siblings` (from `Siblings`), and it locks them too.
    A restore that is not `RunRestore`, such as one of an uploaded file, takes
    the same lock with `LockRestore` (all the resources of the instance), and
    `LockErrorCode` is the status for its error: 409 when a backup or a restore
    runs.
  - An engine with automatic failover backs up and restores the instance that
    `ServingInstance` finds. After a failover to a platform replica the
    resource still names the old primary.
  - A provider's `DELETE` calls `DeleteResourceBackups` with the resource's
    id, or `DeleteNamedResourceBackups` if it also takes an instance name (a
    name that several resources share deletes nothing). It deletes every
    object and catalog row of the resource, and answers after at most 5
    seconds: `ErrStillDeleting` means that the rest is deleted in the
    background. A backup made after the call, or running during it, stays; if
    the resource is deleted, the daily pass deletes it. Log its error, and do
    not refuse the delete because of it.
  - `Scheduler`: every plugin API process registers in the discoverd service
    `<plugin>-backup`; the leader runs a pass on election and every minute.
    A resource is due once a day at its own phase (hash of the resource id),
    or as a catch-up after 25h; a failed attempt waits the time it has been
    failing (5 minutes to 6 hours). At most one dump runs per host. List
    errors are logged. `FLYNN_BACKUP_SCHEDULE=off` disables it.
  - A `Scheduler` with `Provider` set also deletes the backups that the
    provider's deleted resources still have (the plugin stopped half way, or
    object storage refused), and then their status rows
    (`DELETE /tenant-backups/:id`, refused while the resource exists, has
    catalogued backups, or a backup or restore runs). One that fails is
    tried again an hour later. It needs a controller whose `GET
    /tenant-backups` says `provider` and `resource_deleted_at`; with an older
    one nothing is deleted. Nor is it while
    `FLYNN_BACKUP_SCHEDULE=off` is set or the plugin is uninstalled.
  - `NewHTTPStatus`/`NewHTTPBlobs`: the controller catalog
    (`CONTROLLER_URL`) and the blobstore (`BLOBSTORE_URL`), both with
    `CONTROLLER_KEY`. Catalog calls time out after a minute; a blobstore
    Put or Get waits up to 6 hours for response headers and streams the body.
  - `ReadView` is the answer to `GET .../:id/backups`, and `Task` the client
    of `<plugin>:dump`, `:backups` and `:restore`. `:backups` prints "no
    backups" and why the last attempt failed.
  - `Input.Notes` returns what a backup does not have, in sentences for the
    app's users. The catalog keeps them with the backup (at most 100, of 4 KiB
    each), also for a scheduled one, whose answer nobody reads. `:backups`
    prints them on stderr and the page "Backup" lists them: each once, with the
    newest backup that has it. A controller from before this ignores them. A
    `StatusStore` that is not a `NoteStore` drops them.

## Production

With no local checkout, an alias pulls the plugin’s published GitHub Release
(never `plugin-build` on the cluster):

```text
sudo flynn-host plugin:install redis --ref v20260914.0.0
sudo flynn-host plugin:install dashboard --auto-tls
sudo flynn-host plugin:install discovery
sudo flynn-host plugin:install www --auto-tls
sudo flynn-host plugin:update dashboard --ref v20260916.3.1
sudo flynn-host plugin:update-all
sudo flynn-host plugin:uninstall dashboard
sudo flynn-host plugin:install https://github.com/randy-girard/flynn-plugin-redis.git --ref v20260914.0.0
sudo flynn-host plugin:install https://github.com/acme/flynn-plugin-widget.git --yes --ref v20260922.0.0
```

`--ref` is the GitHub release tag. Flynn releases are always **`vYYYYMMDD.N`**.
A plugin built against that Flynn is tagged **`vYYYYMMDD.N`** when first shipped
for that Flynn, or **`vYYYYMMDD.N.B`** when only the plugin changes. Every
`vYYYYMMDD.N.*` plugin requires Flynn `vYYYYMMDD.N` images. A cluster on
`v20260919.0` installs and updates only plugins whose tag date.N matches
(patch B may increase). **`plugin:install`** / **`plugin:update`** refuse a
plugin release that does not match the running Flynn version.
**`plugin:update`** without `--ref` picks the highest compatible
`vYYYYMMDD.N.B` for this Flynn, never a newer Flynn date.N.
**`plugin:update-all`** does that for every installed plugin,
continues past individual failures, and prints a per-plugin result.
With two or more jobs on a cluster that is not a singleton, the old jobs stay up, and the old release stays the current one, until a job of the new release answers the wait URL (an `http://*.discoverd` name; for another URL any answer counts). If none does, the new jobs are stopped again. An update that was interrupted while it waited leaves both releases running; the next update stops them. Run one update of a plugin at a time: two at once can leave the new release of the first one running. If an update fails (the wait URL never answers, or `hooks.upgrade` / `hooks.ready` exits non-zero), the plugin's recorded ref and source are put back to the previous values, so that `plugin:list` shows the update as still to do. The hooks run after the switch: when one of them fails, the new release already serves. A failure to restore that record is logged.
Omit `--ref` on a single update to use that same compatible calver
(drafts and prereleases are skipped). **`plugin:update`** is the
operator command once the plugin app exists: it deploys a new release,
scales the previous release to zero, copies missing cluster secrets
(`CONTROLLER_KEY`, `DISCOVERD_AUTH_KEY`, access-token keys) from
controller/postgres/gitreceive, fills `GIT_URL` / `IMAGE_URL` from
`CLUSTER_DOMAIN` (`https://git.{domain}` / `https://images.{domain}`) when
those keys are missing on core apps, runs **`hooks.upgrade`** when declared
(not **`hooks.install`**), and does not re-ask setup prompts. Dashboard Cluster
settings shows those git and blobstore/images URLs, or **Not configured**.
Re-running **`plugin:install`** on an existing app does the same in-place update.
Trust note: `plugin:install` treats a plugin as official only when it is a
catalog name installed from `github.com/<official org>/<catalog repo>`. A
local directory install, another git host, or a different owner/repo is
third-party and needs `--yes` (or a TTY confirmation) before cluster secrets
are injected.

The default org is `randy-girard` from `official-plugins.json`; override with `--github-org`,
`FLYNN_PLUGIN_GITHUB_ORG`, or `/etc/flynn/plugins.json`:

```json
{
  "github_org": "randy-girard",
  "redis": {
    "url": "https://github.com/randy-girard/flynn-plugin-redis.git",
    "ref": "v20260914.0.0"
  }
}
```

A string value still works (`"redis": "/opt/flynn-plugins/flynn-plugin-redis"`
or a git URL). `repo` may be `owner/name` when the GitHub repo does not match
`flynn-plugin-<alias>`.

The release must include `flynn-plugin.json`, `image.json`, the plugin **delta**
squashfs, and any **`hooks.install` / `hooks.upgrade` / `hooks.uninstall`**
scripts declared in the manifest (flat names such as `script-install.sh`).
plugin-build copies those scripts into `dist/` so **Build and Release** uploads
them. Flynn ubuntu-noble is **not** re-uploaded from each plugin (the same
~200MiB file from every plugin job 502s `uploads.github.com`). Hosts fetch that
OS layer from the Flynn GitHub Release named in artifact meta
`flynn.plugin.base` (`owner/repo@version`, same layer id as Flynn) **only when
the cluster does not already have that Flynn image**. If `/etc/flynn/images.json`,
`FLYNN_IMAGES_JSON`, `/var/lib/flynn/layer-cache`, or installed Flynn artifacts
already contain a layer, **plugin:install** and **plugin:update** copy it from
the local cache (OS **and** plugin delta) and skip GitHub. The Flynn OS layer
is not copied into the plugin blobstore prefix when Flynn already publishes a
LayerURL; jobs use that URL (or the host layer-cache, same as `flynn-host
update`). Overlay/delta still uploads once so other hosts can fetch it.
Flynn reconstructs the repo-relative
path (`script/install.sh`) when it unpacks the release, then runs the hook.

When a Flynn GitHub Release is created, **dispatch_plugins** is on by default
on **Build and Release** so those plugin workflows are queued from the same
run (`gh workflow run` on Dispatch plugin releases). Uncheck it to skip
fan-out. Publishing a draft from the GitHub UI also starts that workflow.
Configure the Flynn repo (or org) with:

* **Variable** `PLUGIN_RELEASE_REPOS` — one `owner/repo` per line (commas and
  `#` comments are allowed). That list is CI dispatch only; `flynn-host`
  install names live in `pkg/plugin/official-plugins.json`.
* **Secret** `PLUGIN_RELEASE_TOKEN` — PAT or GitHub App token with **Actions:
  write** and **Contents: read** on those plugin repos (`GITHUB_TOKEN` cannot
  start workflows in another repository).
* **Flynn secret** `DISCORD_RELEASE_CHANNEL_WEBHOOK_URL` (or
  `DISCORD_FLYNN_RELEASE_CHANNEL_WEBHOOK_URL`) — Discord webhook for the Flynn
  release channel. After a published Flynn GitHub Release (not a draft), CI
  posts `@everyone`, the change notes, and a link to the release. Flynn prefers
  the repo secret so a plugin-channel **variable** cannot override it.
* **Plugin variable** `DISCORD_RELEASE_CHANNEL_WEBHOOK_URL` — Discord webhook
  for the plugins release channel, set on each plugin repo. Same post shape as
  Flynn. The GitHub publish step fails if Discord does not return HTTP 200/204.
  Omit the variable/secret to skip.

Each plugin is built with its own `version` (`vYYYYMMDD.N.B`) and
`flynn_version` set to the Flynn tag so the overlay uses that ubuntu-noble
layer. Flynn dispatch uses `{flynn_tag}.0`; a plugin-only change increments
the last number without a new Flynn release. Re-run **Dispatch plugin
releases** from Actions if a plugin job was skipped or failed, or uncheck
**dispatch_plugins** and run that workflow later. A plugin tag
that is already **published** with a squashfs asset is skipped (including a
legacy two-part tag matching the Flynn version); drafts and
failed uploads are dispatched again so the plugin job can resume.

Private repos and **draft** releases need a token (Contents: Read). The host
argument is required: `github` means github.com, or pass a GitHub Enterprise
hostname. `set` never takes the token on the command line.

```text
sudo flynn-host plugin:credentials:set github
sudo flynn-host plugin:credentials:set github --token-file /root/github.token
sudo cat /root/github.token | sudo flynn-host plugin:credentials:set github
sudo flynn-host plugin:credentials:show github
sudo flynn-host plugin:credentials:unset github
```

On a TTY with no `--token-file` and no pipe, `set` prompts you to paste the
token (input is hidden). A pipe still reads the token from stdin. With no TTY,
no pipe, and no `--token-file`, `set` errors instead of hanging. `show` prints
`set` or `unset` and a stored API URL, never the secret. `unset` says whether
credentials were removed or nothing was stored. Or set
`FLYNN_PLUGIN_GITHUB_TOKEN` / `GITHUB_TOKEN` on the host for one shot. GitHub
Enterprise: store per hostname with `--api https://git.example.com/api/v3`.
The hyphen forms (`plugin:credentials-set`) remain aliases.

## Backup and restore

`flynn-host backup` writes a `plugins.json` inventory (name, kind, install
source, wait URL, CLI) next to `flynn.json`. Plugin apps, providers, artifacts,
and squashfs layers live in the postgres dump (controller + default blobstore),
so **`flynn-host bootstrap --from-backup` does not run plugin install again.**
When the cluster encrypts its stored secrets, the whole backup file is encrypted, with the
tables of the plugins. In the running database those tables stay in clear text.
Restore waits for each plugin’s ping URL, then continues. A missing formation
on the current postgres release does not abort the backup (process counts
are taken from another scaled formation on that app).

Plugin **volume** data is not in the cluster backup, so instances come back
empty. Postgres, MongoDB, Kafka, ClickHouse, Redis, and MySQL tenant
dumps are blobstore objects under `backups/` and are not applied by cluster
restore. `MYSQL_PWD` and `MONGO_PWD` do not add an appliance dump.
`pg_dumpall` in the tarball is the **platform** appliance only
(controller, blobstore, and plugin metadata databases attached to
`platform-postgres`). Reinstalling a plugin after restore would only be
needed if you restored a backup that never had the plugin, or if you are
adding a plugin that was not installed when the backup was taken.
