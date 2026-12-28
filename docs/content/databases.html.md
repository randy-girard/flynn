---
title: Databases
layout: docs
---

# Databases

The **platform Postgres appliance** (system app `postgres`) is the database
bootstrap starts for the controller, blobstore, and other system apps. It is
not a tenant database.

**Tenant Postgres** is the catalog plugin `flynn-plugin-postgres`. Install it
with `flynn-host plugin:install postgres`, then provision with
`flynn addons:create postgres`. That command does not create a role on the
platform appliance.

Other engines (Redis, MariaDB, MongoDB, Kafka, ClickHouse) are also
**plugins**: the operator installs them with
[`flynn-host plugin:install`](plugins.md) from a sibling repo or git URL. The
user `flynn` CLI only shows those commands after the plugin is installed on the
cluster. Command syntax lives on the plugin (`flynn-plugin.json` `cli`); the
CLI fetches it from the cluster and runs matching actions as controller jobs.

In some cases it is not possible to meet the strict guarantees of a 'CP' system
under [CAP theorem](https://en.wikipedia.org/wiki/CAP_theorem) due to
limitations in the database software we are wrapping. This is noted specifically
in the Safety section of the documentation for the database in question.

Flynn's databases are currently designed with staging, testing, development, and
small-scale production workloads in mind. They are not currently suitable for
storing large amounts of data. We are in the process of making them usable for
all use cases, including high volume, large dataset workloads.

## Appliances

Provision with `flynn addons:create <provider>`. With no app selected, or with
`--unattached`, the resource is created on its own. It is owned by
`--owner <handle>` when that is set, otherwise by `flynn context`. The handle
can be your user or an organization. With neither, it is owned by your
personal account. Attach it later with
`flynn -a <app> addons:attach <name>`. Connection details are injected as
environment variables when it is attached. User jobs may resolve the **leader**
hostname Flynn puts in *that app's* URLs (`REDIS_URL`, `DATABASE_URL`, …).
Another app's isolated datastore, internal names such as `postgres.discoverd`,
and `$APP-$TYPE.discoverd` do not resolve from user jobs.

Only the jobs of an app with the add-on can connect to it. The firewall drops every other
connection from a user job, also one to the IP address of the database. To let another app
in, attach the add-on to it, or [expose](#external-tls-access) it. Jobs that run when an
add-on is attached or detached keep what they had: `flynn addons:attach` and
`addons:detach` deploy new ones. See
[Security](security.md#attached-datastores).

| Provider | Engine | Topology |
| --- | --- | --- |
| platform `postgres` app | PostgreSQL 16 (PostGIS, pgRouting, TimescaleDB) | HA: primary + synchronous replica + async chain. **Not** `addons:create postgres`. System apps only |
| [`postgres`](databases/postgres.md) | PostgreSQL 16 (plugin) | One node, own app and volume. `flynn addons:create postgres` after `flynn-host plugin:install postgres`. Not sirenia |
| [`mysql`](databases/mysql.md) | MariaDB 10.11 | One node, own app and volume. Optional async follower. A third host does not add peers |
| [`mongodb`](databases/mongodb.md) | MongoDB 7.0 | One node, own app and volume. `mongodb:availability system` grows that set one member at a time up to three on three hosts |
| [`redis`](databases/redis.md) | Redis (Ubuntu 24.04 package) | Single process; AOF on a volume, no replicas, not in cluster backup |
| [`kafka`](databases/kafka.md) | Apache Kafka 3.9 (KRaft, no ZooKeeper) | One broker until `kafka:scale` or `kafka:availability system` |
| [`clickhouse`](databases/clickhouse.md) | ClickHouse with ClickHouse Keeper | One replica until `clickhouse:scale` or `clickhouse:availability system` |

The tenant Postgres plugin, MySQL, Redis, Kafka, and ClickHouse do not use the
sirenia state machine described below. MongoDB runs sirenia inside each
resource, which is not that platform appliance. See each page for safety notes.

A new single-node database (one process and a volume that stays after the
process stops) is placed on the host that already runs the fewest of those
jobs. Hosted and self-hosted clusters use the same rule, including a large
self-hosted cluster. `tenancy:mode` does not change it. An existing volume
stays on the host that created it, including when that host is over the cap
below, and lowering the cap does not move it.

`flynn-host tags:set <host> flynn-max-persistent-singletons=<n>` limits how
many of those jobs a host will accept. Omit the tag, or set `unlimited`, and
the host has no cap. `0`, `off`, `none`, and `auto` are also no cap. The
value is stored in `host.json`, so a host restart and a rolling update keep
it. This is not `flynn-max-processes`, which still caps tenant processes
first. HA peers that must land on different hosts are not counted and are
not placed by this rule. When every eligible host is at the cap, the new
database stays blocked until one of these jobs stops and is not replaced, a
host is added, or the tag is raised. `flynn-host production:check` warns in
either tenancy mode while any host has no numeric cap. The check does not
write the tag.

## Database runtimes

A database runtime is a name plus CPU, memory, and disk for one engine
(`postgres`, `redis`, `mysql`, `mongodb`, `kafka`, `clickhouse`). The
MySQL provider on `addons:create` is `mysql` (`mariadb` is an install alias).
These are **not** app process runtimes. `flynn-host runtime` and
`flynn limit:runtime` size app processes only. Database runtimes are listed
and edited with `flynn-host db-runtime`.

Each engine's `small`, `medium`, and `large` sizes are published when that
database plugin is installed (`flynn-host plugin:install postgres`, and the
same for mysql, mongodb, redis, kafka, clickhouse). Uninstalling the plugin
removes those runtimes. Redis `small` disk is 1GB; Postgres `small` disk is 10GB.

| Engine | small | medium | large |
| --- | --- | --- | --- |
| postgres | 500 milliCPU, 512MB, 10GB | 1000 milliCPU, 1GB, 50GB | 2000 milliCPU, 2GB, 100GB |
| redis | 250 milliCPU, 256MB, 1GB | 500 milliCPU, 512MB, 5GB | 1000 milliCPU, 1GB, 10GB |
| mysql | 500 milliCPU, 512MB, 8GB | 1000 milliCPU, 1GB, 32GB | 2000 milliCPU, 2GB, 80GB |
| mongodb | 500 milliCPU, 1GB, 16GB | 1000 milliCPU, 2GB, 64GB | 2000 milliCPU, 4GB, 200GB |
| kafka | 1000 milliCPU, 1GB, 20GB | 2000 milliCPU, 2GB, 100GB | 4000 milliCPU, 4GB, 500GB |
| clickhouse | 1000 milliCPU, 2GB, 32GB | 2000 milliCPU, 4GB, 128GB | 4000 milliCPU, 8GB, 500GB |

```text
flynn addons:create redis
flynn addons:create redis --runtime medium
sudo flynn-host db-runtime
sudo flynn-host db-runtime:create --memory 1GB --cpu 500 --disk 20GB redis cache
sudo flynn-host db-runtime:create --memory 1GB --cpu 500 --disk 20GB --dedicated --tag role=database,size=small postgres db-small
sudo flynn-host db-runtime:create --memory 8GB --cpu 2000 --disk 100GB --dedicated --tag role=database,size=large postgres db-large
sudo flynn-host db-runtime:update --disk 2GB redis small
sudo flynn-host db-runtime:remove redis cache
```

`--dedicated` marks a runtime as a reserved, node-sized instance. The
name is only a label, so you can publish more than one dedicated size
(`db-small`, `db-large`) and pin each with `--tag` to a different node.
Omitting `--runtime` uses `small`. There is no controller table for these
definitions. Plugin install writes builtins into `/etc/flynn/db-runtimes.json`
(`FLYNN_DB_RUNTIMES` overrides the path) and the controller catalog. Plugin
uninstall drops that engine's runtimes, including builtins. Admin
creates, updates, removals, and the custom-size switch use that same file.
`flynn addons:create` reads the controller catalog. On a cluster with no
database plugins installed, no database runtimes are published.

The runtime's disk is the size of the instance's data volume: the ZFS
refquota set when the volume is created. A raw `--disk` sets it for that
one resource, and the provider rejects a raw disk unless custom sizes are
allowed, even when the CLI is bypassed. A follower gets its own runtime's
disk or its leader's volume size, whichever is larger, so a replica always
has room for the leader's data. Members added by `mongodb:scale`, `kafka:scale`, and
`clickhouse:scale` get the resource's size. A volume with no size gets the
host default, 20 GiB.

The controller records each volume's size (`size`, bytes, on `GET /volumes`
and `GET /apps/:id/volumes`), and `flynn volume`, `flynn volume:show` and
`flynn-host volume:list` print it. Volumes recorded before the controller
stored sizes are filled in from the host when the scheduler next follows
that host (for example after `flynn-host update`). A legacy volume created
without a refquota stays at 0 and prints `-`.

Changing a definition does not resize instances already created from it.
Provision a new resource to get a new size: the disk of an instance cannot
change. A cluster admin can change its CPU and memory (below).
Volumes that already exist keep their size, including instances created
before the plugins applied the runtime's disk (those have 20 GiB).

The runtime's CPU and memory are the instance process's limits
(`flynn -a <instance-app> release:show --json`, `processes.*.resources`) for
every engine, including Kafka and ClickHouse. A dedicated runtime also
reserves them on the host. The plugin sizes the engine from the memory
limit, so a larger limit is used and a smaller one still starts:

| Engine | Setting from the memory limit |
| --- | --- |
| postgres | `shared_buffers` 25%, `effective_cache_size` 75% |
| mysql | `innodb_buffer_pool_size` 50% |
| redis | `maxmemory` 75% |
| mongodb | WiredTiger `cacheSizeGB` 50% of (limit - 1 GiB), at least 0.25 |
| kafka | JVM heap 50% (`-Xms` = `-Xmx`) |
| clickhouse | `max_server_memory_usage` 80% |

The settings are computed when the instance release is created
(`FLYNN_DB_*` and `KAFKA_HEAP_OPTS` on that release); an instance created
before keeps the engine's own defaults until the plugin's `maintenance`
command adds them or it is replaced.

`flynn -a <instance-app> limit:runtime <engine> large` (or `limit:set <engine>
memory=2GB`, or the dashboard) changes the limits of an instance and restarts it.
`limit:set` is refused unless a cluster admin has enabled
[custom limits](apps.md#limits); `limit:runtime` works without. The controller
then computes the settings again for the new memory limit. A setting that you
changed yourself in the instance's env stays as it is.

Tenants cannot set raw `--cpu`, `--memory`, or `--disk`, and they cannot
request a runtime name that is not published. A cluster admin allows raw
sizes with `sudo flynn-host db-runtime:allow-custom`. Each raw value then
overrides the `--runtime` value (default `small`) on its own, so
`flynn addons:create redis --cpu 300 --memory 384MB` keeps small's disk; the
instance's runtime is `custom`, and a follower or upgrade copy of it keeps the
leader's CPU and memory. The provider checks the values again (the provider
config comes from the tenant), and refuses CPU below 100 milliCPU and memory
below the engine minimum: redis 64 MB, postgres 128 MB, mysql 256 MB, mongodb
and kafka 512 MB, clickhouse 1 GB.

On a single-host cluster, the **platform** Postgres appliance runs one peer
(`SINGLETON=true`). When a third host joins, the scheduler promotes that
appliance to a three-peer set. Tenant MySQL stays one node per resource; a
follower is a separate async replica. Tenant MongoDB, Kafka, and ClickHouse
start at one member. `flynn-host mongodb:availability system` (and the Kafka
and ClickHouse commands) grows each resource one member at a time up to three
when three hosts are registered. The scheduler does not do that. `manual` is
the self-hosted default and leaves scale to the operator. Hosted and
self-hosted clusters use the same path. Tenant Postgres from the plugin stays
one node per resource; resize is follow, wait, promote.

## External TLS access

HTTP apps get a hostname on the cluster domain. Datastores use the same idea on
the lowest free TCP port in 10000–29999. From the app that owns the resource:

```text
flynn addons:expose postgres
# The cluster firewall will open TCP 10000.
```

Do not open 10000–29999, or the older router pre-bind 3000–3500, as a range.
One live route is one UFW allow.

Default hostname is `<service>.<cluster-domain>` (for example
`postgres.example.com`). Default TLS mode is **passthrough**: the router
forwards bytes, and the client and the instance speak TLS with each other. The client
needs the CA of the instance (`FLYNN_<TYPE>_TRUSTED_CERT` on the app). With
**terminate** (`--auto-tls` or a manual cert) the client sees the certificate of the
router, and the router speaks TLS to the instance. Only MongoDB and ClickHouse take
that: a Postgres or MySQL client begins without TLS, and a Kafka client goes on to the
addresses of the brokers. There is no route without TLS.

An instance from before TLS was required keeps its route and port. The route leads to a
port that takes only TLS from the next `<engine>:maintenance` of the instance on. For
ClickHouse and Redis that is another port than before (9440 and not 9000, 16379 and not
6379), so their external clients must change at that time.

In-cluster jobs keep using the `*.discoverd` names in `DATABASE_URL` /
`REDIS_URL` / similar. Those names do not need a TCP route. New provisioned
Postgres URLs use `sslmode=require`. A Postgres instance refuses `sslmode=disable`,
also through a TCP route, from its next `pg:maintenance` on.

While a datastore is exposed, everybody who knows its password can connect on that port, also
the jobs of apps that it is not attached to. They connect to the hostname and port of the
route, not to the address of the database.

Remove the route with `flynn addons:unexpose <provider>`. The host daemon
closes that port. Run `sudo flynn-host firewall:unexpose PORT` only if you
pinned it with `firewall:expose`. Details are on each engine page and
in [Production — Firewalling](production.html.md#firewalling).

## Per-instance ports

`flynn addons:create` for the tenant Postgres plugin, Redis, MariaDB (`mysql`),
MongoDB, Kafka, and ClickHouse stores a TCP port from 3000–3500 on that
resource. The controller picks the lowest free port and inserts the resource
in one database transaction under an advisory lock, and a unique index keeps
two live resources from holding one port, so concurrent `addons:create` calls,
on one controller or several, get different ports. A `PUT` that gives a
resource another resource's port is refused, and one that leaves the port out keeps
it. Deleting the resource frees its port. Two resources that got one port from a controller before CORE-39 keep it, and
share one firewall port on the hosts. `flynn-host tenancy:check` lists the one that does
not hold the port (`port`). Make a backup of it, destroy it with `flynn addons:destroy`
and create it again: the new one gets a port of its own. The range is shared by every instance-port provider, so the cluster
holds at most 501 such instances at once; the next `addons:create` fails with
`instance port range exhausted` until one is destroyed. The platform Postgres
appliance does not get one. The port is
`FLYNN_INSTANCE_PORT`. `FLYNN_INSTANCE_ID` is the resource's external id.
Both are returned in the app environment with the connection URL.

In-cluster clients use the discoverd hostname in that URL. The discoverd URL
keeps the service port (`5432`, `6379`, and so on). The host port is the
external path: clients outside the cluster connect to a host that is running
this instance, on `FLYNN_INSTANCE_PORT`.

`flynn-host` opens that port only on hosts where this instance's processes
are running. The instance job carries `flynn-instance.id` and
`flynn-instance.port`. A datastore job may instead set `flynn-datastore=true`
and carry `FLYNN_INSTANCE_ID` / `FLYNN_INSTANCE_PORT` in its own environment.
An app that only received those variables from the resource does not open the
port. Every 15 seconds the host rebuilds the expose set from the jobs it is
running. After a scale, failover, or reschedule, that sync opens the port on
the new host and closes it on the host that no longer runs the job.

The plan for an instance lists that instance's port and the hosts running it.
It does not list another instance's port. The allow is for this process on
this host. Two instances on one host are two ports. A shared listener does
not demultiplex tenants.

## State Machine Design

The Flynn database appliances are designed with a few goals in mind:

1. Acknowledged writes must not be lost and must be consistent.
1. Network partitions must be tolerated without corrupting data. There should be
   no potential for split-brain or other data-mangling failures.
1. When a failure occurs, the appliance should transition into an available
   configuration without operator intervention if it can do so safely.

 The appliance is a cluster of three or more database instances where:

- One member of the cluster, the _primary_, serves consistent reads and writes.
- The primary has synchronous replication to a single member called the _sync_.
  Write transactions are not acknowledged to client until they have been added
  to the sync's transaction log.
- Replicating from the sync is a daisy chain of one or more _async_ instances,
  which replicate changes asynchronously from their upstream link in the chain.
- If possible, the system automatically reconfigures itself after failures to
  maximize uptime and never lose data.

In the face of an arbitrary failure or maintenance action, the cluster can
temporarily lose the ability to handle writes and consistent reads. Eventually
consistent reads are always available from the sync and async instances.

If the primary fails, the sync sees this and promotes itself to primary,
converting the async replicating from it to the new sync. Writes are not
accepted until the new sync has caught up. A variety of safety conditions are in
place so that a promotion will never cause writes to be lost or split brain to
occur.

Rolling deploys of an HA appliance start each replacement peer and wait for it
to join the async chain and catch up **before** stopping the peer it replaces.
A new peer is appended at the tail of that chain and replicates from the
current tail. The deploy waits for that tail's base backup to finish and until
it is less than 16 MB of WAL behind, then stops the old peer. That keeps the backup source and the rest of the replica
set up during the copy; writes still pause for a few seconds when the old
sync is stopped and sirenia promotes the async, which is the same window a
sync failure already causes.

A peer whose data is too old to catch up makes a new copy next to it. When the volume
has no room for both, an async deletes its old data first. A sync takes its data back to
where it parted from the primary (`pg_rewind`) and follows from there. When that is not
possible, it deletes its data only when the async has a copy. Without one it keeps the
data, says so in its log and does not catch up until the volume has more room.

A peer is identified by the ID stored on its data volume, not by its address.
When a job is replaced and the new job reuses the volume, discoverd can list
the old and the new address for a short time. Sirenia counts that peer once
and uses its newest registration, so a peer never appears twice in the chain
and never becomes its own downstream.

The cluster state is maintained by the primary and stored in discoverd. The
discoverd DNS and HTTP APIs expose the current primary instance.

This design is heavily based on the prior work done by Joyent on the [Manatee
state machine](https://github.com/joyent/manatee-state-machine).

Flynn comes with a cluster configured with three instances by default. If an
instance fails, the scheduler will create a new instance and the cluster will be
reconfigured by the primary without operator intervention.
