---
title: Kafka
layout: docs
---

# Kafka

Kafka is a Flynn **plugin** (not part of the bootstrap tarball). Install it on a
cluster host, then provision from an app. See [Plugins](../plugins.md).

```text
sudo flynn-host plugin:install kafka --ref vX
sudo flynn-host plugin:install https://github.com/randy-girard/flynn-plugin-kafka.git --ref vX
sudo flynn-host plugin:install ../flynn-plugin-kafka
flynn addons:create kafka
```

The controller app is `kafka-plugin` (`flynn-host ps`, `flynn -a kafka-plugin`).
Provider name stays `kafka`.

The plugin provisions an [Apache Kafka](https://kafka.apache.org) cluster that
runs in [KRaft mode](https://kafka.apache.org/documentation/#kraft) (no
ZooKeeper). A cluster is spread across the nodes of your Flynn install. The
KRaft controller quorum has one voter below three brokers and three voters from
three brokers on; the other brokers are observers. With two brokers, losing the
single voter stops metadata changes until it returns.

The image installs Kafka 4.4.0 (Scala 2.13) from
`img/kafka_${SCALA_VERSION}-${KAFKA_VERSION}.tgz`, vendored in the plugin repo
in split parts and checked against a SHA-512 sum.

Topics are **not** created automatically. Auto topic creation is disabled on the
brokers, so a topic must be created with the `flynn kafka` CLI before any
producer or consumer can use it.

Each resource is its own cluster and gets its own SCRAM-SHA-256 user. That
user may create any topic or consumer group on the cluster. The client
listener requires SASL. The broker admin principal is not returned to the app.
The provider sets `tenant_safe`, so hosted tenants may provision it. See
[Plugins](../plugins.md).

## Size

`flynn addons:create kafka --runtime <name>` takes CPU, memory, and disk from a
database runtime (`flynn addons:types`; default `small`). After
`flynn-host db-runtime:allow-custom`, `--cpu`, `--memory`, and `--disk`
override the runtime's values one at a time (the runtime is then `custom`).
The CPU and memory are the instance job's limits; the broker JVM heap is 50% of the memory limit (`KAFKA_HEAP_OPTS=-Xms..m -Xmx..m`); the rest is page cache. Memory below
512 MB is refused. See
[database runtimes](../databases.html.md) for the rules.

## Usage

### Adding a cluster to an app

Kafka is available after the operator installs the plugin. After you create an
app, provision a cluster with:

```text
flynn addons:create kafka
```

This provisions a Kafka cluster as a Flynn app and configures your application
to connect to it. If provisioning fails partway, the plugin deletes the new
cluster app, so a failed `addons:create` does not leave a broker running.

### Scaling the cluster

Kafka has no followers, joined resources, or MirrorMaker copies. Each resource
is one cluster, and `flynn addons:create kafka --follow` is rejected. Change the
number of brokers with:

```text
flynn kafka:scale <n> [<resource>]
```

Do not use `flynn scale` on the cluster's app: it moves no data off a broker before
that stops, and an unfinished upgrade starts the broker again. `<n>` is 1 to 9. Each new broker joins before the next one starts. Replication
factor and `min.insync.replicas` follow the brokers that have joined:
`min(brokers, 3)` and one less than that. RF 3 and `min.insync.replicas` 2 are
used only when three brokers are in. A topic create that asks for RF 3 while
two brokers are up fails. The plugin does not set producer `acks`.
`min.insync.replicas` applies only to `acks=all`. Two brokers keep one
controller voter, not two.

`flynn-host kafka:availability` is `manual` or `system`, with the same default
and the same path on hosted and self-hosted clusters as
[MongoDB](mongodb.md#scaling-the-cluster). `system` does not shrink when set
back to `manual`. On one or two hosts failover is unavailable. A down broker
keeps its volume and is not given a new id. Scaling down drains each removed
broker first, and removes a broker that is down before one that is up. A scale
that would add a broker while one is down, or keep one that is down, is refused:
scale to the number of brokers that are up to remove the ones that are gone. A
scale is also refused while a running broker is not registered with the cluster.
A scale to the same number changes nothing on a healthy cluster. A scale
finishes with a one-at-a-time broker roll; each broker keeps its volume and node
id. A scale that removes the broker whose update failed also undoes that update
on the other brokers. The volume of a removed broker is given up and destroyed
about ten minutes later. A broker rejoins automatically when its Flynn
host returns or its job is rescheduled. The dashboard records topology changes
as events `P19` (node added), `P20` (node removed), `P21` (node rejoined), and
`P22` (active controller changed). Manual scale may place more than one broker
on a host.

### Connecting to the cluster

Provisioning adds several environment variables to your app release. Every
provision and attach also sets `FLYNN_KAFKA_<COLOR>_URL` unless `--as NAME` names
the attachment (`NAME_URL`, or `FLYNN_KAFKA_<COLOR>_URL` when `--as` is a color
short name such as `AMBER`). A new provision also sets `KAFKA_URL` when that key
is free; attaching an existing resource does not.

* `KAFKA_URL` / `KAFKA_BROKER_URLS` — connection URL(s) for the cluster. The
  scheme is `kafka+ssl://`.
* `FLYNN_KAFKA_BOOTSTRAP_SERVERS` — `host:port` bootstrap list for Kafka clients.
* `KAFKA_HOST`, `KAFKA_PORT` — the discoverd host and client port.

New provisions use `kafka+ssl://leader.<cluster>.discoverd:9092` for
`KAFKA_URL`, `KAFKA_BROKER_URLS`, and `FLYNN_KAFKA_BOOTSTRAP_SERVERS`, and
`leader.<cluster>.discoverd` for `KAFKA_HOST`. User jobs cannot resolve the
bare `<cluster>.discoverd` name (discoverd returns NXDOMAIN). One leader is
enough to bootstrap; clients learn the other brokers from metadata. When the
broker that holds the name stops, another one takes it at once; when its host
dies, after 10 to 30 seconds. The broker
certificate covers `leader.<cluster>.discoverd`.

The app release also receives `FLYNN_KAFKA_TLS_ENABLED`, `FLYNN_KAFKA_TRUSTED_CERT`,
`FLYNN_KAFKA_CLIENT_CERT`, `FLYNN_KAFKA_CLIENT_CERT_KEY`, `FLYNN_KAFKA_SASL_MECHANISM`,
`FLYNN_KAFKA_SASL_USERNAME`, and `FLYNN_KAFKA_SASL_PASSWORD`. A client needs TLS and
this SCRAM login (`SASL_SSL`), so a URL alone cannot connect. Topic and group names
are not prefixed.

* `FLYNN_KAFKA_TRUSTED_CERT` — the cluster CA certificate (PEM). Use this as your
  client's trust store.
* `FLYNN_KAFKA_CLIENT_CERT`, `FLYNN_KAFKA_CLIENT_CERT_KEY` — a client certificate and
  private key (PEM). A client can present them. A broker does not ask for them.
* `FLYNN_KAFKA_TLS_ENABLED` — always `true`.

Because brokers advertise dynamic per-node IP addresses, clients validate the
broker certificate against the cluster CA rather than by hostname. Set
`ssl.endpoint.identification.algorithm` to an empty string in your client
configuration.

### Dumping and restoring

`flynn kafka:dump` copies user-topic records into the platform blobstore and
prints a timestamp. Internal topics, consumer-group offsets, and the KRaft
log under `/data/kraft-logs` (including `meta.properties`) are not in the
object. The SASL password and client key stay out of the object and out of
the process arguments. `-f` and `-q` are rejected. There is no dump file to
download. With a postgres blobstore `kafka:dump` is refused, and the Backup page of the
dashboard downloads the records as a file and restores from one.

`flynn kafka:backups` lists timestamps. `flynn kafka:restore` restores the
newest onto that cluster. `flynn kafka:restore [<resource>] <timestamp>`
restores a listed timestamp. Replication is `min(saved, brokers up)`, and at least 1. A path or
object id is rejected.

Records are copied with the Kafka protocol, not the console tools: each keeps
its partition, timestamp, headers, and its key and value as bytes, with a
null key or a tombstone kept apart from an empty one. A restore writes
records with new offsets, so it refuses any topic that already has records
(checked for every topic before anything is written). Delete those topics
with `flynn kafka:topics:destroy` first, or append anyway with
`flynn kafka:restore [<resource>] [<timestamp>] --force` (the plugin API and
the dashboard have the same switch).

Kafka 4 does not take some topic settings of Kafka 3.9. A restore into Kafka 4 leaves
`message.format.version` and `message.downconversion.enable` out, writes
`message.timestamp.difference.max.ms` as `message.timestamp.before.max.ms` and
`message.timestamp.after.max.ms`, raises a `segment.bytes` below 1 MiB, and says so. A
topic with a record of more than 16 MiB gets a `max.decompressed.message.bytes` that
fits. When the topic is already there and does not take the record, the restore stops
before it writes anything. A restore that fails later names the settings that it changed
too.

A restored record keeps its time, except in a topic where Kafka would delete
records for it (older than `retention.ms`, or less than an hour from it) or
refuse them (`message.timestamp.before.max.ms`, `message.timestamp.after.max.ms`).
All records of such a topic get the time of the restore, and the command names
the topic. `--keep-timestamps` keeps the time in every topic and warns about
records that Kafka will delete; `--new-timestamps` gives every record the time
of the restore.

One record may have 32 MiB, and the settings of all topics together 32 MiB. A
backup file uploaded on the dashboard may have 512 MiB. Dumps and restores go
through a file on the `/tmp` volume of the Kafka API, so its host needs free
disk of about 1.5 times the size of the records.

The object key is `backups/<owner>/<resource UUID>/<timestamp>/records`.
Empty owner uses `cluster`. The schedule runs on the `kafka-backup`
discoverd leader, once a day per resource, with the first dump due
immediately. A postgres blobstore is refused in both hosted and
self-hosted mode. Run `flynn-host blobstore:set --migrate --delete` first.
`production:check` fails in both modes until a resource has a dump newer
than 24 hours plus one hour.

`flynn-host backup` does not contain the volume or this object.

## Transport security (TLS)

TLS is handled with a private certificate authority that is generated when the
cluster is provisioned — there is no dependency on public DNS or Let's Encrypt,
which cannot validate the internal `.discoverd` addresses the cluster uses.

Kafka is configured with three listeners:

| Traffic | Listener | Protocol |
| --- | --- | --- |
| Application / external clients | `CLIENT` (9092) | SASL_SSL |
| Broker ↔ broker | `INTERNAL_TLS` (9096) | SASL_SSL (internal only) |
| KRaft controller quorum | `CONTROLLER_TLS` (9097) | SASL_SSL (internal only) |

Every connection needs TLS, and nothing turns that off. A broker without certificates
does not start. The brokers log in to each other with a password that no app gets.

## Managing topics

Topics must be created before they can be used.

```text
# List topics
flynn kafka:topics

# Create a topic with 12 partitions, replication factor 3 and 7 days retention
flynn kafka:topics:create events --partitions 12 --replication 3 --retention 7d

# Create a compacted topic with an arbitrary Kafka topic config
flynn kafka:topics:create audit --config cleanup.policy=compact --config max.message.bytes=2000000

# Describe a topic (partitions, replicas, in-sync replicas and config)
flynn kafka:topics:info events

# Change a topic's configuration
flynn kafka:topics:configure events --retention 30d --config cleanup.policy=compact

# Delete a topic and all of its data
flynn kafka:topics:destroy events
```

These commands run in a cluster job as the resource's SASL user, over its
client certificate, from the app's `FLYNN_KAFKA_*` attachment env.

The `--retention` flag accepts a duration such as `168h` or `7d` and is
translated into the `retention.ms` topic config. Any Kafka topic setting can be
supplied with one or more `--config key=value` flags.

A broker refuses a compressed record that is larger than 16 MiB when it is unpacked.
`--config max.decompressed.message.bytes=<bytes>` changes that for a topic.

## Managing consumer groups

```text
# List consumer groups
flynn kafka:consumer-groups

# Register a consumer group against a topic (seeds earliest offsets by default)
flynn kafka:consumer-groups:create workers events

# Seed at the latest offset, a specific offset, a timestamp, or a relative shift
flynn kafka:consumer-groups:create workers events --to-latest
flynn kafka:consumer-groups:create workers events --to-offset 12
flynn kafka:consumer-groups:create workers events --to-datetime 2024-01-01T00:00:00.000
flynn kafka:consumer-groups:create workers events --shift-by -1

# Describe a group's offsets and lag
flynn kafka:consumer-groups:info workers

# Delete a group
flynn kafka:consumer-groups:destroy workers
```

Kafka has no explicit "create group" operation; `kafka:consumer-groups:create` seeds
committed offsets for the topic's partitions to register the group. The default is
`--to-earliest`. Pass `--to-latest`, `--to-offset`, `--to-datetime`, or `--shift-by`
to choose a different reset, the same flags as `kafka-consumer-groups.sh`.

All `flynn kafka` commands run inside a container on the Flynn cluster, so they
require no local Kafka installation and no firewall or security changes. They
use TLS and the login of the cluster by themselves.

### External access

Export Kafka on a TCP route with a stable hostname. The host firewall opens
that one port:

```text
flynn addons:expose kafka
# The cluster firewall will open that one port. Do not open 10000–29999 as a range.
```

The TLS mode is **passthrough**, and there is no other: the broker shows its own
certificate, and clients use `SASL_SSL` and trust `FLYNN_KAFKA_TRUSTED_CERT`. A route that
ends TLS could not work, because a client goes on to the addresses of the brokers after
the first answer.

You can still create the route yourself:

```text
flynn -a $(flynn env:get FLYNN_KAFKA) route:add tcp --service $(flynn env:get FLYNN_KAFKA) --leader --domain kafka.example.com --tls-mode passthrough
```

The host daemon opens that port. Remove with `flynn addons:unexpose kafka`.
The daemon closes the port. See
[Production — Firewalling](../production.html.md#firewalling).

## Metrics

Broker releases set `FLYNN_METRICS_PORT=9180`. Each broker serves
`GET /metrics/log` on that port with these `sample#` series:
`service_available`, `errors`, `controller_leader`, `brokers`, `live_brokers`,
`voters`, `under_replicated_partitions`, and `offline_partitions`. An
unreachable broker reports `service_available=0 errors=1`. Dashboard samples
are posted once per UTC minute per resource per attached app. See
[Plugins — Resource metrics line](../plugins.md#resource-metrics-line).

## Upgrades

Maintenance rolls the cluster one broker at a time. Each step waits until all
brokers are live with zero under-replicated partitions. The brokers of a cluster
without a key of its own do not answer that: its first broker moves when all are
registered, and the ones that moved answer for the rest. If a run stops while a
broker is down, the resource needs maintenance, and the next run starts that
broker first. A plugin update does
not roll existing clusters by itself unless `MAINTENANCE_AUTO=true` is set on
`kafka-plugin`; run maintenance as below.

### Maintenance

`flynn kafka:maintenance [--all] [<instances>]` moves the resources attached to
the current app onto the plugin's current image and engine. With one attached
resource the name is optional; otherwise pass a name, a comma-separated list,
or `--all`. A resource that is already current is reported as
`already current` and left running. `flynn-host kafka:maintenance
<name>|<list>|--all` does the same for any resource on the cluster.

Run it after each update of the plugin. An instance keeps its old image until then, so a
fix in the image, also one for security, does not reach it before. Images from before
December 2026 can show a password of the instance in the arguments of a process on its host. Maintenance does not change the passwords of an instance. To replace
them, make a new resource and copy the data into it.

Kafka runs as its own user, without the secrets of the broker in its environment, and
`${file:...}`, `${env:...}` and `${directory:...}` do not work in the config of a broker or a
topic. A [cluster of Kafka 3.9](#a-cluster-of-kafka-39) does not get the new image.

The `image` line of `flynn kafka:info` and the Overview page of the resource in the
dashboard say whether it needs maintenance.

Both run `/bin/flynn-kafka-api task maintenance` in the plugin's current image:
the `flynn` form on your app with a token for that one job (it needs
`app:resources:write` on the app), the `flynn-host` form on `kafka-plugin` with
the plugin's API key. The task asks `leader.kafka-plugin.discoverd`, the only
instance that starts maintenance. Set `MAINTENANCE_AUTO=true` on the plugin app
to run maintenance when the plugin starts.

Run maintenance after every plugin update, also when the engine version stays
the same. `plugin:update` does not touch running instances, and fixes in the
code around the engine come with the image.

Images of plugin releases up to v20261126.0.0 put the admin password, the
passwords of tenants and the keystore password in the arguments of the Kafka
and keystore tools, when a broker starts and when a user is made. The host's
process list shows them. Maintenance ends this, but it does not change a
password. If someone may have seen one, make a new resource and move the data
there.

#### Resources made by an older plugin

`kafka:maintenance` also adds what such a resource lacks. A resource that lacks
something is not `already current`, even on the current image.

- Its own admin key (`APPLIANCE_KEY`), one for all its instances, instead of the
  cluster's keys. Without one its instances refuse every admin call.
- The CPU and memory limits of its database runtime, and the broker heap
  (`KAFKA_HEAP_OPTS`) for that memory. The runtime was not recorded, so it is
  the one published runtime with the disk size of the volume, otherwise `small`.

Only what is missing is added. Limits from `flynn -a <instance> limit:set` and
settings in the instance's own env stay, and no limit gets lower. The app
runtime `small` (`limit:runtime`) counts as no limits, because the controller
gives it to every process without limits.

When an instance is not brought up to date, the answer says why, for example
because the runtimes could not be read. Run maintenance again then.
`already current` means that nothing is left to do.

#### A cluster of Kafka 3.9

Plugin images from before Kafka 4.4 had Kafka 3.9. The plugin does not take such a
cluster over:

- `kafka:maintenance` says that it runs Kafka 3.9 and changes nothing. `kafka:info` goes
  on to say that it needs maintenance. Scale, dump, and restore still work, with the old
  image. Only `kafka:scale` goes on with a roll of its brokers that stopped half way.
- A broker of the new image does not start on a volume of Kafka 3.9. It says so, and it
  does not format or change the volume.
- Kafka 3.9 gets no more security fixes. Any login of it, also one without rights, can
  read files and environment variables of a broker (CVE-2026-112375). One of them is a
  key that is the same for the whole Flynn cluster.

Make a new resource with `flynn addons:create kafka`, copy the topics that you need with
a client that reads the old one and writes to the new one, attach your apps to the new
one, and destroy the old one. A backup of `kafka:dump` goes only into the resource that
it is from. With a postgres blobstore the Backup page of the dashboard has the records as a
file, and the new resource takes that file.

## Dashboard

The Kafka data source page has the tabs Overview (attached apps and Brokers),
Metrics, Topics, Groups, and Backup. There is no followers or MirrorMaker page.

The Overview's Provision, Detach and Destroy buttons go through the
controller as you (with your own dashboard sign-in, not the plugin's key), the
same as `flynn addons:create kafka`, `flynn addons:detach`
and `flynn addons:destroy`. Provision (Manage or Admin on the app) creates a
cluster owned by the app and sets its connection env on the app. An app that
is only attached to another app's cluster gets Detach (Manage or Admin), which
unbinds it and removes the env from that app; the cluster keeps running. The
owning app gets Destroy instead (Admin on the app), which asks you to type the
resource name and then deletes the cluster for every attached app.

## Safety

The Kafka appliance stores its log segments on a persistent volume attached to
each broker. Replication (with `min.insync.replicas`) provides durability across
brokers in a multi-broker cluster. A one-broker cluster runs with a replication
factor of one and provides no availability or durability guarantees; treat
that configuration as suitable for development and testing only.
