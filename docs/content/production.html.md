---
title: Production
layout: docs
toc_min_level: 2
---

# Production

We've designed Flynn to be very easy to get up and running with quickly.
However, there are a variety of things that should be considered as you start
using Flynn more.

## Production check

`flynn-host production:check` prints a bordered table and exits 1 when any
status is `fail`. A `warn` does not fail the command. Columns are status,
check, detail, and what to do. Long cells wrap inside the border. On a
terminal the status is green for `ok`, yellow for `warn`, and red for
`fail`. Set `NO_COLOR` to print plain text. Run it on a cluster host:

```text
$ sudo flynn-host production:check
$ sudo flynn-host production:check --zpool-name=flynn-default
```

`WHAT TO DO` names the command or operator step for that row. `NO_COLOR`
turns the status colors off.

`--zpool-name` defaults to `flynn-default`. The command reads tenancy,
workload placement, the blobstore release, runtime profiles, discoverd host
tags, `GET /sinks`, `GET /apps`, flannel service metadata, the formations and discoverd
sirenia state of each sirenia app, and this host's pool. It does
not migrate the blobstore, set `flynn-max-processes` or
`flynn-max-persistent-singletons`, write `workload_placement` or
`flynn-role`, create or move volumes, detach a vdev, or dial a log sink.

