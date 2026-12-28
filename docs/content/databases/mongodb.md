---
title: MongoDB
layout: docs
---

# MongoDB

MongoDB is a Flynn **plugin** (not part of the bootstrap tarball). Install it on a
cluster host, then provision from an app. See [Plugins](../plugins.md).

```text
sudo flynn-host plugin:install mongodb --ref vX
sudo flynn-host plugin:install https://github.com/randy-girard/flynn-plugin-mongodb.git --ref vX
sudo flynn-host plugin:install ../flynn-plugin-mongodb
flynn addons:create mongodb
```

The plugin controller app is `mongodb-plugin` (`flynn-host ps`). The provider
API is `http://mongodb-plugin.discoverd/databases`. Provision with
`flynn addons:create mongodb`.

Each `flynn addons:create mongodb` starts a new instance: its own app, one
volume, and one node (a one-member replica set). It does not join another
tenant's set. `flynn mongodb:scale` grows that resource (see
[Scaling the cluster](#scaling-the-cluster)). The engine is MongoDB 7.0. The
image includes `mongod` 7.0.50 (ubuntu2204 build), database tools 100.20.1, and
`mongosh` 2.14.4 (not the legacy `mongo` shell). They are installed from
official tarballs vendored in the plugin repo and checked against SHA-256
sums; image builds do not use `repo.mongodb.org`.

Each resource gets a user with `dbOwner` on its own database. Provision stores a
connection budget (default 20) and rejects `max_connections` above
`MONGO_MAX_CONNECTIONS`. It does not change the server-wide
`maxIncomingConnections` setting. The provider sets `tenant_safe`. See
[Plugins](../plugins.md).

## Size

`flynn addons:create mongodb --runtime <name>` takes CPU, memory, and disk from a
database runtime (`flynn addons:types`; default `small`). After
`flynn-host db-runtime:allow-custom`, `--cpu`, `--memory`, and `--disk`
override the runtime's values one at a time (the runtime is then `custom`).
The CPU and memory are the instance job's limits; the WiredTiger cache (`cacheSizeGB`) is 50% of (memory limit - 1 GiB), at least 0.25 GB. Memory below
512 MB is refused. Check it with `db.serverStatus().wiredTiger.cache['maximum bytes configured']`. See
[database runtimes](../databases.html.md) for the rules.

## Usage

### Adding a database to an app

MongoDB is available after the operator installs the plugin. After you create
an app, provision a database with:

```text
flynn addons:create mongodb
```

This starts a new one-node replica set for the app and configures the app to
connect to it. The command returns after the instance is scheduled.

### Connecting to the database

Provisioning the database will add a few environment variables to your app
release. `MONGO_HOST`, `MONGO_PORT`, `MONGO_USER`, `MONGO_PWD`, and
`MONGO_DATABASE` provide connection details for the database and are used
automatically by many MongoDB clients. `FLYNN_MONGO` is the name of the
MongoDB app.

Every provision and attach sets `FLYNN_MONGODB_<COLOR>_URL` unless `--as NAME`
names the attachment (`NAME_URL`, or `FLYNN_MONGODB_<COLOR>_URL` when `--as` is a
color short name such as `AMBER`). A new provision also sets `DATABASE_URL`
when that key is free; attaching an existing resource does not. It is utilized
by some frameworks to configure database connections. It
points at `leader.<app>.discoverd` and stays the same across scaling and
failover. Every connection needs TLS (`mongod` runs in `requireTLS` mode), and nothing
turns that off. The URL carries `tls=true` and
`directConnection=true`. The app release also receives `FLYNN_MONGODB_TRUSTED_CERT`,
the CA of the instance, and clients must use it to verify the server certificate.
`leader.<app>.discoverd` is on that certificate. A resource from before December 2026
requires TLS [after its next maintenance](#a-resource-from-before-tls-was-required).

The server private key is never published in discoverd metadata (only the
public CA is). Instances created by older plugin releases published it under
`flynn-tls-key`; treat that key as exposed and rotate the instance certificate
(see the plugin README) after upgrading.

### Scaling the cluster

MongoDB has no followers or joined resources. Each resource is one cluster, and
`flynn addons:create mongodb --follow` is rejected. Change the number of nodes
with:

```text
flynn mongodb:scale <n> [<resource>]
```

`<n>` is 1 to 7. An even count is accepted with a warning: it tolerates no
more failures than the odd count below it.

`flynn-host mongodb:availability` is `manual` or `system`. Hosted clusters
start on `system`. Self-hosted clusters start on `manual`. Either cluster can
flip it, and `tenancy:mode` does not change it afterward. The same code runs
for a large self-hosted cluster.

`manual` starts one member and leaves the formation to `mongodb:scale`.
`system` grows each resource one member at a time up to three when three hosts
are registered, and up to the host count on a smaller cluster. It does not
shrink when set back to `manual`. On one or two hosts failover is unavailable.
A set is protected only while three members are live on three hosts. Losing one
of those hosts leaves a majority of two. Two members elect only while both are
up, because each member's vote defaults to 1.

The scheduler does not promote a tenant MongoDB app. Provision returns after
the first member is scheduled. The plugin adds the next member only after the
previous voter is committed, so create does not overlap an env flip.

* Scaling up from one node first deploys a release with `SINGLETON=false`,
  which briefly restarts the primary, then adds one member at a time.
* Scaling from more than one node back to 1 is rejected.
* Scaling down removes only async peers, never the primary or the sync peer.
  Each removed node is taken out of the replica set with `replSetReconfig`
  before it stops.
* The plugin reads each member's role and drains it through the member's
  admin API, authenticated with that resource's own `APPLIANCE_KEY` (never the
  cluster key). If a member refuses the key or cannot be reached,
  `mongodb:scale` fails with a message that names the resource, the member and
  the endpoint, for example `mongodb instance mongodb-harbor-48291: GET
  /status on member 10.0.0.5:27017: HTTP 401: authentication required`. It
  does not wait it out as "not ready". Rolling upgrades and an `env:set` on the
  resource app use the same key.

`DATABASE_URL` does not change when you scale.

The plugin checks each replica set every 30 seconds and records topology
changes as dashboard events `P19` (node added), `P20` (node removed), `P21`
(node rejoined), and `P22` (primary elected). Drift correction adds a missing
live peer back without a vote (`P21`) and removes at most one stale member per
pass (`P20`).

### Connecting to a console

To connect to a `mongosh` console for the database, run `flynn mongodb:cli`
(alias `flynn mongodb mongo`). This does not require the MongoDB client to be
installed locally or firewall/security changes, as it runs in a container on
the Flynn cluster.

The job connects from its environment (`MONGO_HOST`, `MONGO_USER`,
`MONGO_PWD`, `MONGO_DATABASE`). The password is never a job argument, so it is
not in the job's recorded arguments or the process list. Arguments after `--`
go to
`mongosh`. The console stays open unless they name a script (`--eval`,
`--file`, or a `.js` file). A host or credentials given there have no effect.

### Dumping and restoring

`flynn mongodb:dump` writes one `mongodump --archive --oplog` of
`leader.<instance>.discoverd` to the platform blobstore and prints a
timestamp. The dump includes every database except `local`, plus `admin`
users and roles. It runs as the instance superuser `flynn`, not the app
user, and uses `--ssl --sslCAFile`, verifying the server against that
instance's own CA (`MONGO_TLS_CA_CERT`). The password is not a process
argument. `-f` and `-q` are rejected. There is no dump file to download.

The dashboard's Databases, Users, dump and restore pages act on the signed-in app's own
instance (`leader.<instance>.discoverd`), never on the shared plugin appliance.
An app with no MongoDB resource gets a 404 there.

`flynn mongodb:backups` lists timestamps. `flynn mongodb:restore` restores
the newest onto that same primary with `mongorestore --archive --oplogReplay
--drop`. `flynn mongodb:restore <timestamp>` restores a listed timestamp. A
path or object id is rejected.

A restore first reads the whole archive and checks it. An archive that is cut
off or damaged is refused, and nothing is changed. `mongorestore` then replaces
one collection after the other. If it fails on the way, the error names the
collections that are not complete and those that are as before. Restore again
then.

The object key is `backups/<owner>/<resource UUID>/<timestamp>/archive`.
Empty owner uses `cluster`. The schedule runs on the `mongodb-backup`
discoverd leader, once a day per resource, with the first dump due
immediately. A postgres blobstore is refused in both hosted and
self-hosted mode. Run `flynn-host blobstore:set --migrate --delete` first.
`production:check` fails in both modes until a resource has a dump newer
than 24 hours plus one hour.

The dashboard Backup page lists those timestamps. It has no file input.
`flynn-host backup` does not contain the volume or this object. A
`mongodb.archive.gz` appliance dump is not this backup.

To copy a database to a MongoDB that is not Flynn, expose the instance and
run `mongodump` yourself. The Flynn command does not write that file.

### External access

Export the database on a TCP route with a stable hostname. The host firewall
opens that one port:

```text
flynn addons:expose mongodb
# The cluster firewall will open that one port. Do not open 10000–29999 as a range.
```

Default TLS mode is passthrough so `mongod` completes the TLS handshake
itself. External clients connect with `tls=true` and trust
`FLYNN_MONGODB_TRUSTED_CERT` (skip hostname verification if the route hostname is not
on the certificate). With `--auto-tls` (needs ACME), or `--tls-mode terminate` with `-c`
and `-k`, clients see the certificate of the domain instead, and the router speaks TLS
to `mongod`.

You can still create the route yourself, on the instance app (the value of
`FLYNN_MONGO`), not on an app named `mongodb`:

```text
flynn -a <instance-app> route:add tcp --service <instance-app> --leader --domain mongodb.example.com --tls-mode passthrough
```

The host daemon opens that port. Remove with `flynn addons:unexpose mongodb`.
The daemon closes the port. See
[Production — Firewalling](../production.html.md#firewalling).

## Metrics

Every instance release sets `FLYNN_METRICS_PORT=9180`. Each `mongod` job serves
`GET /metrics/log` on that port with these `sample#` series:
`service_available`, `connections`, `ops_per_sec`, `members`,
`healthy_members`, `replica_lag_seconds`, `mem_bytes`, and `wiredtiger_bytes`.
The dashboard sample also carries `db_size_bytes` and `index_size_bytes`, summed
from `dbStats` over user databases.
A key that fails to read is omitted. An unreachable `mongod` reports
`service_available=0 errors=1`. Dashboard samples are posted once per UTC
minute per controller resource. See
[Plugins — Resource metrics line](../plugins.md#resource-metrics-line).

## Upgrades

A plugin update rolls the replica set members one at a time, primary last,
through the sirenia deploy strategy. One-node resources have brief downtime.

### Maintenance

`flynn mongodb:maintenance [--all] [<instances>]` moves the resources attached to
the current app onto the plugin's current image and engine. With one attached
resource the name is optional; otherwise pass a name, a comma-separated list,
or `--all`. A resource that is already current is reported as
`already current` and left running. `flynn-host mongodb:maintenance
<name>|<list>|--all` does the same for any resource on the cluster.

The Overview page of the resource in the dashboard says whether it needs maintenance.

Both run `/bin/flynn-mongodb-api maintenance` in the plugin's current image:
the `flynn` form on your app with a token for that one job (it needs
`app:resources:write` on the app), the `flynn-host` form on `mongodb-plugin`
with the plugin's API key. The task asks `leader.mongodb-plugin.discoverd`, the
only instance that starts maintenance. Set `MAINTENANCE_AUTO=true` on the
plugin app to run maintenance when the plugin starts.

#### Resources made by an older plugin

`mongodb:maintenance` also adds what such a resource lacks. A resource that lacks
something is not `already current`, even on the current image.

- Its own admin key (`APPLIANCE_KEY`), one for all its instances, instead of the
  cluster's keys. Without one its instances refuse every admin call.
- The CPU and memory limits of its database runtime, and the WiredTiger cache
  (`FLYNN_DB_WIREDTIGER_CACHE_GB`) for that memory. The runtime was not
  recorded, so it is the one published runtime with the disk size of the volume,
  otherwise `small`.

Only what is missing is added. Limits from `flynn -a <instance> limit:set` and
settings in the instance's own env stay, and no limit gets lower. The app
runtime `small` (`limit:runtime`) counts as no limits, because the controller
gives it to every process without limits.

When an instance is not brought up to date, the answer says why, for example
because the runtimes could not be read. Run maintenance again then.
`already current` means that nothing is left to do.

A replica set without a key cannot get one this way: its members refuse to be
replaced one at a time. Maintenance leaves it running and says so. Back it up,
make a new resource and restore the backup there. A set of one member works.

#### A resource from before TLS was required

Older images ran `mongod` in `preferTLS` mode, which also takes a client without TLS.
Such a resource changes with its next `mongodb:maintenance`. A plugin update alone
changes nothing. Before you run maintenance, look at your apps:

- An app that uses `DATABASE_URL` or `FLYNN_MONGODB_<COLOR>_URL` needs no change.
- An app that builds its own connection string from `MONGO_HOST`, `MONGO_USER` and
  `MONGO_PWD` needs `tls=true` and the CA in `FLYNN_MONGODB_TRUSTED_CERT`. Without that
  it cannot connect any more.
- The same holds for clients of an exposed route. The route and its port stay.

Members change one at a time, the primary last. The set keeps a primary and takes
writes. Afterwards the resource needs a plugin of the same version or a later one.

## Dashboard

The MongoDB data source page has the tabs Overview (attached apps and Nodes),
Metrics, Databases, Users, and Backup.

The Overview's Provision, Detach and Destroy buttons go through the
controller as you (with your own dashboard sign-in, not the plugin's key), the
same as `flynn addons:create mongodb`, `flynn addons:detach`
and `flynn addons:destroy`. Provision (Manage or Admin on the app) creates a
database owned by the app and sets its connection env on the app. An app that
is only attached to another app's database gets Detach (Manage or Admin), which
unbinds it and removes the env from that app; the database keeps running. The
owning app gets Destroy instead (Admin on the app), which asks you to type the
resource name and then deletes the database for every attached app.

## Safety

Every member runs with authorization and authenticates to the other members
with a shared keyfile; mongod never runs with authorization off. While a
member starts, setup (creating the first user, repairing its own replica-set
address) runs on a mongod that listens on the job's loopback address only, and
the member's network address refuses connections until the serving mongod is
up.

A one-node resource does not fail over. After `mongodb:scale` above 1, or
after the scheduler has promoted the resource on a three-host cluster, loss of
the primary can elect another member. The replica
set is [asynchronous](https://docs.mongodb.com/manual/replication/) by
default.

To guarantee durability of writes, the [majority write
concern](https://docs.mongodb.com/manual/reference/write-concern/) should be
used. This will ensure writes are replicated before being acknowledged by the
client. If read consistency/isolation is required then the [majority read
concern](https://docs.mongodb.com/manual/reference/read-concern/) must also be
utilised. This setting ensures writes can only be read if they have been
committed to the other cluster members, it is otherwise possible to return
uncommitted data and potentially stale reads.
