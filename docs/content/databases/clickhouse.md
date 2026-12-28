---
title: ClickHouse
layout: docs
---

# ClickHouse

ClickHouse is a Flynn **plugin** (not part of the bootstrap tarball). Install it
on a cluster host, then provision from an app. See [Plugins](../plugins.md).

```text
sudo flynn-host plugin:install clickhouse --ref vX
sudo flynn-host plugin:install https://github.com/randy-girard/flynn-plugin-clickhouse.git --ref vX
sudo flynn-host plugin:install ../flynn-plugin-clickhouse
flynn addons:create clickhouse
```

The controller app is `clickhouse-plugin` (`flynn-host ps`, `flynn -a clickhouse-plugin`).
Provider name stays `clickhouse`.

The plugin provisions a [ClickHouse](https://clickhouse.com) cluster running
ClickHouse 24.8.14.39 LTS (amd64 and arm64), installed from official tarballs
vendored in the plugin repo. Every node runs
[ClickHouse Keeper](https://clickhouse.com/docs/en/guides/sre/keeper/clickhouse-keeper)
inside the server for replication coordination and is a Keeper voter with its
own volume. Change the node count with `flynn clickhouse:scale` (see
[Scaling the cluster](#scaling-the-cluster)).

User databases must be created with the `flynn clickhouse` CLI so they are
provisioned with `ON CLUSTER` DDL and the `Replicated` database engine.

`flynn addons:create clickhouse` creates a database and a user granted only that
database, with a memory and query quota. The app receives that user, not the
cluster `default` user. The provider sets `tenant_safe`. See [Plugins](../plugins.md).

## Size

`flynn addons:create clickhouse --runtime <name>` takes CPU, memory, and disk from a
database runtime (`flynn addons:types`; default `small`). After
`flynn-host db-runtime:allow-custom`, `--cpu`, `--memory`, and `--disk`
override the runtime's values one at a time (the runtime is then `custom`).
The CPU and memory are the instance job's limits; `max_server_memory_usage` is 80% of the memory limit. Memory below
1 GB is refused. Check it with `SELECT value FROM system.server_settings WHERE name = 'max_server_memory_usage'`. See
[database runtimes](../databases.html.md) for the rules.

## Usage

### Adding a cluster to an app

ClickHouse is available after the operator installs the plugin. After you create
an app, provision a cluster with:

```text
flynn addons:create clickhouse
```

This provisions a ClickHouse cluster as a Flynn app and configures your
application to connect to it.

### Connecting to the cluster

Provisioning adds the attachment URL to your app release. Every provision and
attach sets `FLYNN_CLICKHOUSE_<COLOR>_URL` unless `--as NAME` names the
attachment (`NAME_URL`, or `FLYNN_CLICKHOUSE_<COLOR>_URL` when `--as` is a color
short name such as `AMBER`). A new provision also sets `CLICKHOUSE_URL` when
that key is free; attaching an existing resource does not. Colors are assigned
per app and instance and are not reused while the instance exists, and
`flynn env:set` / `env:unset` of an attached key is rejected while attached.

The names below live on the ClickHouse resource record — the dashboard and the
appliance's own jobs read them there. `CLICKHOUSE_URL` and
`FLYNN_CLICKHOUSE_TRUSTED_CERT` are also copied onto the app release so a client can
open a verified TLS connection. The other names stay on the resource:

* `FLYNN_CLICKHOUSE` — the name of the ClickHouse app.
* `CLICKHOUSE_URL` — native protocol connection URL for ClickHouse clients.
  Every connection needs TLS, and nothing turns that off. This is a clickhouse-go DSN:
  `clickhouse://<user>:<pass>@leader.<app>.discoverd:9440/<database>?secure=true`.
  The `clickhouses` scheme is not treated as TLS by clickhouse-go (the client
  then fails the handshake with `unexpected packet [21]`). Verify the server
  with `FLYNN_CLICKHOUSE_TRUSTED_CERT`. `leader.<app>.discoverd` is on the certificate.
* `CLICKHOUSE_HOST`, `CLICKHOUSE_PORT` — the discoverd host and the native port, 9440.
* `CLICKHOUSE_HTTP_PORT` — the HTTPS port, 8443. The HTTP
  interface URL is derived from `CLICKHOUSE_HOST` and `CLICKHOUSE_HTTP_PORT`;
  there is no `CLICKHOUSE_HTTP_URL` variable, because the controller keeps only
  the attachment `*_URL` keys on a resource record.
* `CLICKHOUSE_USER`, `CLICKHOUSE_PASSWORD` — credentials for the `default` user.
* `CLICKHOUSE_DATABASE` — the built-in `default` database.
* `CLICKHOUSE_CLUSTER` — the cluster name (`flynn`) used for `ON CLUSTER` DDL.
* `CLICKHOUSE_REPLICA_COUNT` — the number of replicas in the cluster.
* `FLYNN_CLICKHOUSE_TLS_ENABLED`, `FLYNN_CLICKHOUSE_TRUSTED_CERT` — always `true`, and
  the CA of the instance (PEM).

A node opens no port without TLS. The nodes of a resource use TLS with each other too:
9010 for copies of data, 9281 for Keeper clients and 9234 for Raft. A resource from
before December 2026 requires TLS
[after its next maintenance](#a-resource-from-before-tls-was-required).

### Scaling the cluster

ClickHouse has no followers. Each resource is one cluster, and
`flynn addons:create clickhouse --follow` is rejected. The follow, wait,
promote, and unfollow commands and the dashboard Follow page are gone. Change
the number of nodes with:

```text
flynn clickhouse:scale [--force] <nodes> [<resource>]
```

`<nodes>` is 1 to 9; an odd count is recommended because every node is a
Keeper voter. Each new node becomes a committed Keeper voter before the next
one starts. A two-node set stops replicated writes until the missing node
returns. Only `Replicated` databases and `Replicated*` table engines replicate.

The rows of any other table, for example a plain `MergeTree`, stay on the node
that took the insert. A scale to fewer nodes is refused while a node to remove
has such rows; the error names the tables and the address of the node. It is
also refused while a node is not up, because nothing can tell what that node
has. `--force` removes the rows, or gives the node up. It does so for whatever
would be lost when the scale runs, also for what no message has named. So scale
without it first. The dashboard asks about the tables and nodes that it names, and
asks again when others would be lost. A scale to more nodes
prints a warning with the tables. Clients stay on the node that has the rows
until another node restarts, for example in an upgrade.

To keep the rows, make a `ReplicatedMergeTree` table and fill it from every node
that the message names. `CLICKHOUSE_URL` leads to one node, so `INSERT INTO new
SELECT * FROM old` there copies only the rows of that node:

```text
flynn clickhouse:cli -- --query 'CREATE TABLE db.new AS db.old ENGINE = ReplicatedMergeTree ORDER BY id'
flynn clickhouse:cli -- --host <address> --query 'SELECT * FROM db.old FORMAT Native' |
  flynn clickhouse:cli -- --query 'INSERT INTO db.new FORMAT Native'
```

Keep the old table until every node is copied: `DROP TABLE` removes it from all
nodes.

`flynn-host clickhouse:availability` is `manual` or `system`, with the same
default and the same path on hosted and self-hosted clusters as
[MongoDB](mongodb.md#scaling-the-cluster). `system` does not shrink when set
back to `manual`. On one or two hosts failover is unavailable. A down node
keeps its volume and is not given a new id. Reconcile does not drop a Keeper
voter while live members are below the formation or without a Keeper majority.
Scaling down first moves the instance's `CLICKHOUSE_URL` host
(`leader.<resource app>.discoverd`) to a node that stays, drains the highest
node ids, then runs `SYSTEM SYNC DATABASE
REPLICA` and `SYSTEM SYNC REPLICA` on the remaining nodes so they fetch every
part the drained node holds. If they do not catch up within 10 minutes the
scale-down stops with an error and the drained node is put back in
discoverd, so it serves again and a retry sees every node (the same happens
when the leadership cannot move; a node started before this plugin release
cannot be put back and stays drained until `clickhouse:maintenance` or a
restart of its job). The error text is shown by `clickhouse:scale`. Only then
is the node removed from the Keeper voters: if it is the Keeper leader, it
hands the leadership to another node first, and the node is stopped only after
a remaining node leads exactly the remaining voters. Its replicas are dropped
with `SYSTEM DROP REPLICA` once the remaining nodes have a leader again. When a
scale-down stops after the first of them changed its voters, the node stays out
of service: run the same scale again, and it finishes that removal first. A
scale to the size that the cluster had puts the node back in service, if every
other node still knows it. A node that is not up is only given up with `--force`,
and only while Keeper has a leader and more than half of its voters are up. The
removed node's volume is marked retired, so a later scale-up that reuses it
starts a new node with an empty volume. A
resource whose nodes predate this behaviour needs `clickhouse:maintenance`
before a scale-down can move the leadership. A node whose job is lost comes back
with the same id and volume. Resources created before embedded Keeper cannot
scale; `clickhouse:scale` returns an error for them. Manual scale may place
more than one node on a host.

The plugin reconciles every 30 seconds and removes Keeper voters that stay
missing. When the node behind `leader.<resource app>.discoverd` (the host in
`CLICKHOUSE_URL`) is gone, a live node that has fetched everything gets that
name within about a minute. A node that was away takes it again when it has
caught up; a new node does not. The dashboard records topology changes as events `P19` (node added),
`P20` (node removed), and `P21` (node rejoined).

### Connecting to a console

To connect to a console for the cluster, run `flynn clickhouse:cli` (alias
`flynn clickhouse client`). This
does not require the ClickHouse client to be installed locally or firewall or
security changes, as it runs in a container on the Flynn cluster. The CLI uses
`--secure` against **9440** and accepts the Flynn-minted appliance certificate
(the private CA is not in the image trust store). The password reaches
`clickhouse-client` as `CLICKHOUSE_PASSWORD` in the job environment, never as
a `--password` argument. External clients should
still pass `FLYNN_CLICKHOUSE_TRUSTED_CERT`.

`clickhouse:cli` runs `/bin/flynn-clickhouse-cli` from the resource's own
image, so it needs that image to be image version 1 or newer (the version
that keeps the password off the argv). A resource whose image is older, or
was installed before plugin images recorded a version, is refused with a
message to run `flynn clickhouse:maintenance <name>` first (see
[Resource image versions](../plugins.md#resource-image-versions)).

### Dumping and restoring

`flynn clickhouse:dump` writes every user database to the platform blobstore
and prints a timestamp. `system`, `information_schema`, and `INFORMATION_SCHEMA`
are skipped. `default` is included only when it has tables. Users and quotas
are not in the object. The password is the `X-ClickHouse-Key` header, not
the SQL text and not a process argument. The result is not cut off at 512MiB.
`-f` and `-q` are rejected. There is no dump file to download.

`flynn clickhouse:backups` lists timestamps. `flynn clickhouse:restore`
restores the newest. `flynn clickhouse:restore <timestamp>` restores a listed
timestamp. A path or object id is rejected.
Under the list are the tables that a backup does not have, or has without
their rows, also for the scheduled backups. The page "Backup" has them too.

A restore replaces each database in the backup: the dump is checked first,
then every table in the database is dropped and recreated from it, so rows
and tables written after the backup are gone. In `default` only the tables in
the dump are replaced. Database names may contain `-` (each resource's own
`d_<app>` database does). Dumps written before this format could not be
restored and are refused before anything is dropped.

Before it drops anything, a restore also looks for tables that the server
would refuse, and for detached tables. If it finds one, it names it and
nothing is changed. If a restore fails later, it goes on with the other
tables, and its error names every table that is missing or does not have all
its rows.
A node that is down does not stop a restore. It catches up when it is back.

A dump may take as long as it needs; it fails only when the server sends
nothing for 5 minutes. A dump that ClickHouse stops part way (a memory limit,
a killed query) is recorded as failed with the server's error and is not
listed, so it never replaces an older good backup.

Views and materialized views are restored without firing them twice. The
dump writes the tables first, each with its rows. Then come the views,
materialized views and dictionaries, each after the views it reads, as DDL
only (never `POPULATE`). A materialized view's `.inner_id.<uuid>` table is
not dumped, because the view recreates it. A materialized view with an
implicit inner table keeps its rows under the view's name, and they are
inserted right after the view is created. A `TO` view's rows are its target
table's, so the view has none of its own. A plain view has no rows. Tables
with an engine that keeps no rows of its own (`Distributed`, `Merge`,
`Buffer`, `Null`, external engines) are DDL only. A table with the engine
`Set`, and one that calls a table function (`CREATE TABLE … AS file(…)`),
is in the dump without its rows, and `flynn clickhouse:dump` names it. A
restore applies this
order to any dump, including one written before this change. So base,
target and inner tables come back with the source's row counts. A dump with
`POPULATE` in a materialized view is refused.

Each database is its own object:
`backups/<owner>/<resource UUID>/<timestamp>/<database>`.
Empty owner uses `cluster`. The schedule runs on the `clickhouse-backup`
discoverd leader, once a day per resource, with the first dump due
immediately. A postgres blobstore is refused in both hosted and
self-hosted mode. Run `flynn-host blobstore:set --migrate --delete` first.
`production:check` fails in both modes until a resource has a dump newer
than 24 hours plus one hour.

`flynn-host backup` does not contain the volume or these objects.

## Managing databases

Databases must be created before they can be used on a replicated cluster.

```text
# List databases
flynn clickhouse:databases

# Create a replicated database on every replica
flynn clickhouse:databases:create analytics

# Show tables in a database
flynn clickhouse:databases:info analytics

# Delete a database from every replica
flynn clickhouse:databases:destroy analytics
```

These commands call the clickhouse plugin API with a token for that one job
(NEW-90); the plugin runs the DDL through the instance admin API with the
instance's `APPLIANCE_KEY`, which the job never holds. An app user can run them
on the app's own instance: list and info need `app:resources:read`, create and
destroy `app:resources:write`; another app's instance is refused. With several
instances, add the instance name
(`flynn clickhouse:databases:create analytics clickhouse-harbor-48291`). The
names `system`, `default` and `information_schema` are refused.

Database DDL runs with `ON CLUSTER flynn`
and the `Replicated` database engine so schema changes are applied
consistently across replicas. The tenant user does not receive the `CLUSTER`
grant. Create
tables with `ReplicatedMergeTree` so data is replicated through Keeper; plain
`MergeTree` tables do not replicate, and a dump has only the rows of the node
behind `CLICKHOUSE_URL`. A `CREATE TABLE` without `ENGINE` makes a
`ReplicatedMergeTree`. For such a table, `CREATE TABLE ... AS SELECT` and
`CREATE MATERIALIZED VIEW ... POPULATE` fail with error 344: create it first and
then `INSERT INTO ... SELECT`. ClickHouse drops an insert into a replicated table
that is identical to a recent one; `insert_deduplicate = 0` turns that off for
one insert.

All `flynn clickhouse` commands run inside a container on the Flynn cluster.

### External access

Export ClickHouse on a TCP route with a stable hostname. The host firewall
opens that one port:

```text
flynn addons:expose clickhouse
# The cluster firewall will open that one port. Do not open 10000–29999 as a range.
```

The route leads to the native TLS port 9440. Clients use `clickhouse-client --secure
--port PORT` and the CA in `FLYNN_CLICKHOUSE_TRUSTED_CERT`. The certificate does not
name the domain of the route, so a client must check the chain and not the host name.

With `flynn addons:expose clickhouse --auto-tls` (needs ACME), or `--tls-mode terminate`
with `-c` and `-k`, clients see the certificate of the domain, and the router speaks TLS
to the node.

You can still create the route yourself:

```text
flynn -a $(flynn env:get FLYNN_CLICKHOUSE) route:add tcp --service $(flynn env:get FLYNN_CLICKHOUSE) --leader --domain clickhouse.example.com --tls-mode passthrough
```

The host daemon opens that port. Remove with `flynn addons:unexpose clickhouse`.
The daemon closes the port. See
[Production — Firewalling](../production.html.md#firewalling).

## Metrics

Each node serves `GET /metrics/log` on `FLYNN_METRICS_PORT=9180`. The dashboard
samples once per minute. See
[Plugins — Resource metrics line](../plugins.md#resource-metrics-line).

## Upgrades

Maintenance rolls the cluster one node at a time, and refuses to start while any
node is down or not a Keeper voter. The nodes of a resource without a key of its own
do not say whether they are voters: its first node moves when all are registered,
and the ones that moved answer for the rest.

### Maintenance

`flynn clickhouse:maintenance [--all] [<instances>]` moves the resources attached to
the current app onto the plugin's current image and engine. With one attached
resource the name is optional; otherwise pass a name, a comma-separated list,
or `--all`. A resource that is already current is reported as
`already current` and left running. `flynn-host clickhouse:maintenance
<name>|<list>|--all` does the same for any resource on the cluster.

Run it after each update of the plugin. An instance keeps its old image until then, so a
fix in the image, also one for security, does not reach it before. Images from before
December 2026 can show a password of the instance in the arguments of a process on its host. Maintenance does not change the passwords of an instance. To replace
them, make a new resource and copy the data into it.

The Overview page of the resource in the dashboard says whether it needs maintenance.

Both run `/bin/flynn-clickhouse-api task maintenance` in the plugin's current image: the `flynn`
form on your app with a token for that one job (it needs `app:resources:write` on
the app), the `flynn-host` form on `clickhouse-plugin` with the plugin's API key. The task asks `leader.clickhouse-plugin.discoverd`, the only instance that
starts maintenance. Set `MAINTENANCE_AUTO=true` on the plugin app to run
maintenance when the plugin starts.

Run maintenance after every plugin update, also when the engine version stays
the same. `plugin:update` does not touch running instances, and fixes in the
code around the engine come with the image.

Images of plugin releases up to v20261126.0.0 put the superuser password in the
arguments of `clickhouse-client` every minute, where the host's process list
shows it, and as plain text in `flynn.xml`, which every user in the container
can read. On its first start the new image writes `flynn.xml` with only a hash
of the password, and ClickHouse then replaces its own copy in
`preprocessed_configs/`. Maintenance ends this, but it does not change a
password. If someone may have seen one, make a new resource and move the data
there.

#### Resources made by an older plugin

`clickhouse:maintenance` also adds what such a resource lacks. A resource that lacks
something is not `already current`, even on the current image.

- Its own admin key (`APPLIANCE_KEY`), one for all its instances, instead of the
  cluster's keys. Without one its instances refuse every admin call.
- The CPU and memory limits of its database runtime, and
  `max_server_memory_usage` (`FLYNN_DB_MAX_SERVER_MEMORY_USAGE`) for that
  memory. The runtime was not recorded, so it is the one published runtime with
  the disk size of the volume, otherwise `small`.

Only what is missing is added. Limits from `flynn -a <instance> limit:set` and
settings in the instance's own env stay, and no limit gets lower. The app
runtime `small` (`limit:runtime`) counts as no limits, because the controller
gives it to every process without limits.

When an instance is not brought up to date, the answer says why, for example
because the runtimes could not be read. Run maintenance again then.
`already current` means that nothing is left to do.

#### A resource from before TLS was required

Older images also opened ports without TLS: 9000 and 8123 for clients, and 9009, 9181 and
9234 between the nodes. Such a resource changes with its next `clickhouse:maintenance`. A
plugin update alone changes nothing. As soon as that maintenance starts, a client without
TLS cannot connect any more, so look at your apps first:

- An app that uses `CLICKHOUSE_URL` or `CLICKHOUSE_PORT` already has the TLS address. It
  needs the CA in `FLYNN_CLICKHOUSE_TRUSTED_CERT`, as today.
- An app that connects to port 9000 or 8123 by its own setting must change to 9440 with
  TLS, or to `https` on 8443.
- A client of an exposed route must use TLS from then on. The route and its port stay, but
  the route leads to 9440 instead of 9000.
- A resource that was made with TLS off gave its apps addresses without TLS. Run
  `flynn addons:attach` for each app again after maintenance. It sets the CA and one more
  `FLYNN_CLICKHOUSE_<COLOR>_URL` with the new address. `CLICKHOUSE_URL` keeps the old one,
  so the app must use the new variable.

The nodes get the new image one at a time and then close the ports without TLS, one node at
a time. The resource keeps its rows and takes inserts, except for some seconds at each
restart, so a client must repeat an insert that fails. When maintenance says that a node
still has a port without TLS, run it again. A resource of several nodes cannot go back to
an older image after that.

## Dashboard

The ClickHouse data source page has the tabs Overview (with the Nodes
control), Metrics, Databases, and Backup.

The Overview's Provision, Detach and Destroy buttons go through the
controller as you (with your own dashboard sign-in, not the plugin's key), the
same as `flynn addons:create clickhouse`, `flynn addons:detach`
and `flynn addons:destroy`. Provision (Manage or Admin on the app) creates a
cluster owned by the app and sets its connection env on the app. An app that
is only attached to another app's cluster gets Detach (Manage or Admin), which
unbinds it and removes the env from that app; the cluster keeps running. The
owning app gets Destroy instead (Admin on the app), which asks you to type the
resource name and then deletes the cluster for every attached app.

## Safety

The ClickHouse appliance stores data on a persistent volume attached to each
node. Replication through Keeper provides durability across nodes in a
multi-node cluster. A one-node cluster has no availability guarantees; treat
that configuration as suitable for development and testing only.