| Line | Meaning |
| --- | --- |
| `service-token` | Reads the billing and letsencrypt plugin releases. Warns when `QUOTA_TOKEN` or `ACME_TOKEN` is expired, unparseable, the wrong scope, or within 30 days of expiry. No row when healthy or not installed. Fix with `plugin:update` or `token:rotate`. |
| `plugin-service` | Reads `GET /apps` and the release of each installed plugin. A user app that has the discoverd name of a plugin's service is `fail`: the plugin's account commands and CLI jobs do not run. A user app with the name of a known plugin that is not installed is `warn`. No row when there is none. The app's owner deploys it under another name and deletes the old app ([Plugins — Service names](plugins.md#service-names)). |
| `tenancy` | `GET /tenancy` (`cluster_settings.tenancy_mode`). A controller error is `fail` and is not treated as `self_hosted`. |
| `placement` | `GET /cluster/placement` (`cluster_settings.workload_placement`). `mixed` is `ok`. `split` with no host that is not shutting down and tagged `flynn-role=core` is `fail`. `split` with no `flynn-role=app` host is `warn`. A non-omni job on the wrong role is `warn` and names the app. The check does not write the mode or any tag. Set it with `flynn-host placement:mode` and `flynn-host init --role`. |
| `blobstore` | Prints the default name only, never `BACKEND_*` values. Empty `DEFAULT_BACKEND`, a `postgres` name (any case), or a parsed `backend` type that is missing or `postgres` (any case) is hosted `fail` and self-hosted `warn`. `s3`, `minio`, `gcs`, and `azure` are `ok`. The check does not migrate. A green line means that release's parsed type is not `postgres`. It is not proof bytes left Postgres. |
| `blobstore-auth` | Reads the same blobstore release and prints key names only, never values. No `AUTH_KEY` or `CONTROLLER_KEY` and no `ACCESS_TOKEN_KEY` is `fail`: the blobstore refuses every object request with `401`, so builds and deploys fail. `BLOBSTORE_ALLOW_UNAUTHENTICATED=1` with no key is `fail`: every object is open to any caller. That override with keys set is `warn` (the keys are enforced, but removing them would open the store). A missing or invalid `ACCESS_TOKEN_KEY` is `warn` because scoped build tokens are refused. No `AUTH_KEY` with a token key is `fail`. Tenancy does not change this line. Fix the release with `flynn -a blobstore env:set`. |
| `zfs` | `zpool status -P` for this host. `fail` in either tenancy mode when any leaf is a regular file, including a mirror that still lists the file. A block device passes. Tenancy does not change this line. A missing pool or `zpool` error is `fail` either way. A green line is this host only. |
| `reserve` | Hosted is `ok` when the profile list can be read. The scheduler reserves builtin `small`, `medium`, and `large` even when `reserve_resources` is false (`scheduler=hosted_builtin`), for tenant jobs only: system and platform jobs (controller, router, plugin apps, the platform `postgres`) never reserve in hosted mode and are never blocked by tenant reservations ([Apps — Limits](apps.md#limits)). `runtime:reserve` only stores the flag. Unknown tenancy is `fail` and is not treated as self-hosted. Self-hosted is `ok` with the flags off. The action tells a large cluster to run `flynn-host runtime:reserve` on profiles that must fit. An empty name does not reserve. One other profile does not stand in for the three builtins. Database runtimes are not read. |
| `host-cap` | `fail` unless every host registered in discoverd has a numeric `flynn-max-processes` tag. `unlimited`, `0`, empty, `off`, `none`, and `auto` are no cap. The check does not write the tag. The same rule applies in hosted and self-hosted mode. |
| `singleton-cap` | `warn` unless every host registered in discoverd has a numeric `flynn-max-persistent-singletons` tag. `unlimited`, `0`, empty, `off`, `none`, `auto`, and a non-integer are no cap. `ok` when every host has a number. Warn does not exit 1. The check does not write the tag. The same warning applies in hosted and self-hosted mode. Set it with `flynn-host tags:set <host> flynn-max-persistent-singletons=<n>`. |
| `postgres-availability` | `GET /cluster/postgres-availability`. `manual` is `ok` in either tenancy mode. `system` with fewer than two registered hosts is `warn` in either tenancy mode and does not exit 1. `system` with two or more hosts is `ok`. The line does not query replication lag. A controller error is `fail` and is not treated as `manual`. Tenancy does not change the stored value. Set it with `flynn-host postgres:availability` or Cluster → Settings. |
| `mysql-availability` | Same rule as `postgres-availability`, from `GET /cluster/mysql-availability`. Set it with `flynn-host mysql:availability` or Cluster → Settings. |
| `redis-availability` | Same rule as `postgres-availability`, from `GET /cluster/redis-availability`. Set it with `flynn-host redis:availability` or Cluster → Settings. |
| `mongodb-availability` | `GET /cluster/mongodb-availability`. `manual` is `ok` in either tenancy mode. `system` with fewer than three registered hosts is `warn` in either tenancy mode and does not exit 1. `system` with three or more hosts is `ok`. The line does not query replica-set health. A controller error is `fail` and is not treated as `manual`. Tenancy does not change the stored value. Set it with `flynn-host mongodb:availability` or Cluster → Settings. |
| `kafka-availability` | Same rule as `mongodb-availability`, from `GET /cluster/kafka-availability`. Set it with `flynn-host kafka:availability` or Cluster → Settings. |
| `clickhouse-availability` | Same rule as `mongodb-availability`, from `GET /cluster/clickhouse-availability`. Set it with `flynn-host clickhouse:availability` or Cluster → Settings. |
| `backup` | No Postgres, Redis, or MySQL primary and no MongoDB, Kafka, or ClickHouse resource: `warn`, and the detail stays `tenant volumes are outside flynn-host backup`. A Postgres, Redis, or MySQL primary or a MongoDB, Kafka, or ClickHouse resource whose last dump is missing or strictly older than 24h plus 1h is `fail` in both hosted and self-hosted mode. A current dump is `ok`, and the detail still says volumes are outside the tarball. The check reads `GET /providers/postgres/resources`, `GET /providers/mongodb/resources`, `GET /providers/kafka/resources`, `GET /providers/clickhouse/resources`, `GET /providers/redis/resources`, and `GET /providers/mysql/resources`. A Postgres, Redis, or MySQL follower is covered by its primary's backup. When a platform replica has taken over, the old primary's resource still counts, because that resource keeps the backups. Redis and MySQL plugins from before their scheduled backups fail this line until `flynn-host plugin:update`. A 404 on a provider means that engine has no resources. Any other list error fails the line. It reads `GET /tenant-backups` only when at least one counted resource exists. It does not dump. |
| `secrets` | `GET /secrets`. `warn` while the [stored secrets](security.md#stored-secrets) are in clear text or are being rewritten, and until somebody has confirmed with `flynn-host secrets:key-saved` that the secrets key is saved. `fail` when a controller does not have the key, and when a value cannot be decrypted: the controller opens each one that Flynn needs for what runs now, and the line names the table, the row and the app of the [damaged ones](security.md#a-damaged-value). It prints the ID of the key, and never the key or a value. |
| `sirenia-formation` | For the system Postgres and every sirenia plugin app, compares the release the sirenia primary runs from (its `FLYNN_RELEASE_ID` in discoverd) with the app's current release. `fail` when the current release's formation runs no engines and the primary's release runs them. Older releases of Flynn copied that zero on every deploy and left the engines where they were. Run `flynn-host update` (or deploy the app), which moves them to a new release. Do not scale the current release up by hand, because that doubles the engines. `warn` when the primary is on another release and the current release also runs engines, and when the primary is on the current release but another release's formation still asks for engines (`also=<release> <type>=<n>`, left by a sirenia rollback that kept a failed release's peers); `flynn-host update` or a deploy of the app scales those down. `ok` prints the number of sirenia apps. Both shapes also appear while a deploy of that app is running. Release ids are shortened to 8 characters. A controller or discoverd error is `fail`. |
| `log-sink` | `GET /sinks` once. It does not call `log-sink:list` on a host and it does not dial. Hosted is `fail` and self-hosted is `warn` unless the list covers system and app logs. A qualifying sink is `kind=syslog`, empty app, `syslog+tls` with a host, `insecure` false, format empty or `rfc6587`, and an empty prefix. Scope `all` (an empty scope is `all`) is enough. So is one `system` sink and one `apps` sink. `syslog://`, `insecure`, `newline`, `prefixed_newline`, a prefix, a per-app sink, and `kind=logaggregator` do not count. A list error, an unknown tenancy mode, or a failed tenancy read is `fail` in either mode. That is not a self-hosted warning. The same mux, disk files, and drop counter run in both modes. `tenancy_mode` only changes this line's severity. |
| `overlay` | Informational. Prints the live flannel network and subnet length. Change it with `flynn-host overlay:set`. |

ZFS is local, so run the check on each host. `log-sink` is the controller
sink list, not the sinks bolted onto one host. The other lines are cluster
state, except `host-cap` and `singleton-cap`, which list only the hosts
currently registered in discoverd.

Set a cap with `flynn-host init --max-processes` or
`flynn-host tags:max-processes`. On a new `host.json`, omitting
`--max-processes` writes `flynn-max-processes=auto`. The host daemon
replaces that with `floor(MemTotal / smallest published runtime memory)`,
at least 1 when both are positive, and not more than the overlay addresses
on the host (253 on a `/24`). The sizes are the live app runtimes and the
database runtimes that are actually stored, for a hosted cluster and a
self-hosted one. Builtin small/medium/large are used only while the value
is still `auto` and the controller is not up yet. A number passed to
`init` or `tags:max-processes` stays put. `tags:max-processes <host> --auto`
opts an existing host into the same refresh. `unlimited` or `0` removes
the cap. The count is not a memory reservation.

That host tag is not the per-type formation cap. `runtime_settings.max_processes`
defaults to 10 and stays 10 on upgrade. `flynn-host runtime:max-processes 50`
raises how many jobs one process type may run. `runtime:max-processes unlimited`
clears it. `0` is rejected. A self-hosted company uses this command; the cap
still applies when an account also has a quota. On a hosted cluster, an app
with an owner is limited by that account's process and memory quota instead,
and an app with no owner keeps the formation cap. `production:check` does
not change this value. Hosted mode already
reserves builtin `small`, `medium`, and `large`. A large self-hosted
cluster turns that reservation on with `flynn-host runtime:reserve`.

Compile capacity is a different pair of numbers, also the same in hosted
and self-hosted mode. `runtime_settings.build_cluster_limit` defaults to 8
and `build_account_limit` defaults to 3. The account cap is how many
`slugbuilder` and `dockerbuilder` jobs one `owner_account` may have pending
or running, across all of that account's apps. It must stay strictly below
the cluster cap, so one account cannot fill every slot. An empty
`owner_account` is one shared bucket, not unlimited and not one bucket per
app. A company that never set owners still cannot run unbounded builds; set
`owner_account` per team, and raise both limits with
`flynn-host runtime:build-limits <cluster> <account>` (for example `16 4`).
There is no unlimited value. `tenancy_mode` does not change these limits.
The first push of an app creates a release row so the compile job has a
release id. That row is removed once the real release is deployed.
Release history and rollback on a hosted or self-hosted cluster see only
the deployed releases.

The scheduler leader refreshes each host's CPU and memory totals about every
10 seconds in either tenancy mode. A reserving job skips a host that has
never reported those totals. A failed read keeps the last totals. Shared
jobs are unchanged.

For S3 and MinIO, move the blobstore with
`flynn-host blobstore:set --migrate --delete`. GCS and Azure use `env:set`
plus `flynn-host blobstore:migrate --delete` under
[Blobstore Backend](#blobstore-backend). The file-backed
pool migration is the mirror-and-detach procedure under
[Storage](#storage).

An empty flannel `NETWORK` is `100.100.0.0/16`. When subnet length is unset,
flannel uses 24 if the network is wider than `/24`, and one bit narrower when
the network is `/24` or smaller. `100.64.0.0/16` is the Vagrant network. The
overlay line prints whatever flannel metadata stores. It does not substitute
a fixed size.

## Production configure

`flynn-host production` lists `check` and `configure`. It does not start the
wizard. `production configure` is `production:configure`. The same steps run
for `self_hosted` and `hosted`. The mode only changes the sentence about what
`production:check` will say. A self-hosted warn can still be a finished wizard
step. The check's fail and warn rules are unchanged.

```text
$ sudo flynn-host production
$ sudo flynn-host production:configure
$ sudo flynn-host production:configure --zpool-name=flynn-default
```

It is safe to re-run. The cluster is the saved progress. There is no progress
file. Each step prints the current value, what it means, and the command it
will run. A step the cluster already satisfies is not applied again. A step
they skipped is asked again. Ctrl-C leaves finished steps in place. A missing
TTY does not migrate, delete, reserve, or install.

The steps are tenancy (unchanged unless they ask), the blobstore, ZFS on this
host, the per-host process cap, runtime reservation, a cluster log sink,
Let's Encrypt, a platform backup, the live overlay ceilings, and DNS and
firewall text. It then runs `production:check`. It does not set workload
placement and does not write `flynn-role`. The printed check includes the
placement line.

`blobstore:set --region` is the S3 or MinIO location. It is not written to
`cluster_settings.region`. GCS and Azure stay on the `flynn -a blobstore
env:set` path, then `blobstore:migrate --delete` only after a yes. The wizard
does not print secret keys and does not scan `files` or `pg_largeobject`. A
new default is not proof the old copies are gone, and a later `--delete` does
not retry rows `SetBackend` already moved.

ZFS reads `zpool status -P` and does not attach, detach, or create a pool. A
file leaf prints the mirror-and-detach procedure under
[Storage](#storage). Run the wizard on each host.

`unlimited`, `0`, empty, `off`, `none`, and `auto` are not a
`flynn-max-processes` cap. The wizard asks for a number and does not invent
one. Hosted placement already reserves builtin `small`, `medium`, and `large`
when `reserve_resources` is false. `runtime:reserve` only stores the flag.
Self-hosted placement follows the stored flag. The wizard offers that step in
both modes.

`flynn-host backup` restores the platform and does not include tenant volumes.
The overlay line prints the live network, subnet length, and the ceilings from
that config: container addresses are `2^(32-subnet length)-3` (253 on a `/24`),
and the host count is flannel's range after the first subnet is skipped (255
hosts on a `/16` with subnet length 24). It does not change flannel.
Change the overlay with `flynn-host overlay:set`. Re-run the same command
if a host does not apply it. See [Overlay](#overlay).

## Overlay

The default overlay is `100.100.0.0/16` with a `/24` per host. Flannel skips
the first subnet, so that is 255 hosts. `FLANNEL_NETWORK` and
`FLANNEL_SUBNET_LEN` (plus `FLANNEL_SUBNET_MIN` and `FLANNEL_SUBNET_MAX`)
apply only when bootstrap creates flannel metadata that does not exist yet.
A later edit of the flannel app env is ignored. The live path is
`flynn-host`.

```text
$ sudo flynn-host overlay:show
$ sudo flynn-host overlay:set --network 100.64.0.0/10
$ sudo flynn-host overlay:set --network 100.64.0.0/10 --subnet-len 24
```

`overlay:show` prints the CIDR, subnet length, allocated leases, free
capacity, and whether each host has applied that CIDR. A host with no stored
overlay is using the `/16` inferred from its bridge subnet. On a default
install that is not behind.

Use a wider network when you need more than 255 hosts and want to keep a
`/24` per host (`100.64.0.0/10` with subnet length 24 is 16383 host subnets).
Use a longer subnet length when each host needs fewer container addresses
and you want more hosts inside the current network. The command refuses a
prefix outside 8–28, a subnet length that is not strictly longer than the
overlay prefix, a network outside `10.0.0.0/8`, `172.16.0.0/12`,
`192.168.0.0/16`, and `100.64.0.0/10`, and a network that contains a current
host API address. It refuses a shrink or a move that would drop an allocated
lease, and it refuses a move where neither network contains the other.

Existing leases stay. New hosts take unused subnets from the updated pool.
Running jobs keep their addresses. The command does not restart flannel or
jobs. A flannel process that is already running keeps allocating at its
current subnet length until that process starts again; it still reuses its
preferred subnet, so the bridge address does not move.

Widening applies the new exclusion and link route on every host, then writes
discoverd metadata. If a host fails, metadata is unchanged. Shrinking writes
metadata first, then narrows host rules. If that apply fails, metadata stays
at the smaller network and the wider exclusion is still safe. Repeating the
same CIDR and subnet length does not write metadata. If a host is behind, the
same command updates that host only.

A failure names the host and tells you to re-run the same `overlay:set`.
That is the recovery path. Do not edit flannel metadata by hand and do not
roll a partially applied change back under leases that already fit. You
cannot shrink under allocated leases.

Masquerade and the user-overlay drop use the real overlay CIDR. Traffic
between subnets inside a network wider than `/16` is not masqueraded. A
default `/16` install does not change those rules until you run the command.

Raft voters stay the initial consensus set (3 or 5). Extra hosts remain
discoverd proxies. Postgres, MariaDB, and MongoDB sirenia replica sets stay
at their current size. `overlay:set` does not call those APIs.
`production:configure` still only prints the overlay.

## Tenancy mode

`self_hosted` is the schema default. That is a company running Flynn for
itself. `flynn-host tenancy:mode hosted` is the line between that and a
cluster whose customers share it. The command writes only
`cluster_settings.tenancy_mode`. It does not set `signup_enabled`, the
dashboard `allow_signup` flag, or `reserve_resources`.

Run [`production:check`](#production-check) and fix every `fail` before
switching. `tenancy:mode hosted` judges those same lines as if the mode were
already `hosted`. A `fail` refuses the change. A `warn` does not. The error
names the failing checks and points back at `production:check`.

The controller enforces the same check on `PUT /tenancy`, so the dashboard,
`curl`, or any other client cannot switch a `self_hosted` cluster to
`hosted` past a failing row. Before it writes the mode, the controller runs
every row it can read itself, judged as `hosted`: tenancy, placement,
blobstore, blobstore auth, reservation, the host process cap, the
singleton cap, the six availability lines, backups, the stored secrets, the sirenia formation,
the log sink, and service tokens. It reads them through its own API with
the cluster key, the discoverd host list, and each host's running jobs. The
`zfs` and `overlay` rows read the host the command runs on (`zpool status`,
the local flannel config), so only `flynn-host tenancy:mode hosted` runs
them, before it sends the request. A `fail` on any row, or a check that
cannot run, answers `400` with the failing rows. A cluster that is already
`hosted` is not checked again.

The cluster key's override is `flynn-host tenancy:mode --force hosted`. It
prints the failing rows and what forcing does, then sends
`{"mode":"hosted","force":true}`. The controller accepts `force` from the
cluster key only (a cluster admin user gets `403`) and writes a
`tenancy.force_hosted` row to the
[audit log](security.md#controller-audit-log) with the previous mode, the
failing rows, and the error before the mode changes. Quotas and hosted
reservations apply at once, and every failing row stays failing until it is
fixed. When the check passes, `--force` has nothing to override and the
switch is a plain set.

In `hosted` mode system and platform jobs (controller, router, discoverd,
blobstore, the platform `postgres`, plugin apps) never reserve CPU or
memory, so tenant reservations cannot block the router replacement, the
controller, or `flynn-host update`. Tenant apps and tenant databases still
reserve. A deploy whose roll stops a job before its replacement can start
(`one-down-one-up`, and the router and other omni types under `one-by-one`)
first checks with `GET /cluster/capacity` that the replacement can be
placed; if it cannot, the deploy fails with `no job was stopped`. See
[Apps — Limits](apps.md#limits) and
[Architecture — Controller](architecture.html.md#controller). Scale already
passes real process memory into the account quota, and hosted placement
already reserves CPU and memory for builtin `small`, `medium`, and `large`.
This command does not repeat either of those. It does not reschedule jobs.
Reservation is read when a job is placed.

One-off jobs (`flynn run`, `POST /apps/:id/jobs`) on an app with an owner
count against the same account `max_processes` and `max_memory_mb` as its
formations. Each one-off is checked with every formation process and every
one-off of that account that is still pending, starting, up, or stopping,
and a running one-off also counts when a formation scales up. A one-off
counts at its memory limit (1 GiB when the request sets none). The
controller stamps the admitted MiB on the job as `flynn-one-off-memory-mb`;
tenants cannot set that key. One-offs started before this check existed
carry no stamp and are not counted. A one-off the controller has started but
the scheduler has not recorded yet still counts for two minutes, so
back-to-back requests cannot each pass alone. The hold is in the controller
database, and the requests of one account are admitted one after the other, so
this is also true for requests that reach different controller web processes.
The data volume of a one-off (`data: true`) has no quota.

`flynn-host tenancy:mode self_hosted`, while the cluster is hosted, is
refused when any app that is not a system app (`flynn-system-app=true`)
still has an `owner_account`. That reversal is not safe. The command does
not delete `account_quotas` rows, does not clear `reserve_resources`, and
does not remove owners. A cluster that is already `self_hosted` is not
blocked by this rule, so a company that already runs Flynn for itself can
set the same mode again.

The operator override is `flynn-host tenancy:mode --force self_hosted`. It
sends `{"mode":"self_hosted","force":true}` to `PUT /tenancy`, and the
controller accepts `force` from the cluster key only: a cluster admin user, a
tenant, and an app token get `403`. On a cluster that is already
`self_hosted`, `--force` has nothing to override: the command says so and
the switch is a plain set with no force row. Without `force` the refuse
above is unchanged. Before it switches, the
controller writes a `tenancy.force_self_hosted` row to the
[audit log](security.md#controller-audit-log) with the previous mode and the
number of owned non-system apps, and the command prints what the switch does:
`owner_account` is not cleared, `account_quotas` rows stay and still apply,
an account with no quota row becomes unlimited immediately while its apps keep
running, `reserve_resources` is not cleared, and running jobs are not
rescheduled. Use it to put a test or misconfigured cluster back to
`self_hosted`. It is not a way to retire customers from a hosted cluster.

In `hosted` mode a tenant route outside the cluster domain needs a domain
the owner account proved with a DNS TXT record. The controller does the
lookup itself and refuses public suffixes, special-use names, and the
cluster's own domains. Controller migration 93 clears every stored
verification, so owners re-run the check after this update. See
[Hosted custom domains](security.md#hosted-custom-domains).

When the reversal is allowed, an account with no `account_quotas` row is
unlimited immediately, including while apps that are still running keep
running. An explicit quota row still applies, in hosted mode and in
self-hosted mode. A nil limit on that row is unlimited.

A formation PUT that shrinks the account process count or the account
memory total, without growing the other one, is accepted even when the
account is already over its quota. Putting the same counts again while
over the limit is still rejected. A change that grows past the limit is
still rejected. Autoscale steps by one and uses that same PUT. It does
not read the quota API first. An app with no owner is not blocked for
having an empty `owner_account`. The ceiling that applies without a
hosted account is `runtime:max-processes`, described above.

Public signup stays off unless `signup_enabled` is already true. Cluster
Settings "Self sign-up" is the dashboard `allow_signup` flag. Public signup
needs that flag and controller `signup_enabled`. If the dashboard cannot
read tenancy, the dashboard flag alone allows signup. `tenancy:mode` does
not write either flag.

`plugin:install hosted` sends the same `{"mode":"hosted"}` body and uses the
same refuse. There is no `tenancy:set`.

### Quota and deploys

Processes and their memory count in every release of an app that has some, not
only in its current one, and `flynn run` jobs count too.

A deploy starts processes of the new release before it stops those of the old
one. While it runs, the app counts with the larger of the two and not with their
sum. What it had when the deploy began and what it will have at the end count
from the start. So an account that uses all of its quota can deploy, and so can
one that is above it, for example after it canceled. For that time more can run
than the quota allows: with `all-at-once` up to twice as much, with `one-by-one`
one process more.

- A deploy that needs more than the quota when it is done is refused before it
  starts, for example after a higher memory limit. One that needs no more than
  the app has now is not, unless processes of a third release run too, which a
  failed deploy can leave. The refusal names that release.
- Only the deploy gets that room. A `flynn scale` during a deploy counts both
  releases and what the deploy still brings back, so it can be refused until the
  deploy is done.
- The release command (`release` in the Procfile) runs before the first new
  process, and counts as one process of the app. So it can need as much memory as
  the app has, or more when the quota has room for it. Otherwise the deploy is
  refused before it starts; lower the memory with `flynn limit:set release
  memory=256MB`. After a `git push` it normally runs before the deploy, with its
  output in the push. When the account has no room for it there, the deploy runs
  it, and its output is in the log of the app. A release command that the account
  has no room for beside its processes is stopped when it takes longer than the
  `deploy:timeout`. Any other goes on.
- There is no room above the quota with a `deploy:timeout` of more than 3600
  seconds, because a deploy waits that long for each step, and with the
  strategies `sirenia` and `discoverd-meta`, which can leave both releases when
  they fail. Such an app needs free quota for the extra processes.

`GET /accounts/:id/quota` says in `used` how much of the quota is used: `apps`,
`processes`, `memory_mb`, `resources` and `collaborators`.

## Cluster Requirements

At least three hosts are required to deploy Flynn in a highly available
configuration. We do not recommend single-node clusters for production use.
A three-host cluster will withstand the loss of one node with little to no
impact on availability.

All members of the initial cluster participate in Raft consensus voting, hosts
started after the initial bootstrap act as proxies to the consensus cluster. We
recommend starting with three or five hosts and adding more hosts when
necessary.

Discoverd heartbeats use the same path on a hosted cluster and a self-hosted
one, including a large self-hosted deployment. Steady heartbeats are stamps
in the leader's memory. User jobs on a host share one batched request, so
Raft writes do not grow with web process count. Expiry remains one leader
command with a 10 second TTL. There is no setting for this.

Each host should have a minimum of 2GB of memory, and inter-host network packets
should have a latency of less than 2ms. Deploying a single Flynn cluster across
higher latency WAN links is not recommended, as it can have a significant impact
on the stability of cluster consensus.

## Regions

A region is another Flynn cluster. It is not more hosts on this Raft group or
this overlay.

`flynn-host bootstrap --region` stores a short label on this cluster. Omitted
or empty stores `US`. `flynn-host init` with this cluster's discovery token
joins this cluster. That is the WAN stretch described above. Do not use
`firewall:peer:add` to attach a distant host. That command opens one UFW
address. It does not add a region.

A second region is a separate install: its own discovery token, Raft voters,
overlay, `CLUSTER_DOMAIN`, and controller. Bootstrap it with its own
`--region` label. On each cluster that should list the other, run:

```text
sudo flynn-host region:link --region EU --domain eu.example.com --tls-pin <pin>
```

The controller dials `https://controller.<domain>/cluster/region`, checks the
pin, and accepts a response that is only the peer's region name. It does not
send `CONTROLLER_KEY` and does not store the peer's cluster key. It does not
copy users, passwords, or sessions. `flynn cluster:add` is the laptop
`~/.flynnrc` entry and is not this link. `region:list` prints this cluster and
the links and does not dial them. At most 64 links. `region:unlink` removes
one row. A tenant cannot register a URL. Linking does not require billing or
a user account: `flynn-host` uses the cluster key, including on a self-hosted
cluster that has no accounts yet.

`blobstore:set --region` is the S3 or MinIO location (`us-east-1`). It does
not change `cluster_settings.region`.

Users pass `--region` to `flynn apps:create`, or pick it on the dashboard
create form. The create runs on that cluster as the logged-in user. It does
not create an app here and label it with the other region. If the laptop has
no `~/.flynnrc` entry and login for that domain, run `flynn cluster:add` and
`flynn login`. The controller does not store that password.

The dashboard shell lists this cluster and the links on every page. With one
cluster the region is text, not a menu. With a link, the region is a menu:
the name, and under it either "This cluster" or the other dashboard's host.
Choosing a link opens that cluster's dashboard. The create-app region control
works the same way. The app list is that cluster's apps, not
a merge. The cookie stays on that origin. No account there means that
cluster's login. This cluster does not provision the user.

The scheduler does not gain a region placement tag or a `PlacementRequest`
filter. It does not copy database bytes. Sirenia stays inside the cluster
that holds the volume.

## Workload placement

Workload placement is not a region. It does not add a Raft group, a DNS
zone, or an overlay. Install hosts and added hosts stay in this cluster.

`cluster_settings.workload_placement` is `mixed` or `split`. `mixed` is the
default and is today's scheduler: `flynn-role` is ignored. A cluster that
never runs the command stays `mixed`, including hosts that already have
other tags. Bootstrap, Vagrant, and CI do not set the mode and do not set
`flynn-role`.

```text
$ sudo flynn-host placement:mode
$ sudo flynn-host placement:mode split
$ sudo flynn-host placement mode mixed
```

`placement mode` is `placement:mode`. The body is `{"mode": mode}` only.
The cluster key is required to set it. `GET /cluster/placement` is any
authenticated caller. `split` is refused unless a host that is not shutting
down has `flynn-role=core`. Zero `flynn-role=app` hosts is allowed. The
command then says new user and tenant jobs stay pending until an app host
exists. Existing jobs are left running. Turning `split` on does not stop
jobs, delete volumes, or allocate new empty ones. A job whose volume
already exists stays on that host. Platform Postgres and other persistent
singletons stay put until a separate migrate. The scheduler logs the
mismatch.

Tag the install hosts when you init them, or later with `tags:set`:

```text
$ sudo flynn-host init --peer-ips 192.168.56.20,192.168.56.21,192.168.56.22 --role core
$ sudo flynn-host init --peer-ips 192.168.56.20,192.168.56.21,192.168.56.22 --role app
```

`--role` writes `flynn-role=core` or `flynn-role=app` next to any `--tag`
values. It is not `--tag role=database`. A database node is an app host
that also has the process tag the runtime already uses. A later init that
omits `--role` keeps the `flynn-role` already in `host.json`. `tags:set`
can change it. A replacement host can be `--role core`. Whoever you tag
`core` is an install host, not only the hosts from the first init.

While `split` is on, the scheduler applies the role only as a placement
filter. It does not write formation tags, and it does not stop jobs because
the mode or the role tag changed.

- Every host runs omni processes: discoverd, flannel, the controller
  scheduler, and the router. An added node still runs those. It cannot join
  the overlay without discoverd and flannel. The router keeps binding 80,
  443, and 3000–3500 on every host. DNS is unchanged.
- Core hosts (`flynn-role=core`) run the other control-plane processes:
  controller web and worker, the platform Postgres app named `postgres`,
  blobstore, gitreceive, tarreceive, logaggregator, taffy, status, and
  plugin apps (`flynn-plugin=true`), including postgres-plugin. The plugin
  API stays on the install hosts.
- App hosts (`flynn-role=app`) run user apps and tenant datastore apps
  (`flynn-system-app` plus `flynn-datastore`, or a name such as
  `redis-<uuid>` / `postgresql-<name>`). Those are not plugin apps and not
  the platform app named `postgres`.
- A host with no `flynn-role` runs omni processes only.
- Process tags and runtime tags still have to match. `flynn-max-processes`
  still counts tenant jobs only.

One-off jobs follow the app they belong to. `flynn run` and
`POST /apps/:id/jobs` pick a random host that is not shutting down and
that the same role filter allows, so a user app's one-off runs on an app
host and a control-plane one-off (a system app or plugin app) on a core
host. With no such host the request fails with `503` and the job is not
started; it is never sent to a host of the other role. In `mixed` the
controller still skips hosts that are shutting down. A tenant's one-off
also skips hosts that are at their `flynn-max-processes` (see
[Apps](apps.md)). `slugbuilder` and
`dockerbuilder` run on the user app, so a build runs on an app host.
gitreceive stays on a core host.

A detached one-off can be made safe to send twice. `POST
/apps/:id/keyed-jobs` takes the same body as `POST /apps/:id/jobs` plus an
`idempotency_key` (1 to 200 characters, the caller's choice, scoped to the
app). The first request with a key starts the job; a repeat with the same key
starts nothing and returns the first job. A repeat whose body differs from
the first request's (the body as sent, without the key) gets a `409`. If the
first request is still handing its job to a host, the repeat gets a `503`
with `retry: true` (the controller client retries those for 10 seconds). A
request that died before its job reached a host is taken over by a repeat 2
minutes after it last touched its claim, or after 10 minutes when the host
it chose does not answer; a request that lost its claim sends nothing. A key
is free again at once when its job was certainly not started: the host
answered and refused it, or the connection to the host could not be made.
After a timeout or a connection that broke mid-request the claim stays,
because the host may still accept the job. A job can still start twice in
two cases: a controller that is paused for the whole 2 minutes inside the
call to the host, whose job the host then accepts (the controller tries to
stop that job, and logs it if it cannot), and a host that ran the job while
it was unreachable for 10 minutes. Each key stands alone, except the
deployer's: the next deployment of a release gets the release command of an
earlier one that still runs or ended well, and starts none while it is not
known whether an earlier one runs. The deployer asks for 3 minutes, then the
deployment fails; a new try fails the same way until that is known or 10
minutes have passed (2 minutes if the host answers and does not have the
job). Keys are kept for 30 days, and a cluster restore drops the
keys of the cluster the backup came from. Keys that start with
`deployment:` are the deployer's and need cluster-admin credentials. The
path is separate from
`/jobs` on purpose: a controller that predates it answers `404`, where it
would ignore the key on `/jobs` and start a second job. `/jobs` refuses a
body with a key, and an attached job (`flynn run` with a terminal) cannot
have one. The deployer uses this for an app's release command, with the key
`deployment:<deployment id>`.

Platform Postgres does not leave `SINGLETON` or scale to 3 because app
hosts were added. While `split` is on, that promotion counts core hosts.
One core host plus any number of app hosts does not promote it. Plugin
MySQL and MongoDB are unchanged.

`production:configure` does not set this mode. The dashboard Cluster
settings page shows it and the command. The dashboard token is not the
cluster key, and the page does not write the mode.

Raft voters stay the initial consensus set. A `core` tag does not make a
discoverd proxy into a voter, and an `app` tag does not remove one.
Replacing a voter stays the steps in [Replacing Hosts](#replacing-hosts).

## TLS / Let's Encrypt

Bootstrap uses a self-signed certificate. For production, install the Let's
Encrypt plugin and configure ACME on a cluster host so the dashboard,
controller, and app hostnames get trusted certificates:

```text
$ sudo flynn-host plugin:install letsencrypt
$ sudo flynn-host letsencrypt:configure --email=admin@example.com --agree-tos
$ sudo flynn-host letsencrypt:enable-system-routes
$ flynn letsencrypt:enable www.example.com
$ flynn cluster:refresh --clear
```

Do not pass `--insecure` to `flynn` or `git` for the controller. Until ACME
is on system routes, trust the pin + CA from `cluster:add` (`flynn cluster:ca`).
After `letsencrypt:enable-system-routes`, public CAs are enough.

`CLUSTER_DOMAIN` and a wildcard must resolve to the cluster (HTTP-01 on ports
80 and 443). See [Apps — HTTPS](apps.md#https).

## Storage

Flynn uses ZFS for database volumes. A trial install does not hand ZFS a disk.
The installer enables `flynn-host` and does not start it. The first
`systemctl start flynn-host`, or a reboot, creates a sparse file under
`/var/lib/flynn/volumes` and uses that file as the pool. That is enough to try
Flynn. It is not a production pool: the databases and the operating system
share one disk.

[`production:check`](#production-check) fails in either tenancy mode while any
leaf of this host's pool is a regular file. A mirror that still lists the file
fails until that file is detached. A missing pool fails in either mode. The
check does not attach, detach, or delete the file, and switching the cluster
to hosted mode does not change this line. Run the check on every host. A green
`zfs` line is that host only.

### Dedicated disk

Pass `--zpool-create-device` on the install command, before
`systemctl start flynn-host` or a reboot. Use a dedicated disk, not the OS
disk. `-f` overwrites an existing label on that device. The new pool is the
size of that disk.

```text
$ sudo bash /tmp/install-flynn --zpool-create-device /dev/sdb --zpool-create-options "-f"
```

The flag does not migrate an existing pool. If `flynn-default` already exists,
`zpool create` fails and the install stops.

### Moving an existing file pool

Move one host at a time, with `flynn-host` left running. Volumes on that host
stay there. Do not destroy the pool or its datasets, and do not stop the
daemon to do this.

The new disk must be at least as large as the file vdev, not the `ALLOC`
column from `zpool list`. The default file is 70% of the total blocks of the
filesystem that holds `/var/lib/flynn/volumes`, or `100000000000` bytes when
that size cannot be read. That is not 70% of free space. A smaller disk cannot
attach, and a failed attach leaves the file in the pool.

Attach the disk as a mirror of the file path printed by `production:check`
(`file=`). That path is often
`/var/lib/flynn/volumes/zfs/vdev/flynn-default-zpool.vdev` and may be another
path. Do not use `zpool add`. That stripes the disk into the pool, and detach
cannot remove the file afterward.

```text
# Attach /dev/sdb1 (your disk) to the file path the check printed
$ sudo zpool attach flynn-default /var/lib/flynn/volumes/zfs/vdev/flynn-default-zpool.vdev /dev/sdb1

# Wait until the copy is finished. state: ONLINE while scan says the
# resilver is still running is not finished. Detach then drops the only
# complete copy.
$ sudo zpool status -P flynn-default
  pool: flynn-default
 state: ONLINE
  scan: resilvered 59.7M in 0h0m with 0 errors on Mon Nov  2 04:02:58 2015
config:

	NAME                                                          STATE     READ WRITE CKSUM
	flynn-default                                                 ONLINE       0     0     0
	  mirror-0                                                    ONLINE       0     0     0
	    /var/lib/flynn/volumes/zfs/vdev/flynn-default-zpool.vdev  ONLINE       0     0     0
	    /dev/sdb1                                                 ONLINE       0     0     0

errors: No known data errors

# Detach only that file path, then delete it. rm before detach faults the pool.
$ sudo zpool detach flynn-default /var/lib/flynn/volumes/zfs/vdev/flynn-default-zpool.vdev
$ sudo rm /var/lib/flynn/volumes/zfs/vdev/flynn-default-zpool.vdev
```

Wait until `scan: resilvered` and the new disk is not marked resilvering.
After a successful detach, a leftover file on disk is not a failure. Rerun
`production:check` on that host.

### Image cache

Job layers live on the host root filesystem (`/var/lib/flynn/layer-cache` and
per-job image dirs), not in the ZFS pool. flynn-host deletes unused files there
on a timer and when free space is low. That does not replace a dedicated ZFS
pool, and leftover datasets still need `flynn-host volume:gc` or a cluster
update (which runs the same GC before pulling images).

A file-backed zpool (the default sparse vdev) often keeps allocated extents
after ZFS frees them, so `du` of the vdev stays large while `zpool list` ALLOC
is small. `sudo flynn-host disk:reclaim` runs volume GC, image-cache cleanup,
and `zpool trim` so those holes return to the host root filesystem. It does not
delete Postgres or other volumes the scheduler still tracks. TRIM is skipped
when the vdev does not support it.

## Blobstore Backend

Flynn stores binary blobs like compiled applications, git repo archives,
buildpack caches, and Docker image layers using the blobstore component. The
blobstore supports multiple backends: Postgres, [Amazon
S3](https://aws.amazon.com/s3/), [Google Cloud
Storage](https://cloud.google.com/storage/), and [Microsoft Azure
Storage](https://azure.microsoft.com/en-us/services/storage/blobs/).

By default, the blobstore uses the built-in Postgres appliance to store these
blobs. This works well for light workloads and is the default configuration
because it allows Flynn to be deployed anywhere without any external service
dependencies.

We recommend using one of the external blobstore backends listed below for
production, as they are more reliable than the Postgres backend and have
predictable performance without consuming disk space on the Flynn hosts.

[`production:check`](#production-check) fails a hosted cluster, and warns on
a self-hosted cluster, when the default backend is Postgres. That is an empty
`DEFAULT_BACKEND`, the name `postgres` (any case), or a parsed `backend` type
that is missing or `postgres` (any case). The check prints the default backend name only,
never `BACKEND_*` values, and does not run the migrate. A green line means the
current blobstore release's default has a parsed backend type other than
`postgres`. It is not proof the bytes left Postgres.

### Amazon S3

To migrate to the S3 backend, you first need to provision a new bucket and
create credentials for it. In AWS IAM, create a user with access credentials and
add a policy that looks like this:

```text
{
    "Version": "2012-10-17",
    "Statement": [
        {
            "Effect": "Allow",
            "Action": [
                "s3:DeleteObject",
                "s3:GetObject",
                "s3:ListBucket",
                "s3:PutObject",
                "s3:ListMultipartUploadParts",
                "s3:AbortMultipartUpload",
                "s3:ListBucketMultipartUploads"
            ],
            "Resource": [
                "arn:aws:s3:::flynnblobstore",
                "arn:aws:s3:::flynnblobstore/*"
            ]
        }
    ]
}
```

Don't forget to save the credentials when creating the user and set the bucket
name in the `Resource` section before adding the policy.

After creating the S3 bucket and credentials, configure the blobstore to use it as
the backend with bucket, region, and access credentials:

```text
sudo flynn-host blobstore:set --backend=s3 --bucket=flynnblobstore --region=us-east-1 \
  --access-key-id=$AWS_ACCESS_KEY_ID --secret-access-key=$AWS_SECRET_ACCESS_KEY \
  --migrate --delete
```

`blobstore:set` writes the same `BACKEND_<name>` and `DEFAULT_BACKEND` env the
blobstore process already reads (`s3main` is the default `--name` for S3). Inspect
the current backend with `sudo flynn-host blobstore:status` (secrets are redacted).
Rotate keys later with `sudo flynn-host blobstore:credentials --access-key-id=… --secret-access-key=…`.

If the credentials are invalid, the command will fail, and you can check the
logs with `flynn -a blobstore log`.

`--migrate --delete` copies existing objects onto the new backend and removes them
from Postgres. You can also run that step separately:

```text
sudo flynn-host blobstore:migrate --delete
```

The migrate job exits non-zero when it cannot open the backends or list the files,
and when any file fails to move. With `--delete`, a file is removed from the old
backend only after its move is committed, so a failed run never loses data and can
be re-run.

Overwriting an object (gitreceive replaces `/repos/<app>.tar` on each push, and
builds replace their cache tarballs) follows the same rule on S3, GCS, Azure, and
MinIO: the new upload goes to a new backend object, and the replaced object is
deleted only after the new one is committed. A failed or interrupted overwrite
leaves the old content readable. If that delete fails, the replaced object stays
in the bucket until the blobstore deletes such leftovers, which it does every 10
minutes.

A `DELETE` works the same way: the objects are marked deleted first, then
removed from the bucket. When a bucket delete fails, or the objects' backend is
no longer configured, the request returns an error, the objects are no longer
served, and the blobstore tries again every 10 minutes for the backends that are
configured. `flynn -a blobstore run /bin/flynn-blobstore cleanup` does the same
at once. Both forget an object once it is gone from the bucket (one already
missing counts as gone). `cleanup` exits non-zero with a count when any object
could not be deleted, including objects on a backend this release has no
credentials for. Re-run it after fixing the cause.

On the Postgres backend a download holds no database transaction or
connection between the chunks it reads, so a slow client does not use up the
blobstore's connection pool (an open download holds up to 256 KiB of memory
in the blobstore instead). An object that is overwritten or deleted while
it is downloaded is still served whole: its data is removed by the server
only `DELETED_OBJECT_GRACE` (1 hour) after the change, so deleting objects,
releases or unused Docker layers frees database space with that delay.
`APP_QUOTA` counts live objects only. So that an app which overwrites an
object over and over cannot fill the database within the grace, the data
waiting for removal is kept to `APP_QUOTA` bytes in total, across all apps
(100 GiB by default, so on a database volume with less free space than
that, lower `APP_QUOTA` or `DELETED_OBJECT_GRACE`): beyond that the oldest
is removed early, shortly after the PUT or DELETE that went over, and a
download still reading it fails mid-body; the blobstore logs such a
download. `blobstore:migrate --delete` hands the Postgres copy of a
moved object to the same delayed removal; each moved object leaves one
deleted row in the `files` table. A release from before this change that is
run against a database a newer blobstore has migrated no longer removes the
data of deleted objects at all; run a current release to have it removed.

The equivalent `flynn -a blobstore env:set` / `flynn -a blobstore run /bin/flynn-blobstore migrate --delete` path still works.

On Flynn older than v20160924.0 the migrate binary was `/bin/flynn-blobstore-migrate`.

### MinIO and other S3-compatible stores

Any S3-compatible endpoint (MinIO, Garage, Ceph RGW, …) uses `--backend=minio`:

```text
sudo flynn-host blobstore:set --backend=minio --bucket=flynnblobstore \
  --endpoint=minio.example.com:9000 --access-key-id=$MINIO_ACCESS_KEY \
  --secret-access-key=$MINIO_SECRET_KEY --migrate --delete
```

Pass `--insecure` when the endpoint is HTTP. `flynn-host blobstore:status` and
`blobstore:credentials` work the same as for Amazon S3.

### Google Cloud Storage

To migrate to the Google Cloud Storage backend, you first need to create a new
[Service Account in
IAM](https://console.cloud.google.com/iam-admin/serviceaccounts). The account
does not need any roles, but make sure you create a private key and download the
JSON version. After creating the account, create a Cloud Storage bucket and add
the service account ID as a user with Owner access to the bucket permissions.

After creating the Cloud Storage bucket and credentials, configure the blobstore
to use it as the backend, with the bucket name and key file:

```text
flynn -a blobstore env:set BACKEND_GCSMAIN="backend=gcs bucket=flynnblobstore" \
BACKEND_GCSMAIN_KEY="$(cat Project-7633a787c43f.json)"

flynn -a blobstore env:set DEFAULT_BACKEND=gcsmain
```

If the credentials are invalid, the first command will fail, and you can check the
logs with `flynn -a blobstore log`.

Finally, migrate the existing blobs from Postgres to Cloud Storage and
remove them from Postgres:

```text
sudo flynn-host blobstore:migrate --delete
```

### Microsoft Azure Storage

To migrate to the Azure Storage backend, you first need to create a storage
account and container. After setting those up, you should have an account name,
account key, and container name, which can be used to configure the backend:

```text
flynn -a blobstore env:set BACKEND_AZUREMAIN="backend=azure account_key=xxx \
account_name=yyy container=flynnblobstore"

flynn -a blobstore env:set DEFAULT_BACKEND=azuremain
```

If the credentials are invalid, the first command will fail, and you can check the
logs with `flynn -a blobstore log`.

Finally, migrate the existing blobs from Postgres to Azure Storage and
remove them from Postgres:

```text
sudo flynn-host blobstore:migrate --delete
```


## Upload limits

Pushes, Docker image layers and blobstore objects have size limits, and
tarreceive converts only a few layers at once. They stop one build token or
push from filling the gitreceive, tarreceive or blobstore disk (by default the
blobstore is the system Postgres volume) or pinning every CPU with parallel
`mksquashfs` runs. The defaults are generous so large images and repositories
still deploy. Lower them to fit your disks, or raise them for very large
images.

| Setting | App | Default | Limits |
| --- | --- | --- | --- |
| `MAX_PUSH_SIZE` | `gitreceive` | `8g` | The data one `git push` sends (the pack). |
| `MAX_PUSH_DRAIN` | `gitreceive` | `1g` | How much of a refused push gitreceive still reads, and throws away, past `MAX_PUSH_SIZE`, so that git prints why it was refused (see below). It costs network and time, never disk. `0` turns it off. |
| `MAX_LAYER_SIZE` | `tarreceive` | `32g` | The layer tar one upload sends. `flynn docker:push` sends the whole image as one uncompressed tar, so this is the largest image you can push. |
| `MAX_CONCURRENT_LAYERS` | `tarreceive` | `3` | Layers that unpack and run `mksquashfs` at the same time. Others wait for a slot. Each run takes up to 512 MiB of memory for its buffers. The layers of users take at most half of the slots, rounded up, and one user takes one. With less than three, a layer of one user that takes long keeps those of the other users waiting. |
| `MAX_CONCURRENT_UPLOADS` | `tarreceive` | `8` | Layers received and kept on the tarreceive temp disk at the same time, from the first byte until their temp files are removed. Another layer waits up to 30 seconds for a slot, then gets `503 Service Unavailable` with `Retry-After: 30`; `flynn docker:push` sends the layer again after each `503`, up to 10 times. The users of apps get half of the slots, and one user two of them, so that builds and admins always find one. The last slot of the users is for a user who has none. |
| `MIN_FREE_DISK` | `tarreceive` | `1g` | Free space left on the tarreceive temp disk. A layer reserves twice its declared length (the tar, then its unpacked files) and is refused before anything is written when the free space, less what the layers in progress have reserved, would fall under this: `507 Insufficient Storage` when it does not fit even alone, a retryable `503` when it fits once the other layers finish. While a layer is written the free space is checked every 64 MiB, which also stops a layer sent without a length; it then fails with `507` and its temp file is removed. The layers of the users of apps have [shares](#what-the-layers-of-users-may-take) of the disk. `0` turns the check and the shares off. |
| `UPLOAD_IDLE_TIMEOUT` | `tarreceive` | `60s` | How long a layer or a manifest may send nothing. A stalled one is cut off with `408 Request Timeout`, the connection is closed and its temp file removed. Unpack and `mksquashfs` after the body are not limited by it. |
| `MIN_UPLOAD_RATE` | `tarreceive` | `16k` | The bytes a second that the body of a user of an app brings at least, on average over 2 minutes. A slower one is cut off with `408 Request Timeout`. A layer over 225 MiB has to arrive faster, within 4 hours. `0` turns both off. Builds and admins have no minimum. |
| `PUSH_IDLE_TIMEOUT` | `gitreceive` | `60s` | How long the pack of a `git push` (or the request of a fetch) may send nothing. A stalled push is cut off and refused (see below): git is stopped before the pre-receive hook runs, nothing is built, the repo cache is not stored and the app's build lock is released. The build after the pack is not limited. |
| `MAX_OBJECT_SIZE` | `blobstore` | `32g` | One stored object: a slug, a squashfs layer, a build cache, a repo archive. An append counts the bytes already stored. |
| `APP_QUOTA` | `blobstore` | `100g` | The live bytes stored for one app: its `/slugs/apps/<app>/` and `/tarreceive/apps/<app>/` objects (its slugs, its Docker image layers and manifests), its build caches and its repo archive. |
| `LAYER_GC_INTERVAL` | `blobstore` | off | How often the blobstore deletes Docker image layers that no artifact uses (see [Unused Docker layers](#unused-docker-layers)). A duration (`6h`); unset or `0` is off. |
| `LAYER_GC_GRACE` | `blobstore` | `24h` | How old an unused layer must be before the layer GC deletes it. |
| `UPLOAD_IDLE_TIMEOUT` | `blobstore` | `60s` | How long a PUT body may send nothing. A stalled upload is then cut off with `408 Request Timeout`, nothing is stored, and an overwritten object keeps its old content. |
| `DOWNLOAD_IDLE_TIMEOUT` | `blobstore` | `60s` | How long a GET's client may take no data. A download whose client stopped reading is then cut off (the connection is closed mid-body). A client that reads very slowly can look stalled: its kernel asks for more only when about 1/16 of its receive buffer is free, so with a buffer that has grown to several megabytes a client reading less than a few hundred KiB within the timeout (about 4 to 17 KiB per second at the default) is cut off too. Raise the timeout for such clients. |
| `DELETED_OBJECT_GRACE` | `blobstore` | `1h` | Postgres backend only: how long the data of a deleted or overwritten object is kept before the server removes it, so a download that started before the change can finish. The server looks every 10 minutes, so the space is freed up to 10 minutes after the grace. `0` or `off` does not keep it for ever: it is removed at the next look, and a download still reading it then fails mid-body. |

The idle timeouts are a duration (`90s`, `5m`) or a number of seconds; `0` or
`off` turns one off. A body that keeps sending is not cut off, however slowly it
does, and there is no limit on how long a whole upload takes. Only the uploads of
users to tarreceive have one (`MIN_UPLOAD_RATE`). The three servers
also give clients 30 seconds to send their request headers and close idle
keep-alive connections after 2 minutes.

Sizes are bytes or a number with a binary unit (`512m`, `32g`, `1t`). `0`
or `off` turns a limit off. Set them on the system app; the new release
restarts it and `flynn-host update` keeps the value:

```text
flynn -a gitreceive env:set MAX_PUSH_SIZE=4g MAX_PUSH_DRAIN=512m PUSH_IDLE_TIMEOUT=2m
flynn -a tarreceive env:set MAX_LAYER_SIZE=16g MAX_CONCURRENT_LAYERS=1 MAX_CONCURRENT_UPLOADS=4
flynn -a blobstore env:set MAX_OBJECT_SIZE=16g APP_QUOTA=50g UPLOAD_IDLE_TIMEOUT=2m
```

Each component logs its limits when it starts. An upload over a limit is
refused as soon as its declared length is known, before anything is written,
and otherwise when the limit is passed:

- `git push` prints the limit and the setting, the branch does not move and
  nothing is built:

  ```text
  remote: -----> Push refused: it is larger than the gitreceive limit of 8 GiB (MAX_PUSH_SIZE).
  remote:        Push fewer commits at a time or keep large files out of the repository, or ask an
  remote:        operator to raise the limit with `flynn -a gitreceive env:set MAX_PUSH_SIZE=<size>`.
  error: remote unpack failed: push larger than MAX_PUSH_SIZE (8 GiB)
   ! [remote rejected] main -> main (push larger than MAX_PUSH_SIZE (8 GiB))
  error: failed to push some refs to '...'
  ```

  git prints nothing of an HTTP error answer but its status, so the refusal
  is a normal git answer that rejects every ref. git reads it only after it
  has sent its whole request. A request git sends with its length (a pack
  that fits `http.postBuffer`, 1 MiB unless the client raised it) is
  answered at once, without reading the pack. A larger pack is sent in
  chunks and is read to its end and thrown away, at most `MAX_PUSH_DRAIN`
  past the limit; a push larger than that, or with `MAX_PUSH_DRAIN=0`, is
  cut off at the limit with `413 Request Entity Too Large`, and git prints
  only `error: RPC failed; HTTP 413 curl 22 The requested URL returned
  error: 413` (the message is in the answer body, which
  `GIT_CURL_VERBOSE=1 git push` shows).
- A push that sends nothing for `PUSH_IDLE_TIMEOUT` is refused the same way
  (`remote: -----> Push refused: no data arrived for 1m0s, the gitreceive
  upload idle timeout (PUSH_IDLE_TIMEOUT).`) and its connection closed. git
  prints the reason as soon as it arrives but goes on trying to send its
  pack: a client that is still connected and sends nothing more keeps
  waiting after the message until it is interrupted (`Ctrl-C`), because the
  router keeps its connection open. When the client sends again, git sends
  the rest of its pack as a new request, which is answered `400`, so the
  output ends with `error: RPC failed; HTTP 400` and `Everything
  up-to-date`; the push was still refused. A client that did not ask for
  git's status report gets `408 Request Timeout`.
- Each refused push is logged by gitreceive as `push refused` with the app,
  the setting, the limit, the bytes received and the answer
  (`report-status`, `413` or `408`).
- `flynn docker:push` fails with `layer exceeds the tarreceive limit ...`,
  or, when the image would take the app past `APP_QUOTA`, with
  `blobstore refused the upload: app <id> already stores ... the blobstore
  quota per app is ...` (`507`).
- A `flynn docker:push` that tarreceive has no room for fails with
  `the tarreceive temp disk has ... free; this layer needs ...` (`507`), and
  one that is still waiting for a slot or disk space after its retries with
  `tarreceive is already receiving ...` or `... reserved by layers in
  progress` (`503`).
- A build whose slug is over `MAX_OBJECT_SIZE` fails with
  `blobstore refused the slug (413 ...)`, and one over `APP_QUOTA` with
  `507 Insufficient Storage`; a refused overwrite leaves the old object in
  place.

The app quota counts only finished uploads, so uploads running at the same
time can pass it by up to one object each.

Docker image layers count toward the quota of the app they were pushed to.
tarreceive stores each app's layers under `/tarreceive/apps/<app>/layers/`, so
the same image pushed to two apps is stored, and counted, once for each app,
and a build token cannot store a layer that no app is charged for. Within one
app a layer that is already stored is reused. A release that another app
copies (a pipeline promotion) keeps naming the first app's layers, which stay
charged to that app. Layers pushed before this change, and pushes
with the cluster key that name no app (older CLIs, operator imports), stay in
the shared `/tarreceive/layers/` store, which no quota counts.

### What the layers of users may take

tarreceive takes layers from the builds, from cluster admins and from the users of
apps (`flynn docker:push`, `flynn release:add`). For the last ones there are more
limits, for each tarreceive instance, so that one user does not keep the others
from pushing:

- The layers of one user can hold half of the temp disk, and those of all users
  three quarters of what is above `MIN_FREE_DISK`. An image takes twice the size of
  its tar, so on the usual volume of 20 GiB a user can push an image of 5 GiB, or of
  about 4 GiB when it has many small files, which take more of the disk than of the
  tar. A larger one is refused with `507` before it is sent; an admin can push it.
- The layer of a user reserves its space as it arrives, up to 64 MiB ahead, and not
  all of it at the start. So a push can still fail with a `503` when the disk fills
  up on the way. The CLI sends it again.
- Every file and directory counts as at least one block (4 KiB) of the disk. The
  files may take 8 times the size of the tar and 16 MiB. Only a tar with many
  directories that it has no entry for is over that. A layer can have 1,000,000
  files and directories and 256 directories below each other. Otherwise the answer
  is `400`, and an admin can push the image.
- The layers of two users are unpacked at the same time, and a user waits only for
  their own and for a free slot. To unpack a layer and to run `mksquashfs` may take
  5 minutes, and 2 minutes more for each GiB of the tar. After that the answer is
  `408`. It also stops when the client goes away.
- A body that brings less than `MIN_UPLOAD_RATE` for 2 minutes is cut off. This only
  stops a client that sends a byte now and then to keep its place. A slow line is
  fine: 16 KiB a second is half of what a line of 256 kbit/s brings, and only the time
  in which tarreceive waits for the client counts.
- A layer keeps its place and its part of the disk until it has arrived, so a large
  one has to arrive within 4 hours. Its minimum rate is its size divided by that
  time: 75 KiB a second for 1 GiB, 365 KiB a second for 5 GiB. On a slower line, split the
  layer into smaller ones or ask an admin to push the image.
- One user, or the builds of one app, register two images at a time, and a manifest
  can have 1 MiB.

### Unused Docker layers

Deleting a release deletes its image layers unless another artifact still
names them. A layer that was pushed or reused less than an hour ago can be part
of a push that is still running, so it stays, and counts toward the quota, for
another hour. Then it is deleted unless an artifact names it or a push reused it
again. `flynn release:destroy` says how many such files stay. A layer that nothing names, because its push failed after the
upload (for example the manifest upload or the release failed; a missing
entrypoint is refused before the upload) or its artifact never made it into a
release, is left behind. The layer GC deletes such a layer
(its squashfs and its config) once no live artifact of any app names it, it
is older than the grace period, and no upload of it is running. tarreceive
stores a reused layer's config again, which starts its grace period over, and
checks that the layer is still there before it hands it out.

Run it once from the blobstore app, first as a dry run:

```text
flynn -a blobstore run /bin/flynn-blobstore cleanup-layers --dry-run
flynn -a blobstore run /bin/flynn-blobstore cleanup-layers --grace 24h
```

It prints how many layers it deleted (or would delete) and how many it kept
because an artifact uses them, they are younger than the grace period, or an
upload is running. It deletes nothing and exits non-zero when the controller
cannot list the artifacts. To run it in the blobstore server, set
`LAYER_GC_INTERVAL` (and optionally `LAYER_GC_GRACE`, default `24h`):

```text
flynn -a blobstore env:set LAYER_GC_INTERVAL=6h
```

### Legacy shared slug and manifest directories

Slugs and image manifests stored before they went under each app's prefix sit
in the shared `/slugs/layers/`, `/slugs/images/` and `/tarreceive/images/`
directories, where no `APP_QUOTA` counts them and nothing deleted them once
their release was gone. They are not moved: an app whose current release was
built then keeps using them where they are. `cleanup-legacy` deletes those
that no live artifact names (as a layer or as its image manifest), that are
older than the grace period (default `168h`) and that have no upload running.
It lists them unless you pass `--delete`:

```text
flynn -a blobstore run /bin/flynn-blobstore cleanup-legacy
flynn -a blobstore run /bin/flynn-blobstore cleanup-legacy --delete --grace 168h
```

It deletes nothing and exits non-zero when the controller cannot list the
artifacts. The shared `/tarreceive/layers/` store is handled by
`cleanup-layers` above.

A blobstore upload holds no database transaction or row lock while its body
arrives: the data goes to a new object first, and a short transaction swaps it
in at the end. A slow or stalled uploader therefore neither blocks the next
push's upload of the same cache or slug nor uses up the blobstore's database
connections. The blobstore server also limits request headers to 30 seconds
and closes idle keep-alive connections after 2 minutes, and it deletes the
object of an upload that made no progress for an hour (for example when its
instance stopped mid-upload). Blob GC (`gc.max_inactive_slug_releases`,
default 10 releases kept) frees an app's old slugs.

## DNS and Load Balancing

Flynn has a built-in router that handles all incoming HTTP, HTTPS and TCP
traffic. It is lightweight and runs on every Flynn host, this allows easy
deployment of Flynn without requiring another load balancer in front of Flynn.

We recommend running Flynn with low-TTL round-robin DNS A records pointing at
each host. For automatic failover, health checks should be configured that
automatically remove a host's A record if it is unhealthy.

Alternatively, a TCP load balancer for ports 80 and 443 can be configured in
front of the Flynn router, this may increase overhead and complexity but can
make sense in some environments.

Each router process caps in-flight HTTP requests at 512 per app. A 3-host
cluster is three separate caps of 512, not one cap of 1536 and not a single
router enforcing 1536. Idle keep-alives, TCP ports, and file descriptors stay
uncapped. See [Apps — Routes](apps.md#routes). The router rolls one host at a
time (`one-down-one-up`); during that roll only the updated hosts enforce the
cap.

## Firewalling

A firewall preventing external access must always be configured on or in front
of Flynn hosts. Open these to the internet:

* 80 (HTTP)
* 443 (HTTPS)

Do not open `3000–3500` or `10000–29999` as a range. Each live TCP route is one
public listener and one UFW allow from Anywhere, on every host. `flynn-host`
opens and closes that port from the live route list. `FLYNN_INSTANCE_PORT`
(`3000–3500`) is a separate allocator and is opened only on the hosts running
that instance.

Internal cross-host cluster communication happens on a variety of UDP and TCP
ports and should not be restricted.

The installer owns public 22/80/443 and private cluster CIDRs. After install,
`flynn-host firewall` shows managed UFW rules. Use it to allow a peer that is
not in a private CIDR, or to pin an extra TCP port that is not a route. User
and build jobs are separately blocked from those host ports and from discoverd
by overlay iptables, even though UFW allows the cluster CIDR for host-to-host
traffic. They can open only the ports of live TCP routes, as everybody can.

```text
sudo flynn-host firewall
sudo flynn-host firewall:peer:add <ip>
sudo flynn-host firewall:expose 12000
sudo flynn-host firewall:sync
```

`firewall:peer:remove` and `firewall:unexpose` drop those extra allows.
`--peer-ips` and `--ports` on `firewall:sync` seed extra allows stored for later
syncs. `firewall:sync` does not read the route list. The host daemon does, every
15 seconds.

### Job egress deny list

User, build and datastore jobs cannot open connections to `169.254.0.0/16`
(link-local). That range holds the cloud instance metadata service
(`169.254.169.254` on AWS, GCP, Azure, and most other providers), which hands
out the node's instance credentials and user-data. Datastore engines are
covered because tenants can make them dial an address (ClickHouse `URL`,
`S3` and `MySQL` table engines, database extensions). System jobs are not
affected, so cluster backups, plugin backup and dump tasks (system-class
one-off jobs) and the blobstore keep reaching an S3-compatible endpoint
anywhere, including inside a listed range. Engines themselves need nothing
outside the cluster.

To deny more ranges to user, build and datastore jobs, set
`FLYNN_JOB_EGRESS_DENY` in the
`env` of `/etc/flynn/host.json` on every host to a comma-separated list of IPv4
CIDRs (a bare IP means `/32`), then restart `flynn-host`:

```json
"env": { "FLYNN_JOB_EGRESS_DENY": "168.63.129.16,10.20.0.0/16" }
```

For example, add `168.63.129.16` (the Azure platform endpoint) or a private
range with services tenants must not reach. `169.254.0.0/16` is always
denied, even when the list is set. An invalid entry stops `flynn-host` from
starting job networking, so a typo cannot leave a range open. Do not list
the overlay network: it would cut user jobs off from datastores and engines
off from their peers. A range that holds the cluster nodes is fine: for
datastore engines, node IPs stay under the job isolation rules (discoverd
open, every other port dropped). User and build jobs then cannot open the TCP routes on
those nodes. There is no per-class allow list; to let
jobs reach a range, leave it off `FLYNN_JOB_EGRESS_DENY`. On restart,
`flynn-host` removes rules for ranges you took off the list. The rules are
`FORWARD` DROPs tagged `flynn-egress-deny` (`sudo iptables -S FORWARD | grep
flynn-egress-deny`).

### Exporting datastores

HTTP apps get a stable hostname on the cluster domain. `addons:expose` assigns
the lowest free TCP port in `10000–29999` (or `-p` inside that window):

```text
flynn -a myapp addons:expose postgres
# The cluster firewall will open TCP 10000.
```

`addons:expose` creates a leader TCP route (default hostname
`<service>.<cluster-domain>`, for example `postgres.example.com`) with TLS
passthrough so Postgres/MySQL native SSL still works. `--auto-tls` switches the
route to TLS terminate and attaches a Let's Encrypt cert (HTTP-01 still uses
ports 80/443). See [Databases](databases.html.md) and each engine page.

The host daemon opens that one port on every host (`flynn-expose` in UFW). It
does not open the rest of `10000–29999`, and it does not open the router
pre-bind `3000–3500` unless a live route still uses one of those ports. Ports
outside the pre-bind listen when the route exists. Existing routes in
`3000–3500` keep their ports. `firewall:expose` pins a port that is not a
route so it stays open if the controller is unreachable. After
`addons:unexpose`, the daemon closes the route port. Run
`sudo flynn-host firewall:unexpose PORT` only if you pinned it.

Treat an exported datastore port as public. Prefer TLS and a VPN when you can.
In-cluster apps keep using the `*.discoverd` names in `DATABASE_URL` /
`REDIS_URL` / etc.; they do not need a TCP route.

Outbound Internet access is required to deploy apps using many of the default
buildpacks.

## Automation

Installation and management of Flynn clusters can be automated using a variety
of existing tools. We recommend using tools that you are familiar with to create
a repeatable system for deploying Flynn clusters. This will allow you to quickly
start new clusters for testing, updates, and failure remediation.

When possible, we recommend deploying immutable infrastructure and deploying new
clusters for updates and major configuration changes.

## Backups

Flynn supports full-cluster backup/restore as well as export/import of
individual applications (including their databases).

### Cluster Backup

To take a full-cluster backup, run `flynn-host backup --file backup.tar`.
The tarball holds the cluster root secrets (`flynn.json` release env and the
Postgres dump), so `flynn-host backup --file` and `flynn cluster backup --file`
write it owner-only (mode 0600, tar entries 0600). The file is written to a
temp file beside the destination, synced, and renamed into place, so a failed
backup never replaces an earlier one. A backup that is interrupted (`Ctrl-C`,
`kill`, or a lost SSH connection) removes its temp file and exits with an error.
After a crash or a `kill -9`, delete the file `.backup.tar.tmp-<number>` beside the
destination by hand: it has the same secrets. Keep the backup off shared storage.

When the [stored secrets](security.md#stored-secrets) are encrypted, which is so on
a new cluster, the whole file is encrypted too, and the command prints the ID of
the secrets key that a restore needs. Without that key the backup cannot be opened
by anybody. Save the key once with `flynn-host secrets:export-key --file=FILE`, and
keep it in another place than the backups. `flynn-host backup --check --file
backup.tar --secrets-key-file=FILE` reads a whole backup, lists the files in it and
says if this key opens it. It changes nothing. Run it from time to time. When the
command prints that the backup is NOT encrypted, the file has every secret of the
cluster in clear text.

A file named `backup.tar` is created with the data needed to stand up a new
cluster: `flynn.json` (discoverd/flannel/postgres/controller, plus plugin
apps that were included), `plugins.json` (which plugins were installed), and
a full `pg_dumpall` of the **platform** Postgres appliance (controller,
blobstore files including plugin image layers, and plugin metadata databases
attached to `platform-postgres`). An installed plugin record that still has
a `cluster_backup` block is dumped into the tarball. `MYSQL_PWD` and
`MONGO_PWD` do not create that block. Those appliance archives are not tenant
data. Tenant volumes are not in the tarball. Tenant Postgres, MongoDB, Kafka,
ClickHouse, Redis, and MySQL dumps are objects under
`backups/<owner>/<resource>/<timestamp>/<segment>` and are not applied by
cluster restore. Kafka and ClickHouse volumes are not in the tarball either.
`flynn-host backup` prints that tenant dumps under `backups/` are not applied
by cluster restore. [`production:check`](#production-check) warns when there
is no Postgres, Redis, or MySQL primary and no MongoDB, Kafka, or ClickHouse resource, and fails in both hosted and
self-hosted mode when a counted resource's last success is missing or
strictly older than 24 hours plus one hour. A postgres blobstore (`DEFAULT_BACKEND` empty or type `postgres`) is
refused for those dumps in both tenancy modes; run
`flynn-host blobstore:set --migrate --delete` first. That refusal does not
change the blobstore line above (hosted `fail`, self-hosted `warn`). If the current postgres release has no formation row
yet (seen after an updater deploy), backup copies process counts from
another scaled formation on that app instead of failing. Restore does
**not** re-run `flynn-host plugin:install`; plugin apps come back with
postgres. Every database volume stays out of the tarball, so those volumes
come back empty. Restore a tenant Postgres, MongoDB, Kafka, ClickHouse, Redis, or MySQL resource
from its blobstore timestamp after the cluster is up. Those objects are not
applied by cluster restore. App slugs and container images stored in the blobstore Postgres
backend are restored from that dump. If blobstore was switched to S3,
MinIO, GCS, or Azure (`flynn-host blobstore:set` / `DEFAULT_BACKEND`),
object bytes stay in that bucket; the backup still includes controller env
so restore reconnects to the same backend. Keep the bucket (and
credentials) when you restore. Leftover blobstore large objects stay in
that platform dump. A green `production:check` blobstore line does not
prove they were removed.

The Vagrant upgrade smoke (`script/vagrant/suite.sh`) exercises this
path after the in-place `--force` updates: backup, `install --clean`, then
`flynn-host bootstrap --from-backup`.

### Cluster Restore

To restore from a full-cluster backup, follow [the manual installation
instructions](installation/manual.md) and modify the `flynn-host bootstrap`
command to include an extra flag: `--from-backup backup.tar`. The cluster size
does not need to be the same, but the `--min-hosts` flag and cluster discovery
flag should be specified. The `CLUSTER_DOMAIN` variable is ignored, the domain
of the previous cluster will be used.

For an encrypted backup add `--secrets-key-file=FILE` with the saved secrets key.
The hosts of the new cluster get this key. Before anything is changed the command
reads the whole backup, and stops when the file is damaged or needs another key: it
then prints the ID of the key that is needed. On a host that has the key already in
`/etc/flynn/secrets-key` the option is not needed. A host that was in another
cluster keeps the key of that one, and the command refuses it: save that key if you
still need it, and delete the file on each host. A backup in clear text, for example
from an older version, restores without a key. The new cluster makes a key and
encrypts the secrets after the restore, so save its key as for a new cluster.

The restore stops when Postgres refuses a statement of the backup, for example when a
table or its rows cannot be loaded. The error names the database, the statement and the
reason with its Postgres error code, but not the values in the statement, because they can
be secrets. Data of the backup is missing then, so do not use that cluster. Two errors about
the empty database `postgres` come with every good backup and are not reported;
`DEBUG=true flynn-host bootstrap …` prints them with the other output of `psql`.

A backup taken before system releases carried their keys is filled on
restore, before the blobstore starts and before the scheduler starts the
rest. A blobstore release with no `AUTH_KEY`/`CONTROLLER_KEY` gets `AUTH_KEY`
set to the restored controller key, and a missing `ACCESS_TOKEN_KEY` is copied
from the controller release (it is the public half of the cluster's
access-token keypair, so a new random value would verify nothing). Router and
logaggregator releases without a cluster key get `CONTROLLER_KEY`, and
tarreceive gets missing `CONTROLLER_KEY`, `AUTH_KEY`, and `ACCESS_TOKEN_KEY`
the same way. Each change is a new release, and the restore prints the key
names it filled, never the values. A key present in the backup is never
replaced, except an `ACCESS_TOKEN_KEY` that does not parse (the app ignores or
rejects it), which is replaced with the controller's and reported as a
warning.

A backup from before July 2026 can have no access-token keypair at all. When
the controller release has no valid `ACCESS_TOKEN_KEY`, the restore generates a
new keypair before the controller starts. The controller, gitreceive, and taffy
get both halves, and blobstore and tarreceive get the public one. Keys of
another pair on these releases are replaced, because the controller could not
check their tokens. When the controller has only the public key, and gitreceive
or taffy has no valid pair, the restore warns and keeps going: run
`flynn-host update` to repair the keypair.

When the controller release has no cluster key to copy, the restore stops
before starting the blobstore and names the missing key.

Restoring a singleton backup onto `--min-hosts 3` keeps the backup's
`SINGLETON` flag and process counts so the platform Postgres appliance can
elect a leader during wait/dump. After the controller is up, the scheduler
promotes that appliance to HA (new `SINGLETON=false` release at scale 1, then
data process scale 3) once three hosts are active. Restoring onto a single
host still forces singleton scale. Growing a live singleton cluster to three
hosts uses the same path for platform Postgres. Only releases that already
have `SINGLETON=false` are scaled to 3.

MySQL instances (`mysql-<word>-<digits>`) do not set `SINGLETON`, so they stay
at one process. MongoDB, Kafka, and ClickHouse resource apps are not promoted
by that scheduler path. `flynn-host mongodb:availability system` (and the Kafka
and ClickHouse commands) grows each resource one member at a time, up to three
when three hosts are registered. `manual` leaves the formation alone. Hosted
and self-hosted clusters use the same path.

### App Export

To export a single app, run `flynn -a APPNAME apps:export --file app.tar`. A file
named `app.tar` will be created with the app configuration and image, along with
the data of the app's databases that the export can dump (see below). The app
export can be restored to the same cluster under a different name, or a
different Flynn cluster. The export holds the release env (app secrets) and the
database dumps, so `--file` writes it owner-only (mode 0600, tar entries 0600)
the same way as a cluster backup: to a temp file beside the destination,
synced, and renamed into place. A failed export, including a full disk on the
final flush, exits non-zero and never replaces an earlier export. Without
`--file` the tar goes to stdout and its mode is whatever the redirect creates.

The export never leaves out a database silently. Each resource attached to the
app (`flynn addons`) is listed in the archive's `resources.json` and is either
dumped into the archive or makes the export fail:

| Resource | In the export |
| --- | --- |
| Built-in Postgres or MySQL appliance (`FLYNN_POSTGRES` / `FLYNN_MYSQL` on the app) | `postgres.dump` / `mysql.dump`, as before |
| Plugin Redis (`addons:create redis`) | `resources/<name>.dump`, taken with the plugin's `redis:dump` |
| An add-on whose plugin has the actions `export` and `import` (Postgres and MySQL, from the version that says so in its README) | `resources/<name>.export`, with every database in the resource |
| Any other plugin add-on (MongoDB, ClickHouse, Kafka, an older Postgres or MySQL plugin) | Not included. The export fails, names the resource and its provider, and prints the plugin command that backs it up (`flynn -a APPNAME pg:dump <name>` stores the dump in the cluster blobstore; `flynn -a APPNAME mysql:dump <name> --file <file>` writes a file) |

The jobs that export and import an add-on run in the app and use the login that
the app has for it. When that login cannot read something in the resource, or when
a new resource could not load it, the export fails and says what. A MySQL server
does not show a login the databases on which it has no right, so the export does not
know about them. What is not in a database, such as its other users, is left out with
a warning. A follower of such an add-on is not exported, because a copy of it would
not follow anything: the export fails and names it. Add a follower to the new app
after the import.

To export the app anyway, back those databases up with the printed commands
and rerun with `--skip-databases`. The export then prints a warning for each
resource it leaves out and lists them under `databases-skipped` in
`resources.json`. With this flag it also leaves out an add-on whose `export`
fails, and still exits with status 0. Its last line then says that the export is not
complete, with the names of the resources.

A plugin add-on, such as `scheduler` with its jobs, is not a resource and is
not in an export. An app that has one fails the export with the add-on's
name. Nothing the add-on holds is in the export, so save it first with the
add-on's own commands (`flynn -a APPNAME scheduler:list` for the scheduler's
jobs). `--skip-addons` then exports without it, warns, and lists it in the
archive's `addons.json`; the import warns that the new app does not have it,
and you add it and set it up again
(`flynn -a APPNAME addons:create scheduler`). `--skip-addons` also lets the
export go on when the add-ons cannot be listed, which happens for every app
while an add-on plugin is down.

Slug and image layers are copied by a one-off on the blobstore app, using the
blobstore release. That job is a system job, so it can resolve
`blobstore.discoverd`. It authenticates with the release `AUTH_KEY`. The
blobstore image is busybox plus `flynn-blobstore`; it does not contain curl.

### App Import

To import an app, run `flynn apps:import --file app.tar`. This will create a new app
on the cluster, import the configuration, create databases, and import the data
from the exported app. Layer uploads use the same blobstore-app one-off as export. If you'd like to provide a new name for the app, the
`--name` flag may be specified. By default a new route is created based on the
app name and the cluster domain. To import the old routes in addition to the new
route, add the `--routes` flag.

The new app does not get the account or the creator of the exported app. It
belongs to the account that `--owner <handle>` names, else to the `flynn context`
handle, else to the user who imports it. With the cluster key and no `--owner` it
belongs to no account, and the import prints the account that the exported app
had. A restore of a tenant's app needs `--owner`.

Each database dump in the export is restored into a new resource provisioned
for the new app: a plugin Redis dump through the plugin's `redis:restore`,
retried for up to five minutes while the new instance starts, and an `.export`
once, through the plugin's `import`, which waits for the instance itself. It
refuses a database that has something in it. When it fails, the new app has no
release and the new resource can have a part of the data. Delete the app with
`flynn -a APPNAME apps:destroy`, which deletes the resource too, and import again.
`--skip-databases` goes on without the data that does not load: the import warns,
deletes the new resource, and the app has no connection env for it. When the
installed plugins cannot restore a resource at all, the import says so before it
makes the app. A new resource has the default runtime of its type. The import cannot
read how much space its volume has, so data that does not fit fills the volume, and
the database stops. The Postgres plugin also keeps the dump of a database on the
volume of the import job, which has 20 GiB: a larger dump cannot be imported. The new
app never gets the source app's database connection env: `DATABASE_URL`,
`REDIS_URL`, `FLYNN_POSTGRES*`, the `FLYNN_<ENGINE>_<COLOR>_URL` attachment
variables and the other keys `resources.json` lists for each resource are
dropped with a warning, and the new resources add their own.

A new resource gets the names that the app had for the old one: `ANALYTICS_URL`
and `FLYNN_POSTGRESQL_AMBER_URL` lead to the copy, and `DATABASE_URL` or
`REDIS_URL` leads to the copy of the resource that had it. `resources.json`
records them as `attachments` and `conventional_url`. An archive of an older CLI
does not have them. Its resources get new color names, and the first one restored
gets `DATABASE_URL` or `REDIS_URL`: check them with `flynn addons` after the
import.

For an archive made before `resources.json` existed, the import drops every
database connection variable (database URL schemes, `PG*`, `MYSQL_*`,
`FLYNN_POSTGRES*` and the other add-on keys). A resource that was left out with
`--skip-databases`, by the export or by the import, has no copy in the new app;
create one with `flynn addons:create` and restore your own backup into it. Pass
`--keep-database-env` only when the copy should share the source app's
databases: the env is then copied as is and plugin dumps are not restored.

## SSH Client Key

Some apps require a SSH private key to download dependencies or submodules while
deploying. Flynn supports configuring a single SSH client key for the platform
that will be used whenever SSH is used during builds triggered by `git push`.

To configure the keypair, set the `SSH_CLIENT_KEY` and `SSH_CLIENT_HOSTS`
environment variables on the built-in `gitreceive` app:

```text
flynn -a gitreceive env:set SSH_CLIENT_HOSTS="$(ssh-keyscan -H github.com)"\
   SSH_CLIENT_KEY="$(cat ~/.ssh/id_rsa)"
```

The key is opt-in per app, because buildpack code from every tenant runs in the
build. Set `SSH_CLIENT_KEY_APPS` on `gitreceive` to `*` (single-tenant cluster:
every app) or to a comma-separated list of app names or IDs:

```text
flynn -a gitreceive env:set SSH_CLIENT_KEY_APPS="billing-web,billing-worker"
```

With `SSH_CLIENT_KEY_APPS` unset, no app receives the key, gitreceive drops
it from its environment at start, and `ssh` submodule URLs are refused. For an
opted-in app, gitreceive fetches `ssh` submodules with the key, public
addresses only (see [Apps — Git submodules](apps.md#git-submodules)). The
gitreceive image installs the OpenSSH client for this. The key is written to
disk only for the length of each fetch: a mode 0600 file in a private
directory on tmpfs (`/dev/shm`), removed when the fetch ends; it is never
`~/.ssh/id_rsa`. Host keys are checked strictly against `SSH_CLIENT_HOSTS`
(hashed `ssh-keyscan -H` output works); gitreceive never accepts an unknown
host key. Check the keys `ssh-keyscan` printed against the fingerprints your
git host publishes before you set them. A push whose submodule host has no
entry fails with `ssh submodule URL for app <app> requires a host key for
<host> in gitreceive SSH_CLIENT_HOSTS, which is not available`, and one with
no `SSH_CLIENT_KEY` set fails with `... requires the cluster SSH client key
(gitreceive SSH_CLIENT_KEY), which is not set`. For an opted-in app
the slugbuilder stages the key in a root-only file (mode 0600), loads it into
an `ssh-agent` and deletes the file before any buildpack runs. Buildpack code
gets `SSH_AUTH_SOCK` and can authenticate with the key while the build runs, but
cannot read the key bytes (they are not in the environment or on disk), and the
agent is stopped when compilation ends. `SSH_CLIENT_HOSTS` is forwarded on the
same terms. A buildpack that opted-in apps run can still use the key to
authenticate to any host while the build runs, so opt in only apps you trust.

## Monitoring

Flynn provides a status endpoint over HTTP that exposes the health of system
components at `http://status.$CLUSTER_DOMAIN` (for example,
`https://status.1.localflynn.com`). The status endpoint returns a status code
along with a more detailed JSON response. If any core components are unhealthy,
the HTTP status will be 500.

Requests to the status endpoint require a `key` parameter (example:
`https://status.1.localflynn.com/?key=$AUTH_KEY`) when they come from IP
addresses that are not reserved for private use. Forwarded headers
(`X-Forwarded-For`, `X-Real-IP`) are ignored unless the TCP peer itself
is already a private address (Flynn's router). A public client cannot
skip the key by spoofing a private forwarded IP.

The `$AUTH_KEY` may be retrieved with this command:

```text
flynn -a status env:get AUTH_KEY
```

### OpenTelemetry (Grafana, Alloy, collector)

OpenTelemetry metrics are an **optional plugin**. Clusters that do not install
it do not export OTLP. After `flynn-host plugin:install otel`,
`flynn-host otel` forwards **host metrics** (CPU, memory, disk, load, job
counts) to any OTLP/HTTP endpoint (`http://host:4318`, Grafana Alloy, the
OpenTelemetry Collector, Grafana Cloud OTLP). Path `/v1/metrics` is appended.
The plugin `/exporters` API requires the cluster key (HTTP Basic with an empty
username, or Bearer). `flynn-host otel` sends it automatically
(`CONTROLLER_KEY` / `AUTH_KEY`, else the controller discoverd `AUTH_KEY`).
Collector `--auth bearer` / `--auth basic` on `otel:add` are OTLP exporter
headers, not this Flynn API.

```text
sudo flynn-host plugin:install otel

# Metrics to a local collector
sudo flynn-host otel:add http://alloy.example:4318

# Grafana Cloud (or any collector that needs a header)
sudo flynn-host otel:add --header "Authorization: Bearer TOKEN" https://otlp.grafana.net/otlp
sudo flynn-host otel:add --insecure https://collector.example:4318

sudo flynn-host otel
sudo flynn-host otel:remove <id>
```

Job logs stay on syslog. The in-cluster aggregator keeps the newest 10,000
lines per app id in each aggregator process. That ring is a live tail.
It is dropped when the app is deleted, or after `LOG_BUFFER_TTL` (default
`168h`, set with `flynn -a logaggregator env:set LOG_BUFFER_TTL=72h`) with
no new line and no follower.
`flynn log` reads it. It is not a cluster total and it is not retention.
A new aggregator with no record of a host is refilled from that host's
files with at most the newest 10,000 lines per app, and only for apps that
logged within `LOG_BUFFER_TTL` and that the controller still lists.
Each host also writes `/var/log/flynn/<app-id>.log`, rotating at 100MiB
with one backup, about 200MB per app on that host. Those files are not a
cluster total either. A hosted cluster and a large self-hosted cluster
both need an operator syslog sink for retention. `tenancy_mode` does not
change the path that copies stdout.

`flynn log-sink` is **per app**. `flynn-host log-sink` is cluster-wide and
accepts `--scope` / `--app` filters. `production:check` counts only
cluster sinks: `syslog+tls`, format `rfc6587`, no prefix, covering system
and app logs. `syslog://`, `--insecure`, `newline`, `prefixed_newline`,
and a prefix template do not. The prefix of a sink that a cluster admin makes is a Go
template of the job and can print environment variables and secrets; that of a user is
plain text ([Security](security.md#log-sinks-of-an-app)). Stdout and stderr are copied as
the process wrote them.

```text
sudo flynn-host log-sink:add syslog syslog+tls://logs.example:6514/
flynn -a myapp log-sink:add syslog syslog+tls://logs.example:6514/
```

A slow sink drops lines. It does not stall the process. Except for the sink of a user,
a line dropped from the sink buffer is resent later from the host's log file for that app, so it
arrives late and out of order rather than not at all (unless the on-disk
queue dropped it too). `GET /host/status`
includes `log_drops` for that host process: sink-buffer drops plus on-disk
queue drops. Follower timeouts are not included. The count resets when
`flynn-host` restarts. Do not tail the aggregator's `GET /log`,
`GET /snapshot`, or TCP port 514. Those listeners are unauthenticated, and
any app name selects a ring.

The dashboard still shows live metrics for operators who are already logged in.
`flynn-host metrics` prints a live host snapshot without the dashboard.
`flynn-host alert` stores cluster rules (CPU, memory, disk, load, running jobs)
in the dashboard plugin; `flynn alert` and `flynn metrics` are the app-scoped
equivalents. The dashboard Alerts tab logs each firing window (newest first) and
shades those periods on the matching metric charts.

## Debugging

Flynn is a self-hosting system, this allows you to use the `flynn` and
`flynn-host` tools to introspect, configure, and debug the system. All
components with the exception of the `flynn-host` daemon appear as and can be
managed as apps in Flynn.

### Retrieving logs

Logs can be retrieved using several methods.

The `flynn -a $APP_NAME log` command will retrieve up to the last 10,000 lines
per app id from each aggregator process, and can also follow the stream as new
log lines are emitted. That ring is a live tail. It is not a cluster total.

When a slugbuilder, dockerbuilder, release, or postdeploy job stops, the
controller stores that job's stdout and stderr in Postgres, gzipped, keeping
the last 4 MiB. The git-push transcript (release creation, the release
command, postdeploy, and the deployed line) is stored the same way on the
release. Any controller node reads those rows, and the dashboard shows them
for that deployment after the in-memory 10,000-line log has moved on. Deploys
from before this was recorded still come from the live log, which only has
recent lines. Host files under `/var/log/flynn` remain the on-disk log for
every job.

The `flynn-host log $JOB_ID` command on a server will retrieve the logs for
a specific job. Pass an app name instead (`flynn-host log dashboard`) to get
logs from every job of that app; `-a` includes jobs that are no longer
running. `--follow` streams new lines from running jobs. A list of all jobs,
including those that are no longer running can be retrieved with the `flynn-host
ps -a` command.

Flynn stores logs from jobs in `/var/log/flynn` on each host. There is one log
file for jobs from each app that has been run on the host. All logs from jobs
tagged with the same app ID will go into a file named
`/var/log/flynn/$APP_ID.log`. When a log file reaches 100MiB, it is
rotated and a new file is created. One previous rotated log is kept, for a
maximum of about 200MB of logs per app per host, plus logrotate's daily copies.
That is not a cluster total. The files of a deleted app are removed 7 days after
its last line.
Lines dropped because the sink buffer or this file's queue was full are
counted in that host's `GET /host/status` field `log_drops`.

systemd manages the `flynn-host` daemon. Logs are in `/var/log/flynn/flynn-host.log`
(also `journalctl -u flynn-host`).

If the daemon looks stuck (for example a job stays `starting`), run
`sudo pkill -USR2 -x flynn-host` before restarting it. The daemon keeps running
and writes every goroutine's stack to
`/var/log/flynn/flynn-host-goroutines-<time>.txt` (owner-only), and
`flynn-host.log` names the file. Sending `SIGUSR2` to a job's `containerinit` writes the same dump into that
job's log as init lines.

The `flynn-host collect-debug-info` command will collect information about the
system it is run on along with recent logs from all apps and the `flynn-host`
daemon. By default it writes them to an owner-only (0600) tarball on that
host (`--filename` picks the path) and sends nothing over the network. Before
writing, it replaces cluster secrets from `/etc/flynn/host.json`, secret values
from every job's environment, and secret-looking text (`KEY=value` pairs with
secret names, URL passwords, `Authorization` headers, password flags such as
`redis-cli -a`) with `[REDACTED]`. Redaction is best effort, so read the
archive before you share it. `--upload` sends the redacted files to a secret
[GitHub Gist](https://gist.github.com) instead; it needs a personal access
token, saved to `~/.flynn/github_token`, and lists the files and destination
before sending. Give the token with `--github-token-stdin`: at a terminal it
is asked for without echo, or pipe it in
(`cat token | sudo flynn-host collect-debug-info --upload --github-token-stdin`).
`FLYNN_GITHUB_TOKEN` is used for one run and not saved, ahead of the stored
token; `GITHUB_TOKEN` is used only when no token is stored. Set the variable
without typing the token into a command
(`read -rs FLYNN_GITHUB_TOKEN; export FLYNN_GITHUB_TOKEN`); `sudo` drops it
unless you pass `--preserve-env=FLYNN_GITHUB_TOKEN`. `--github-token=TOKEN`
still works and `sudo FLYNN_GITHUB_TOKEN=... flynn-host ...` does too, but
the token is then readable in `ps` on the host while the collection runs and
stays in the shell history. Under `sudo` the saved file keeps the owner of
`~/.flynn`.

### Internal Databases

The `controller`, `router`, and `blobstore` components store data in a
PostgreSQL cluster managed by Flynn.

`flynn pg:psql` is the postgres plugin, for an app's own database. It is not a
public console, and it is not how you open the platform database. The platform
database is `flynn-host pg:psql` (and `pg:dump` / `pg:restore`) on a cluster
host. That host command runs `psql` as the appliance superuser, starting in
the controller database; `\l` lists every platform database and `\c <name>`
switches to one.

* **Cluster operators** who registered with `flynn cluster:add` / `flynn-host
  cli-add-command` have the controller key. That key is cluster-admin (treat it
  like root). They open the platform database with `flynn-host pg:psql` on a
  cluster host. Do not put that key in application config or share it with
  dashboard-only users.
* **Dashboard users** (`flynn login`) only act on apps they were granted. The
  Team role (View=`app:read`, Deploy=`app:deploy`, Manage=`app:write`,
  Admin=`app:admin`) is what the controller enforces
  on every CLI command. They can `flynn pg:psql` their own app's database, once
  the postgres plugin is installed, when the role includes write-level access.
  They cannot open a console on `controller`, `blobstore`, `postgres`, or other
  system apps. Those consoles are `flynn-host pg`, which uses the cluster key.
* **Application jobs** cannot reach `postgres-api`, `controller`, or
  `blobstore` on the overlay. They may resolve and TCP to the **leader**
  host Flynn put in that app's `DATABASE_URL` / `REDIS_URL` (an isolated
  instance such as `leader.redis-lagoon-59415.discoverd`), not another
  app's datastore and not internal names like `postgres.discoverd`. Each
  Postgres role can CONNECT only to its own database; `PUBLIC` CONNECT is
  revoked, so one app's user cannot open another app's (or the
  controller's) database.

User-app consoles: `flynn -a myapp pg:psql` from the postgres plugin. Platform
database: `flynn-host pg:psql` on a cluster host.

## Updating

There are two ways to update Flynn: in-place and backup/restore. The in-place
updater is new and we do not consider it to be stable. The most reliable
update method is backup/restore.

### Backup/Restore

The backup/restore update method involves taking a full backup of the cluster
and restoring it to a new cluster with the new version of Flynn.

1. Take a backup of the cluster with `flynn-host backup --file backup.tar`, and
   save the secrets key with `flynn-host secrets:export-key --file secrets-key`.
2. Install the new version of Flynn on a new cluster by following [the manual
   installation instructions](installation/manual.md) up to but not including
   the bootstrap step.
3. Run the `flynn-host bootstrap` command from the installation guide with an
   added flag pointing at the cluster backup file: `flynn-host bootstrap
   --from-backup backup.tar --secrets-key-file secrets-key`
4. Update the DNS records that point at the old cluster to point at the new
   cluster.

### In-place update

The in-place updater is new and could cause cluster failure. We recommend taking
a full backup of the cluster first with `flynn-host backup`. There is almost
zero downtime during the cluster update, however database clusters may be
unavailable for a few seconds while they are updated.

To perform an in-place update of **binaries on one host** (no other nodes, no container image rollout), run `flynn-host update`. A newer GitHub release always continues past the flynn-host re-exec (init, CLI, daemon restart, and—on a single-node cluster—image rollout) without `--force`. `--force` repeats an update when the host is already on that version. `flynn-host update --check` only reports whether a newer GitHub release exists; that lookup is cached in `~/.flynn/update-check-cache.json` for one hour (same file, TTL, and `FLYNN_UPDATE_CHECK_*` variables as `flynn update --check`). `--check --force` or `FLYNN_UPDATE_CHECK_TTL=0` refreshes the cache. Installing still fetches a live release.

To update **every host**—push new `flynn-host` binaries to all peers, pull image layers on each node, and deploy system apps—run `flynn-host update --all-nodes` (after taking a backup as recommended above). The router holds host ports 80/443, so the updater stops the old router before starting the replacement, one host at a time on a multi-node cluster (other nodes keep serving; a single-node cluster still has a brief HTTP/HTTPS blip). Redis appliances use the same one-down-one-up strategy so `/data` is reused. In hosted mode the router, the controller and the other system apps never reserve CPU or memory, so tenant reservations cannot block their replacement, and every stop-first roll checks that its replacement can be placed before it stops a job: one that cannot be placed fails that deploy with `no job was stopped` (see [Architecture — Controller](architecture.html.md#controller)). The persistent discoverd and flannel jobs are swapped onto the new image one host at a time. Before the first job is stopped, the updater writes the new release's formation pinned to no host, and then adds each host to it as that host is swapped. Replacing discoverd moves the scheduler leader, and the v20261114.0 scheduler's first formation sync as leader scaled down any formation written after that sync read its list. Upgrading from that release, this stopped the new discoverd and flannel jobs (`3 started jobs were stopped right away`). Because the formation is written first, it is in that list. If a started job is still stopped right away, the updater writes the formation again with changed tags so the scheduler applies it again. The updater does this up to three times. To find the hosts, the updater retries the discoverd host list for about 30 seconds, and if it still fails (or returns no hosts) the update stops with an error instead of leaving those two apps on the old image or guessing a single-node controller strategy. System apps update in dependency order, so an app other apps depend on updates before them: discoverd, the blobstore, the controller, then taffy, the router, gitreceive, tarreceive and logaggregator, then Postgres, then status. The controller goes before the apps that call its API because its deployer and scheduler run every later deploy. Before this order the router updated first. On a cluster upgraded from before the router API required the cluster key, the old scheduler then got `401` from the new routers until the controller deploy replaced it, and jobs waited about 10 seconds for the backend-up and drain fallbacks in that window. An update that stops between two apps leaves a newer app next to an older one, and both sides support that. Each app moves to a release that carries the new image, and the old release's formation is scaled to zero before the app is pointed at the new one, so an update that stops partway is resumed by the next `flynn-host update`. When an app is already on the new image, the updater still scales any other release of that app that has a nonzero formation down to zero (unless the current formation is itself empty) and stops that release's leftover jobs, so a rerun clears a formation an earlier failed update left active. A discoverd that was just replaced answers from its last snapshot until it has re-applied its raft log, usually for about a second: in that window it refuses instance, leader and service meta lookups with a retryable 503 so clients ask another discoverd. Before service meta reads were refused too, the discoverd on a v20261114.0 Postgres primary's host answered 404 for the cluster state, and that primary stopped adding new peers, so the system Postgres deploy timed out. The updater's controller calls also look the controller up again with backoff when the lookup is empty or every address refuses, for up to 2 minutes per connection, and the host-infra formation reads and writes after the swap retry for up to 3 minutes; each wait is logged (`waiting for controller.discoverd`, `waiting for the controller after the host-infra swap`) and an update that runs out of time names the call, the wait and the last error. Use `flynn-host update --skip-images` to roll binaries out everywhere without touching images. After system apps, user apps are left running unless you pass `--recycle-user-apps`: that deploys git/slug apps onto the new slugrunner and recycles docker/container-stack and `flynn docker:push` processes on their current image. Restarting `flynn-host` itself also leaves containers running (`KillMode=process`). Without the recycle flag, the next git push or dashboard deploy of a user app picks up the new slugrunner artifact. Apps created in the dashboard or with `flynn apps:create` that have never been deployed are skipped; a missing release on a required system app still fails the update. Missing cluster secrets (`AUTH_KEY` / `CONTROLLER_KEY`, `DISCOVERD_AUTH_KEY`, blobstore `ACCESS_TOKEN_KEY`) are copied onto system-app releases from controller/postgres/gitreceive so an upgrade does not require a manual `env:set`. Plugin apps get the same backfill on `flynn-host plugin:update`.

A system app whose new job stays `starting` for more than 30 seconds fails its
deploy, and the update stops. The time in which the host still fetches or unpacks
image layers does not count: a big layer on a busy disk can take longer than that.
Only the 10 minutes of the whole deploy end that wait. The error then says which
job waited for its layers. Run the update again: a layer that is on the host is not
fetched a second time. A host from before this release does not report the wait, so
the 30 seconds count for all of it, as they did.

When the update will pull container images, it first garbage-collects unused volumes (the same keep rules as `flynn-host volume:gc`: running jobs, controller-tracked volumes, and system images) and leftover image cache, then requires at least 5 GiB free on each host. Persistent database volumes the scheduler still tracks are not deleted. After a deploy of the platform Postgres each host has two of them, the one of the new peer and the one of the old peer. Once every new peer has caught up with the primary, Flynn releases the old ones, and they are destroyed ten minutes later. If the controller volume list cannot be loaded (for example the cluster key is missing after discoverd stopped publishing `AUTH_KEY`), volume GC skips deletes rather than removing datasets the scheduler still tracks. If a host is still short of space after that, the update stops before changing binaries so the cluster is not left half-upgraded.

While platform postgres peers are replaced, the update logs a `deployment progress` line every 10 seconds with each peer's replication state. A replica copying from its upstream shows `pg_basebackup 45% (5.1 GB of 11.3 GB)`. Once it streams WAL it shows `streaming WAL, catching up 80%, 12.0 MB behind`, where the percent is measured against the largest lag seen during that wait, until `WAL caught up`. After a host reboot, a replica whose checkpoint is on a timeline that is not a child of the primary's exits immediately and takes a new basebackup instead of retrying that data directory. A replica whose upstream host disappears mid-copy (a node reboot during a rolling `reload`) gives up within about 30 seconds (libpq keepalives and `tcp_user_timeout`), and a copy that reports no progress for 3 minutes is killed; once sirenia names a new upstream, a copy from the old one is canceled immediately and the replica reseeds from the new primary. A running replica that neither streams nor replays WAL for 45 seconds while its upstream answers as online (seen after a remaster, when the replica's local WAL ran past the new primary's timeline switch and postgres retried `waiting for WAL to become available` forever) is marked `standby_stalled` in its status, logs `standby made no replication progress while its upstream was online, re-seeding from upstream`, and takes a new basebackup from that upstream. When that copy fails, the replica runs on with its old data, stays marked until it streams again, and the 45 seconds double with each failed copy, up to 15 minutes, because it restarts for each. A streaming replica, one still replaying local WAL, and one whose upstream is down or restarting are left alone. A new replica does not copy its basebackup from a stalled standby; it waits until that standby has reseeded. The replica's `pg_basebackup` gets the replication password in `PGPASSWORD`, not in its `--dbname` argument, so `ps` on the host does not show it. `pg:status` and the update's progress lines show such a peer as `stalled`. Outside an update (after `flynn-host restart`, a node reboot, or a replica reseed), run `flynn-host pg:status` for the same view, or `flynn-host pg:wait` to watch it until every replica has caught up. With the dashboard plugin installed, Cluster → System apps shows the same peers and percentages in a Platform Postgres card.

### Cross-app releases left by older controllers

Controllers before the CORE-18 fix let a caller with deploy or scale rights on
its own app point that app at any release id (`POST /apps/<app>/deploy` or
`PUT /apps/<app>/formations/<release>`). The app then ran the other app's image
with that app's env, and `GET /apps/<app>/release` returned the env. Current
controllers refuse new cross-app deploys and formations, but keep accepting an
app's current release, so rows made earlier stay until an operator clears them.

`flynn-host cross-app:check` lists them from `GET /cluster/cross-app-releases`
(cluster key or cluster admin). A `formation` row is a formation with at least
one process whose release belongs to another app. A `current_release` row is an
app whose current release belongs to another app. Formations scaled to zero and
deleted apps are not listed. System apps are hidden unless `--all` is passed
and never fail the check. The command exits 1 when a non-system row is found
and prints the commands that clear each row:

```text
# formation: scale the other app's release to zero on this app
flynn -a <app> scale --release <release> web=0
# current_release: deploy one of the app's own releases (flynn -a <app> release)
flynn -a <app> release:rollback -y <own-release-id>
```

Run these as a cluster admin: the tenant can no longer scale another app's
release unless it is the app's current release. If the app has no release of
its own, push a new build with `git push` or `flynn docker:push`. The new release
gets neither the env (but the build stack) nor the process types of the other app,
and the push says so.
Set the env that the app needs with `flynn env:set` afterwards.

`env:set`, `release:update`, `limit:set` and `apps:export` refuse such an app,
because they would copy the other app's env. The add-on commands refuse it before
they change the add-on. An older CLI (also its `docker:push`) and the dashboard
still copy the env, and after that the check does not list the app any more.
Treat the other app's env as exposed to the app's owner and rotate its
credentials. `flynn-host update --recycle-user-apps` skips such an app.

`flynn-host update --all-nodes` runs the same check after system apps are
deployed and prints a `WARNING` line naming how many apps are affected. It
does not fail the update, and it prints nothing against a controller that does
not have the route yet.

### Rollback after a bad upgrade

In-place rollback is the same updater pointed at an **older published GitHub
release** (or a saved tarball). It does not require a full reinstall.

```text
sudo flynn-host rollback --version vYYYYMMDD.N
# equivalent:
sudo flynn-host update --all-nodes --force --version vYYYYMMDD.N
```

`--version` must be a tag that still exists on GitHub Releases (or pass
`--tarball` with that release’s tarball). Rollback always uses `--force`
because the target is not newer than the running host. It defaults to
`--all-nodes` so the cluster does not sit on mixed Flynn versions; pass
`--this-host` to update only the machine you are on.

Take a `flynn-host backup` first when you can. After the platform is on the
older tag, run `sudo flynn-host plugin:update-all` so installed plugins
match that Flynn calver.

**What rollback restores:** `flynn-host` / `flynn-init` / CLI binaries and,
unless you pass `--skip-images`, system-app container images (controller,
router, blobstore, postgres appliance, …).

**What it does not undo:** user app releases and running user containers,
postgres/volume data, blobstore objects, dashboard users, or plugin
databases. User apps stay on the artifacts they already run until the next
deploy or restart (same as a forward cluster update).

Database migrations are not undone either. Controller migration 104 renamed
the columns that hold refresh tokens, authorization codes and browser login
sessions (they now hold hashes, see [Security](security.md)). A controller
from a release older than that migration cannot write them, so after a
rollback past it `flynn login`, the `auth.<domain>` sign-in page and the
dashboard's controller sign-in fail with a server error. The cluster key and
personal access tokens keep working. Upgrade again to restore sign-in.

A controller from before the encryption of the [stored
secrets](security.md#stored-secrets) cannot read an encrypted database, and does not
start. `flynn-host rollback --version` and `update --version` refuse such a version
while the secrets are encrypted. Run `flynn-host secrets:disable` first, and wait
until it says that the secrets are in clear text. With `--tarball` nothing checks
this for you. On a cluster where `flynn-host secrets:status` says `off`
nothing is needed.

Do not roll back past `v20161108.0` in-place; that still needs
backup/restore. Mixed host versions after a partial rollback are repaired by
running rollback again with `--all-nodes`.

## Adding Hosts

Hosts may be added to an existing cluster by running `flynn-host init` with the
discovery token or list of host IPs that was used to start the cluster. Export
the cluster's `FLYNN_HOST_AUTH_KEY` and `DISCOVERD_AUTH_KEY` (from an existing
host's `/etc/flynn/host.json`) before that init, so the new host has its key
before the daemon listens. A new host without a key and without a join token
accepts `POST /host/auth-key` only from itself and does not join, and one with only
one of the two keys does not join either; `flynn-host init` warns about both. See [Security](security.md).
The other hosts send the new host the [secrets key](security.md#the-secrets-key) by themselves, within a minute.
`flynn-host secrets:status` shows which hosts have it. Those
hosts are still this cluster. To run user apps on the added hosts, tag the
install hosts `--role core`, run `flynn-host placement:mode split`, and join
the further hosts with `--role app`. See [Workload placement](#workload-placement).
A `core` tag does not make a discoverd proxy into a Raft voter.

Care should be taken to ensure that the same version of Flynn is installed on
all hosts. The installed version of Flynn can be checked with `flynn-host
version`, and the version to install can be specified by setting the `--version`
CLI flag to the desired version when running the install script.

# Old events

The controller writes an event for each change of an app: `flynn events` and the
dashboard show them. It keeps them for 90 days and then deletes them, once a day, in
small steps with a pause between them, so that deployments go on meanwhile. The first time is ten
minutes after the controller's worker starts, so an update of a cluster with older events
deletes these. To keep them, set another number of days right after the update, or copy them before
(`GET /events` of the controller, or a dump of the database).

```text
$ sudo flynn-host event-retention
$ sudo flynn-host event-retention 365
$ sudo flynn-host event-retention 0
```

`0` keeps all. These events stay for longer: the last one of each deployment, because it has the
status of the deployment, and all of a deployment or a job that is not finished. A client
that reads on from an old event ID gets what is left after it. The audit log is not part of this.

# Replacing Hosts

If a member of the cluster that is participating in the consensus set becomes
permanently unavailable, it must be replaced in order to restore fault
tolerance. If you have already added additional hosts to your cluster beyond the
members of the consensus set, you can promote one of these peers to the
consensus set. Otherwise you will first need to start a new host and join it to
the cluster as described in the Adding Hosts section. You can check the Raft
consensus status of your cluster hosts by running `flynn-host list`. If the host
is a member its status will be displayed as `peer`. If not, it will be listed as
`proxy`.

The first step is to demote the old peer from the consensus set. If the peer is
already unavailable, use the `--force` flag. If you are preemptively replacing
a peer that is currently working, the force flag should not be used.

To demote the peer, run `flynn-host demote --force $PEER_IP`.

Once the old peer is removed you can add the new peer to the consensus set with
`flynn-host promote $PEER_IP`. This may take a short time as the new peer
replicates data from the Raft leader before starting to service operations.

When the process is complete a `discoverd` deployment should be run to update
the `DISCOVERD_PEERS` environment variable. You can retrieve the current value
with `flynn -a discoverd env:get DISCOVERD_PEERS`. Replace the address of the
old peer with the new one and update the value with `flynn -a discoverd env:set
DISCOVERD_PEERS=$PEER_IPS`

At this point the host has been replaced successfully and the cluster will
regain full fault tolerance.

## Controller request limits

Each controller `web` process limits authenticated API requests. The
default is 600 per minute for one account and 100,000 per minute for the
cluster install key. The install-key budget is shared by the router, the
scheduler, gitreceive, and plugin jobs. It is sized so those processes
can reconnect after a controller restart on a cluster of a few hundred
hosts. A user over their budget receives HTTP 429 and does not consume
the install-key budget.

The limit is per process. `flynn -a controller scale web=3` triples it.
Hosted and self-hosted clusters use the same defaults. To raise the
install-key budget for a larger route table, set the env and deploy the
controller:

    flynn -a controller env:set CONTROLLER_RATE_LIMIT_CLUSTER=200000

`CONTROLLER_RATE_LIMIT_USER` and `CONTROLLER_RATE_LIMIT_WINDOW` (a Go
duration, default `1m`) work the same way. An empty or non-positive
value keeps the default. There is no off switch.

`GET /ping` and a cluster-key `GET /.well-known/status` stay unlimited,
so the status app does not go unhealthy when the install-key budget is
spent.

Failed password sign-ins have a separate throttle (see
[Security](security.md#sign-in-attempts-and-password-changes)). If many
users sign in from behind one NAT, raise the per-address burst:

    flynn -a controller env:set CONTROLLER_LOGIN_IP_BURST=200

Postgres ends the session of a controller transaction that does nothing for 5
minutes (`idle_in_transaction_session_timeout`), so one that was forgotten does not
keep its connection and its locks. A statement that runs longer is not affected.

## Controller Keys

The Flynn CLI requires a controller authentication key to interact with
a cluster. The key is generated at cluster creation time, but it can be changed
and new keys can be added. Keys are stored in the environment variable
`AUTH_KEY`, a comma-separated list of authentication keys.

    # Generate a new random key
    NEW_KEY=$(openssl rand -hex 16)

    # Add the new key alongside the existing key
    flynn -a controller env:set -t web AUTH_KEY=$NEW_KEY,$(flynn -a controller env:get AUTH_KEY)

To rotate an authentication key:

    # Generate a new random key
    NEW_KEY=$(openssl rand -hex 16)

    # Add both the old and new keys to just the web process type
    flynn -a controller env:set -t web AUTH_KEY=$NEW_KEY,$(flynn -a controller env:get AUTH_KEY)

    # Update internal apps to use the new key
    flynn -a gitreceive env:set CONTROLLER_KEY=$NEW_KEY
    flynn -a tarreceive env:set CONTROLLER_KEY=$NEW_KEY AUTH_KEY=$NEW_KEY
    flynn -a blobstore env:set AUTH_KEY=$NEW_KEY
    flynn -a taffy env:set CONTROLLER_KEY=$NEW_KEY
    flynn -a redis env:set CONTROLLER_KEY=$NEW_KEY
    flynn -a mariadb env:set CONTROLLER_KEY=$NEW_KEY
    flynn -a mongodb env:set CONTROLLER_KEY=$NEW_KEY
    flynn -a kafka env:set CONTROLLER_KEY=$NEW_KEY
    flynn -a clickhouse env:set CONTROLLER_KEY=$NEW_KEY

    # Set the global key to be the new key
    flynn -a controller env:set AUTH_KEY=$NEW_KEY

    # Unset the web process-specific key
    flynn -a controller env:unset -t web AUTH_KEY
