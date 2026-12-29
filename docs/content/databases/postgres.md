---
title: PostgreSQL
layout: docs
---

# PostgreSQL

Flynn has two different Postgres roles. They are not interchangeable.

The **platform appliance** (`appliance/postgresql`, system app `postgres`) is
the database bootstrap starts for the controller and other system apps
(blobstore). It stays in Flynn, uses sirenia, and is not a catalog plugin.
`flynn addons:create postgres` does not create a role or database on it, and
tenant apps never receive its superuser password.

**Tenant Postgres** is the `flynn-plugin-postgres` plugin. Install it with
`flynn-host plugin:install postgres`. It registers provider `postgres` at
`postgres-plugin.discoverd`. `flynn addons:create postgres` provisions on that
plugin. It does not create a role on the platform appliance, and it does not
dial `postgres-api.discoverd`.

The platform image is PostgreSQL 16 in a highly-available configuration. It
automatically fails over to a synchronous replica with no loss of data if the
primary server goes down. A rolling update starts each replacement replica and
waits for it to catch up before stopping the peer it replaces, so the
three-peer set stays intact during the new job's base backup. Writes still
pause briefly when the old sync is promoted off, the same window a sync
failure already causes. A single-host (`SINGLETON`) cluster runs one peer;
when a third host joins, the scheduler promotes the appliance to a three-peer
replica set automatically.

The image includes **PostGIS 3**, **pgRouting**, and **TimescaleDB 2** in
addition to `postgresql-contrib`.

Roles the platform appliance creates for system apps cannot `CREATE EXTENSION`
except as the appliance superuser. `CONNECT` stays revoked from `PUBLIC`.
Those roles are not tenant databases and do not get a `CONNECTION LIMIT`:
each controller process already caps itself with a small pgx pool, and an
HA cluster runs several of those processes. Tenant Postgres still applies
`CONNECTION LIMIT` on the plugin appliance.

## Size

`flynn addons:create postgres --runtime <name>` takes CPU, memory, and disk from a
database runtime (`flynn addons:types`; default `small`). After
`flynn-host db-runtime:allow-custom`, `--cpu`, `--memory`, and `--disk`
override the runtime's values one at a time (the runtime is then `custom`).
The CPU and memory are the instance job's limits; `shared_buffers` is 25% of the memory limit and `effective_cache_size` 75%. Memory below
128 MB is refused. Check it with `SHOW shared_buffers;`. See
[database runtimes](../databases.html.md) for the rules.

## Usage

### Adding a database to an app

The platform appliance is already running after install. It is only for
system apps. To give an app its own database, install the postgres plugin
and then run:

```text
flynn addons:create postgres
flynn addons:create postgres --as ANALYTICS
```

That command does not provision a database on the platform appliance. It
creates a new Flynn app with one volume and exactly one Postgres node. Two
resources do not share an app, volume, superuser, or any credential that can
read the other instance. Sirenia is not started. The command returns after the instance is scheduled.
The new volume still runs `initdb` and registers in discoverd in the
background (up to five minutes). Check later with `flynn pg:wait` or the
dashboard overview, which live-updates while it starts.

`--as ANALYTICS` sets `ANALYTICS_URL`. A new provision also sets
`DATABASE_URL` when the app does not already have it. Every provision and
attach sets `FLYNN_POSTGRESQL_<COLOR>_URL` unless `--as` names the attachment.
`--as AMBER` sets `FLYNN_POSTGRESQL_AMBER_URL`. Attaching an existing resource
does not set `DATABASE_URL`. The first logical database on
a new instance is a random alphanumeric name. `flynn addons:attach` /
`flynn addons:detach` add and
remove that variable. The same resource can attach to several apps under
different names. `flynn env:set` or `env:unset` of a key the attachment
injects (such as its `*_URL`) is rejected while it is
attached.

Inside one instance you can add databases and users. Those users exist only
in that instance.

### Follow, wait, promote

You can only follow a resource of the same app. Another tenant's resource is
refused as not found.

There is no in-place resize or upgrade. Create a follower, wait until it is
caught up, then promote:

```text
flynn pg:follow <primary> --runtime <name>
flynn pg:wait <follower>
flynn pg:promote <follower>
```

`flynn pg:wait` prints live copy progress (basebackup percent, then WAL catch-up)
until lag is zero. The dashboard Follow and Upgrade pages poll the same progress.

A follower is a separate resource, not an extra node. It is read-only.
Each follower has its own read-only login, different from the leader's. Apps
attached to a follower get only that login; it can read but not write, on the
follower and on the leader (replication copies roles, so it is created on the
leader). The follower's resource env never contains the leader's credentials.
After an auto-failover promote the leader's apps keep their URL, which the
promoted host now answers, with the leader's login (replication copies it).
Apps attached to the follower keep the read-only login after a failover or
unfollow; attach the resource again for a writable URL. An unfollowed copy has
its own password: its login does not open the leader. A follower created before per-follower logins used the leader's
login, and the releases of its apps may still carry
`FLYNN_POSTGRES_PRIMARY_URL`; `flynn pg:maintenance` (or plugin start with
`MAINTENANCE_AUTO=true`) gives it its own read-only login, moves its apps
onto it, removes that key from their releases when it points at the leader,
and deploys them. Nothing in Flynn reads the key from an app; use the
leader's own attachment (`DATABASE_URL`) to write. It cannot follow another follower. Its own `--as` does not replace the leader
URL until promote.

`flynn pg:promote [--force] <follower>` (and the dashboard Promote button) is
a switchover: the follower becomes the primary, the leader's apps follow it,
and the old primary is retired. It restarts the follower's job as a primary;
rewriting its release alone would leave the running process a read-only
standby. It first reads the primary's
WAL position and waits up to 20 seconds for the follower to replay it. A
follower that is behind or not streaming is refused and nothing changes, so
run `flynn pg:wait <follower>` first. If the primary cannot be read, the
promote is refused unless you pass `--force`, which skips that proof: writes
the follower has not received are lost. The current primary is then stopped. It
records the WAL position of its clean shutdown, and the follower must replay
past it, so no acknowledged write is lost. A primary that was killed instead is
started again, and the promote fails. After that proof the old primary is
marked deposed (it never starts writable again). An auto-failover follower
keeps `leader.<original>.discoverd`. The restarted job must accept a write (a
temp table, never a tenant table) within 5 minutes, and clients can find it
only after that; otherwise the follower goes back to its previous role and the
stopped primary is started again. Only a verified promote changes the roles
the plugin reports. For a plain follower the plugin then rewrites the old
primary's attachments (`DATABASE_URL` and the rest) to the promoted host with
the leader's login, moves the promoted resource's own attachments onto that
writable login, deploys each app and waits for it; the result's `Rewritten`
lists them and the CLI prints the apps and keys. Apps cannot write between
the stop and their deploy. If a step fails after the new primary takes writes,
the promote says what is left; run it again to finish. That also ends a promote
whose plugin process died. The old primary stays stopped with its data, and goes
[7 days later](#the-old-primary) when the new one has all of it. Before that,
destroying its resource, or the promoted instance, deletes it. While an app would
lose the database with it, because it has only that add-on or still uses the name of
the old primary, the destroy is refused: run the commands of the answer first. The promoted
instance stays until both resources that need it are destroyed: its own, and the
one of the old primary. Until then both have the promoted instance's name.
The add-on commands refuse that name and print both IDs, with the variables of
each; pass the ID. Destroying one of the two leaves the app's env as it is; the
second takes every `*_URL` that points at the instance.
With the instance go the primaries that were retired when it was
promoted, and the old instances that upgrades put aside. Running the promote
again afterwards changes nothing.

One upgrade, promote, failover or unfollow runs per database at a time; a second
one is refused. If the plugin process that runs it dies, the other one goes back
to the old primary, or finishes when the new one was already open to clients. It
can start when the lock of the dead process has expired (10 seconds). Automatic
failover leaves the database alone until it is done. When the new primary serves
and something after that keeps failing for 2 minutes, for example the deploy of
an app, the dashboard event **Switch not finished** names the reason and the
command that does the rest.
When an error says that the plugin finishes or undoes the switch as soon as it
can, wait for `settled an unfinished switch` in the plugin log. Do not delete or
scale the apps by hand in the meantime.

`flynn pg:unfollow <follower>` restarts the follower as a standalone writable
copy, checks that it accepts a write, and only then reports it standalone; if
the check fails it stays a follower. The old leader is not touched. The
dashboard Followers tab can also remove a follower while it is still
replicating. Remove needs Admin on the app that owns the follower and the name
of the follower typed to confirm, as a destroy does. It stops replication and
deletes the replica.

`flynn-host postgres:availability` is `manual` or `system` for the whole
cluster. Hosted and self-hosted use the same values. `manual` is the
self-hosted default and creates no platform replica. `system` is the default
only for a cluster that was already hosted when the controller migrated, and
for a fresh `flynn-host plugin:install hosted` that has no Postgres resources
yet. A cluster admin sets it with that command or on Cluster → Settings.
Changing it does not deploy the plugin or restart user apps.

After a system failover, user followers stay read-only and are repointed at
`leader.<original>.discoverd`, which the new primary keeps claiming on later
failovers.

`system` keeps one platform replica per primary when another host can take
the volume's memory, disk, process cap, and persistent-singleton cap. That
replica is not an add-on and does not count against the resource quota. The
customer cannot delete, unfollow, or promote it. Deleting the database
deletes it. The page shows protected only while that replica is streaming
and at most 16 MiB behind. A replica or follower that has no connection to its
running primary for 10 minutes gets a new copy of the data. When the new one is cut off too,
the next copy waits longer, up to 6 hours. A follower that has changes which its primary lost
stays, for example when the primary came back with an older volume. A restart of that
follower can destroy the changes. The plugin does not restart it, but a reboot of its host
does. So dump it first: `flynn pg:dump <follower>`. To use its data, then run
`flynn pg:promote --force <follower>`, which restarts it, and compare it with the dump. When that
promote fails, the follower stays stopped and keeps its data: run the command again. To give
them up, remove the follower and add a new one. `flynn pg:unfollow` refuses such a follower.
For the platform replica a cluster admin does this; the plugin's README has the commands. After
a failover, a follower that had more than the promoted one gets a new copy after 10 minutes:
what only it had is lost. One that did not answer at the failover gets one too, because it can
have had more. Until then no failover goes to it, and `flynn pg:unfollow` refuses it. A one-host
cluster stays unprotected. The watch
runs on one plugin process, fences the running primary before promotion, and
creates at most one new platform replica every five seconds.

`DATABASE_URL` keeps `leader.<original>.discoverd`. The promoted process
registers that name. Running apps are not restarted. Replication is
asynchronous by default, so a failover can drop commits the primary already
acknowledged. Scheduled backups remain the copy you restore. When a database must
not lose any of them, turn on [synchronous replication](#synchronous-replication).

`flynn addons:create postgres --follow <primary> --auto-failover` (or
`flynn pg:follow --auto-failover`) is the manual-mode failover follower. It
is a real add-on. If another host can take the volume, it is placed there.
If not, it starts on the primary's host and the page says so. When
availability is `manual` and the primary job has been gone for about 30
seconds, Flynn promotes that follower and leaves `DATABASE_URL` on the
original discoverd name. The follower must have replayed the position of the
primary's clean shutdown, if it recorded one. Otherwise it must have replayed the
position the primary had when a plugin process last read it, no more than
30 seconds before the primary stopped (both processes read it every 5 seconds, and
store it, so a failover also works after the plugin itself restarted). What the
primary acknowledged after that position can be lost: normally the last seconds, at
most the last 30. When the network of the host fails first and the host is lost later,
apps on that host can still write for about 20 seconds, until the primary stops itself.
On an instance that had no `pg:maintenance` since this was added, it can be up to about 4
minutes. With neither position, or with a follower that is behind,
nothing changes and the plugin logs why once;
`flynn pg:promote --force` is the way out.

When a host loses its power, Flynn lists its jobs as down after 15 to 131 seconds. It
also lists a new job of the primary, `pending` or `blocked`, which waits for that host.
The failover ends that one.
The failover follows about 30 seconds later, and not before the follower has noticed
that its connection is dead (up to 60 seconds after the power failure). When only
`flynn-host` does not answer, the primary can still run. As long as the plugin or the
follower reaches it, nothing is promoted, and `pg:promote`, also with `--force`, and
`pg:upgrade` are refused with `still runs`: repair `flynn-host`, or switch that host
off.

A host that is cut off from the others looks the same as one without power. A primary
that has a follower stops itself there: after 20 seconds in which neither the cluster's
service discovery nor its followers answer, it ends all sessions and takes no more
writes. It starts again by itself when the host is back and nothing was promoted.
Otherwise it stays stopped and keeps its data. The failover waits for this, so it takes about
half a minute longer for a lost host.

**A cut can lose acknowledged writes.** What apps on that host write in those up to 22 seconds was
acknowledged to them, but it is only on the old primary. Flynn cannot know of it. It promotes the
follower without it, and does not copy it later. The volume of the old primary keeps it. When
the network is back before anything was promoted, nothing is lost. With
[synchronous replication](#synchronous-replication) no such write is lost.
After such a failover, `flynn pg:info` says in the line `failover` since when writes can be
missing, and which volume has them.

A connection that an app had open to the lost host ends about two minutes after the host is lost, with
an error. Connect again then: until the failover is done that fails too. The connections of jobs that
started before Flynn did this can hang for up to 15 minutes.

The failover needs a primary that knows its follower. One that was cut off within seconds after the
follower was made may not know it, and goes on. Flynn then promotes nothing, and says so in the log
and in `cut_off`. When you are sure that the host is off, use `flynn pg:promote --force`. A primary without a follower goes on. `flynn pg:info` says it in the line `cut_off`.
An instance made before this was added gets it with `flynn pg:maintenance`.

A primary that took connections and answered no question for the last 30 seconds before its
host was lost, for example because it was overloaded, is not failed over by itself: it can
have taken writes that nobody knows of. Promote by hand with `flynn pg:promote --force`.

A primary that starts and ends again and again has a job for most of the time, so it
does not count as down. Flynn promotes its follower when all of this is true:

- the scheduler has restarted the primary at least three times in a row, and its job
  waits for the next start;
- no plugin process has got a position from it for two minutes;
- nobody deploys, upgrades or restarts it;
- the follower has the last position that a plugin process read, no more than 30
  seconds before the end of that run.

What can be lost is what the primary acknowledged after that position, and in later
runs that were too short for a read. This happens at most once an hour for a database.
A new primary that crashes too likely has the same cause, for example a setting or a
full disk, so look at `flynn -a <name> log`. The line `crash_loop` of `flynn pg:info`
shows how often the instance was restarted, and until when there is no other failover.

A primary that gives its position in each of its short runs is replaced later: the pause
before its next start grows with each restart, and after about ten of them it is longer
than the two minutes. With runs of one minute that takes about 15 minutes.

Flynn does not promote for one that took writes in a later run but had no connection left
for the plugin, or for one whose job stays up and does not answer. `flynn pg:promote --force` is the way out.

The promote is the same verified
sequence as `pg:promote`: the old primary is stopped and stamped `deposed` (it
refuses to start writable)
before the follower is restarted as the primary. A failure before that restart
puts both back. A follower that has started as the primary stays the primary,
because the old one is gone. The old primary stays stopped with its data, which
can include writes that the follower never got. The new primary serves both
names, so you can destroy its own add-on and the URLs of the old one keep working.
The add-on of the old primary stays while an app uses its name. The old data goes with the old primary's add-on or with the new primary,
whichever you destroy first, and else as [below](#the-old-primary). A replacement replica is
then created for the tenant that owns the resource, on another host when one
fits. Destroying that replacement turns auto-failover off for the primary,
so no other one is created. When availability is `system`, add follower still
works and those followers stay read-only. The watch does not promote them.
The add-follower form does not offer automatic failover while `system` is on.

An app that uses the add-on of an auto-failover follower has the name of that follower
in its URL. When the follower was promoted and a later failover replaces it, Flynn moves
these apps to the name that the new primary serves and deploys them, within about a
minute. `flynn pg:promote <primary>` does it at once. The apps keep their login, so an
app that could only read still can only read.

Followers always stream on the same engine version. `flynn pg:upgrade` copies
the primary, stops it, promotes the copy under the same name when it has every
write, then recreates followers. It is refused, and nothing is changed, when the
primary came back with an empty or older volume and a follower can have the only copy
of the data, and while the primary or a follower cannot be read. To use the data of
the follower, run `flynn pg:dump <follower>` and then `flynn pg:promote --force <follower>`.
If the switch fails, the old
primary serves again; the copy is deleted only after that. A copy that does not start is
deleted too, if the primary still has the data that it had when the copy began. When Flynn
cannot tell, the copy stays, and the answer names it. It is no add-on, so only a cluster
admin can remove it, with `flynn -a <copy> apps:destroy`. After the switch the old primary
stays stopped as `<name>-retired1` for 7 days and is then deleted, but only while the
new primary accepts writes and has the same data; destroying the resource deletes it too. A
replacement follower takes the old follower's name and is scaled back up to its
original process count; a failed switch restores both apps. An old follower that
you unfollow or destroy while its replacement still copies is not replaced. If
you promote it, the upgrade ends with an error, and `flynn pg:upgrade` of that
instance is the next step. **Upgrade** on the Followers page of the dashboard does the
same. The page shows the running upgrade, and why the last one failed. When it does not
have the reason, the log of the instance does. A
follower may use a different `--runtime` name; without one it gets the runtime of
its primary, and the CPU and memory that its primary has at that time, also when
`flynn -a <instance> limit:set` changed them. The same goes for the copy of an
upgrade and for the replacement after a failover.
A follower that is made again, because it broke or by an upgrade, keeps its CPU,
memory and disk when one of them differs from what its primary had until then.
Else it gets what its primary has now. The disk is never smaller than the
primary's. After a `limit:set` on the primary alone the follower differs, and
keeps what it has: run `limit:set` on the follower too when both are to have the
same.

`flynn pg:info` shows the role, who follows whom, auto-failover, replica
pending, host, and lag. `flynn pg:create`
creates a logical database on this instance. `flynn pg:psql` opens a console
for this instance's URL only. Those commands come from the postgres plugin.
They are not built into the `flynn` CLI.

#### The old primary

A promote and a failover leave the old primary stopped, with its volume. The volume needs
as much disk as before.

**When it goes.** The plugin removes the app and the volume 7 days after the switch, when
the switch showed that the new primary had every write of the old one. That is so:

- after `flynn pg:promote` without `--force`;
- after a failover from a primary that had shut down, for example because its host was drained.

At that time nothing may name the old primary: no follower, no older primary, no add-on, and
none of your apps in a variable. It must not have run since. The new primary must answer, and its
own history must begin where the old one ended. Every doubt keeps the old one.

The rows of unlogged tables were never replicated. They are only on the old volume, and the plugin
cannot see them. Copy them before the 7 days are over.

**When it stays.** After every other switch it stays until you remove it, because its volume can
have writes that nobody else has. That is so:

- after a failover from a primary that was killed, or lost with its host, also with
  [synchronous replication](#synchronous-replication);
- while a copy is there that an upgrade put aside for the old primary (`<old primary>-retired1`): both
  stay. A cluster admin removes the copy with `flynn -a <old primary>-retired1 apps:destroy`, and the
  old primary then goes by itself;
- after `pg:promote --force`;
- after a switch by a version of the plugin from before this, or from a primary that had no
  `flynn pg:maintenance` since: it does not say which data it had.

`flynn pg:info` has a line `old_primary` for each one. It says after which time the old primary is
removed, or why it stays. It can say `stays` before the 7 days are over.

To keep one that would go, take the variable with the record away. To remove one now, mark it:

```bash
$ flynn -a <old primary> env:unset FLYNN_POSTGRES_DEPOSED     # it stays until you remove it
$ flynn -a <old primary> meta:set flynn-postgres-deleting=now # it goes within about a minute
```

**The mark deletes the volume, also when it has writes that the new primary lacks. They are gone
then.** After a failover the line `failover` of `flynn pg:info` says which volume keeps them.

The 7 days are counted with the clocks of the hosts. Keep them in step (NTP): a clock that is a
day ahead takes a day away.

### Synchronous replication

```text
flynn pg:sync <resource> on
flynn pg:sync <resource> off
flynn pg:sync <resource>
```

This is an option of one database, and it is off by default. With `on` the primary says OK to a
commit only when the follower that a failover promotes has it on its disk. A failover then loses no
write that an app got an OK for, also when the network of a host was cut. The third form shows the
state, and `flynn pg:info` shows it in the line `synchronous`.

Think of these things before you turn it on:

- Each commit takes at least one round trip to the other host, and a write to its disk.
- **Writes pause while that follower is down or cut off**, and for each restart of it. They go on by
  themselves when it is back. `flynn pg:info` says since when writes wait, and why.
- Reads go on, as long as the app has free connections: a write that waits keeps its own. A read of a
  table that a waiting statement has locked waits too, for example after an `ALTER TABLE`. A
  `VACUUM FULL` of the whole database that waits can stop every new connection to it.
- `flynn pg:upgrade` also pauses writes, for its switch and when the new copy of the follower takes the
  place of the old one.
- **When you destroy that follower, writes wait until there is another one.** Turn the option off
  first.
- **After a failover or a promote, writes wait until the new primary has a follower with a whole
  copy.** With availability `system` Flynn makes that follower by itself. With `manual`, run
  `flynn pg:follow <resource> --auto-failover`. The copy of a big database takes long: 100 GB at
  100 MB per second are about 17 minutes.
- `flynn pg:sync <resource> off` ends a wait at once, also when the follower is gone. The writes that
  waited get their OK.

It needs a follower that a failover promotes: one made with `--auto-failover`, or the platform replica
with availability `system`. That one must run on another host and have caught up. Otherwise the
command says what is missing, and the option stays off. After an update of the plugin run
`flynn pg:maintenance` first. The option stays through restarts, `flynn pg:maintenance`,
`flynn pg:upgrade`, promotes and failovers. Turn it off before you go back to an older version of the
plugin, which does not know it. `flynn pg:promote` refuses a follower on an older image while the option
is on. Run `flynn pg:maintenance` first, or use `--force`: the option is off then.

A failover goes only to the follower that is known to have every confirmed write, and all that the
primary was last seen with. Writes that waited are a part of that. So when a primary is lost while
writes wait, it can be that nothing is promoted by itself. `flynn pg:promote --force <follower>` still
works then, and says what can be missing.

**A statement that is cancelled while it waits is not undone.** Postgres says OK then, with the warning
`canceling wait for synchronous replication due to user request`: the row is on the primary, and maybe
not on the follower. This comes from Ctrl-C in `psql`, and from drivers that cancel a query at their own
timeout. An app that must be sure treats this warning as "not known". `statement_timeout` does not end
the wait. When the connection breaks during the wait, the client gets an error, and the row can be
there later all the same. A session that sets `synchronous_commit` to `local` or `off` does not wait,
and a failover can lose its writes.

While writes wait, creating a database, creating or dropping a user, and a restore are refused. Backups
do not wait. `flynn apps:import` waits when the database that it loads has the option on. A new one has
not.

### Connecting to the database

A provisioned plugin database adds environment variables to the app
release: `FLYNN_POSTGRESQL_<COLOR>_URL` unless `--as <NAME>` names the
attachment (`<NAME>_URL`, or `FLYNN_POSTGRESQL_<COLOR>_URL` when `--as` is a
color short name such as `AMBER`). A new provision also sets `DATABASE_URL`
when the app does not already have it. Attaching an existing resource does
not set `DATABASE_URL`. That
URL is a role on this instance, not the platform appliance superuser. New
URLs use `sslmode=require`. The platform appliance enables
`ssl=on` with a cluster-generated server certificate (SANs include
`postgres.discoverd`, `leader.postgres.discoverd`, and
`postgres.<cluster-domain>`). `pg_hba` still uses `host` (not `hostssl`), so
in-cluster clients that pass `sslmode=disable` keep working.

Each isolated instance has its own CA and a server certificate for
`leader.<instance>.discoverd`. The plugin's own connections (dashboard, dump
and restore, metrics, backups, failover checks) use `sslmode=verify-full`
against that CA. Instances created before the CA existed keep
`sslmode=require` until `pg:maintenance` replaces them.

An isolated instance refuses every client that connects without TLS, from an app and
through an exposed route. The client gets `no pg_hba.conf entry for host … no encryption`.
An instance from before this rule starts with it at its next `pg:maintenance` or `pg:upgrade`,
or when a follower that has the rule is promoted. Before that, `flynn pg:info` says `tls not
required until pg:maintenance` and names the clients that are connected without TLS now.
URLs from Flynn have `sslmode=require` and need no change. Change a URL with
`sslmode=disable`, and a driver that uses no TLS unless you ask for it, such as `pg` for
Node.js. The plugin's README says how.

App `DATABASE_URL` connections use TCP 5432. The platform appliance admin HTTP
API on :5433 (`/status`, `/stop`) requires the cluster controller key; `GET
/.well-known/status` stays open for health checks. User jobs cannot open :5433.

### External access

`flynn addons:expose postgres` exports **this app's tenant instance** (the
plugin resource), not the platform appliance. It creates a leader TCP route
on the lowest free port in 10000–29999 and the host firewall opens that one
port on every host:

```text
flynn addons:expose postgres
# default hostname <service>.<cluster-domain>, tls_mode=passthrough
# The cluster firewall will open TCP 10000.
```

Passthrough is the only mode for Postgres: clients send an SSLRequest in plaintext
before TLS, so router TLS terminate breaks `libpq`, and the server refuses the plaintext
connection of the router. Point DNS (or the cluster wildcard) at the hosts and connect with
`sslmode=require`. The server refuses a client that uses `sslmode=disable`. An instance that
`flynn pg:info` shows with `tls not required until pg:maintenance` does not refuse it yet; such
a connection sends its queries and rows over the public network in clear.

The platform appliance is a different discoverd service (`postgres`). Export
that only from a host if you need operator access; tenant apps should not
receive its superuser URL.

```text
flynn route:add tcp --service postgres --leader --domain postgres.example.com --tls-mode passthrough
```

The host daemon opens that port. Do not open 10000–29999 as a range. Remove a
tenant export with `flynn addons:unexpose postgres`. The daemon closes the
port. Run `sudo flynn-host firewall:unexpose PORT` only if you pinned it.
Treat the exported port as public;
prefer a VPN when you can. See
[Production — Firewalling](../production.html.md#firewalling).

### Connecting to a console

To connect to a `psql` console for **your app's** database, install the postgres
plugin and run `flynn pg:psql`. That command is the plugin, not a built-in
`flynn` command. It runs in a container on the cluster and uses the same
controller credential as other `flynn` commands. The CLI passes your
`DATABASE_URL` to `psql` without its password and puts the password in
`PGPASSWORD`, so neither the job's process list nor the app log's "started
with command" line shows it (flynn-host also masks URL and `password=`
values in that line).

The platform database (controller, blobstore, and the built-in appliance) is
not that console. On a cluster host, run `flynn-host pg:psql`, `flynn-host
pg:dump`, or `flynn-host pg:restore`. See
[Production — Internal Databases](../production.html.md#internal-databases).

### Dumping and restoring

`flynn pg:dump` writes one custom-format `pg_dump` per logical database on
this app's primary into object storage and prints the timestamp.
`flynn pg:backups` lists those timestamps. `flynn pg:restore` restores the
newest, and `flynn pg:restore <timestamp>` restores a listed timestamp into
the same database names. When the app has more than one Postgres resource,
pass the instance name: `flynn pg:dump postgresql-mist-20145`,
`flynn pg:backups postgresql-mist-20145`, and
`flynn pg:restore postgresql-mist-20145 20261111T160405Z`. The instance name
is enough on its own. A follower is refused, except that `flynn pg:dump` accepts one
that has changes which its primary lost. The job cannot run on the database app, so that command
uses the user app that owns the database. Pass `-a` only to choose among
several attached user apps. `-f`, `--file`,
and `-q` are rejected. There is no dump file to download. The dashboard
Backup page is the same operation: it shows where backups are stored, a
warning when the last success is missing or older than 25 hours, **Back up
now**, a table of timestamps, and **Restore selected**. That page does not
show cluster-host commands.

Each database is restored in one transaction. If the restore of a database
fails, that database stays as it was. Queries on its tables wait until the
restore commits. The data volume needs room for the old and the new data at
once; a restore stops before the volume is full. Run `flynn pg:maintenance`
once after the plugin update that adds this: an instance on an older image is
restored statement by statement, and an error leaves its database half
restored.

The schedule runs on the `postgres-backup` discoverd leader, once a day per
primary, with the first dump due immediately. A postgres blobstore is refused
in both hosted and self-hosted mode. An app user sees that backups are
unavailable until an administrator configures object storage. Operators point
the blobstore at S3, MinIO, GCS, or Azure with
`flynn-host blobstore:set --migrate --delete` before dumping.

`flynn-host pg:dump` / `flynn-host pg:restore` dump the **platform** appliance
(controller, blobstore, plugin metadata on `platform-postgres`). They do not
dump a tenant instance. Cluster `flynn-host backup` uses `pg_dumpall` on that
same appliance; tenant instance volumes are not in the tarball, and tenant
dumps under `backups/` are not applied by cluster restore.

To copy a tenant database with tools on your laptop, connect with the
injected `DATABASE_URL` (or `flynn pg:psql`) and run `pg_dump` /
`pg_restore` yourself:

```text
$ pg_dump --format=custom --no-acl --no-owner "$DATABASE_URL" > mydb.dump
$ pg_restore --clean --no-acl --no-owner -d mydb mydb.dump
```

### Extensions

The Flynn Postgres appliance ships `postgresql-contrib-16` plus PostGIS,
pgRouting, and TimescaleDB. Enable an extension with `CREATE EXTENSION`:

```text
$ flynn pg:psql
psql (16)
Type "help" for help.

bbabc090024fcdd118b04c50a0fb0d8c=> CREATE EXTENSION hstore;
CREATE EXTENSION
bbabc090024fcdd118b04c50a0fb0d8c=> CREATE EXTENSION timescaledb;
CREATE EXTENSION
```

Notable packaged extensions:

|        Name          |                             Description                             |
|----------------------|---------------------------------------------------------------------|
| btree\_gin           | support for indexing common datatypes in GIN                        |
| btree\_gist          | support for indexing common datatypes in GiST                       |
| citext               | data type for case-insensitive character strings                    |
| cube                 | data type for multidimensional cubes                                |
| dblink               | connect to other PostgreSQL databases from within a database        |
| dict\_int            | text search dictionary template for integers                        |
| earthdistance        | calculate great-circle distances on the surface of the Earth        |
| fuzzystrmatch        | determine similarities and distance between strings                 |
| hstore               | data type for storing sets of (key, value) pairs                    |
| intarray             | functions, operators, and index support for 1-D arrays of integers  |
| isn                  | data types for international product numbering standards            |
| ltree                | data type for hierarchical tree-like structures                     |
| pg\_prewarm          | prewarm relation data                                               |
| pg\_stat\_statements | track execution statistics of all SQL statements executed           |
| pg\_trgm             | text similarity measurement and index searching based on trigrams   |
| pgcrypto             | cryptographic functions                                             |
| pgrouting            | pgRouting Extension                                                 |
| pgrowlocks           | show row-level locking information                                  |
| pgstattuple          | show tuple-level statistics                                         |
| plpgsql              | PL/pgSQL procedural language                                        |
| postgis              | PostGIS geometry, geography, and raster spatial types and functions |
| postgis\_topology    | PostGIS topology spatial types and functions                        |
| postgres\_fdw        | foreign-data wrapper for remote PostgreSQL servers                  |
| tablefunc            | functions that manipulate whole tables, including crosstab          |
| timescaledb          | time-series hypertables and compression (TimescaleDB 2)             |
| unaccent             | text search dictionary that removes accents                         |
| uuid-ossp            | generate universally unique identifiers (UUIDs)                     |

`postgresql-contrib` also provides the usual additional contrib modules. List
them with `\dx` in `psql`. PLV8 is not installed.

Additionally, the following full text search dictionaries are installed:

|      Name        |                        Description                        |
|------------------|-----------------------------------------------------------|
| danish\_stem     | snowball stemmer for danish language                      |
| dutch\_stem      | snowball stemmer for dutch language                       |
| english\_stem    | snowball stemmer for english language                     |
| finnish\_stem    | snowball stemmer for finnish language                     |
| french\_stem     | snowball stemmer for french language                      |
| german\_stem     | snowball stemmer for german language                      |
| hungarian\_stem  | snowball stemmer for hungarian language                   |
| italian\_stem    | snowball stemmer for italian language                     |
| norwegian\_stem  | snowball stemmer for norwegian language                   |
| portuguese\_stem | snowball stemmer for portuguese language                  |
| romanian\_stem   | snowball stemmer for romanian language                    |
| russian\_stem    | snowball stemmer for russian language                     |
| simple           | simple dictionary: just lower case and check for stopword |
| spanish\_stem    | snowball stemmer for spanish language                     |
| swedish\_stem    | snowball stemmer for swedish language                     |
| turkish\_stem    | snowball stemmer for turkish language                     |

### Maintenance

`flynn pg:maintenance [--all] [<instances>]` moves the resources attached to
the current app onto the plugin's current image and engine. With one attached
resource the name is optional; otherwise pass a name, a comma-separated list,
or `--all`. A resource that is already current is reported as
`already current` and left running. `flynn-host pg:maintenance
<name>|<list>|--all` does the same for any resource on the cluster.

Run it after each update of the plugin. An instance keeps its old image until then, so a
fix in the image, also one for security, does not reach it before. Images from before
December 2026 can show a password of the instance in the arguments of a process on its host. Maintenance does not change the passwords of an instance. To replace
them, make a new resource and copy the data into it.

The `image` line of `flynn pg:info` and the Overview page of the resource in the
dashboard say whether it needs maintenance.

Both run `/bin/flynn-postgres-api task maintenance` in the plugin's current
image: the `flynn` form on your app with a token for that one job (it needs
`app:resources:write` on the app), the `flynn-host` form on `postgres-plugin`
with the plugin's API key. Set `MAINTENANCE_AUTO=true` on the plugin app to run
maintenance when the plugin starts.

Run maintenance after every plugin update, also when the engine version stays
the same. `plugin:update` does not touch running instances, and fixes in the
code around the engine come with the image.

Images of plugin releases up to v20261126.0.0 put the URL of the primary, with
its password, in the arguments of `pg_basebackup` while a new follower copies.
The host's process list shows it. Maintenance ends this, but it does not change
a password. If someone may have seen one, make a new resource and move the data
there.

#### Resources made by an older plugin

`pg:maintenance` also adds what such a resource lacks. A resource that lacks
something is not `already current`, even on the current image.

- The CPU and memory limits of its database runtime, and `shared_buffers` and
  `effective_cache_size` (`FLYNN_DB_SHARED_BUFFERS`,
  `FLYNN_DB_EFFECTIVE_CACHE_SIZE`) for that memory. The runtime was not
  recorded, so it is the one published runtime with the disk size of the volume,
  otherwise `small`.

Only what is missing is added. Limits from `flynn -a <instance> limit:set` and
settings in the instance's own env stay, and no limit gets lower. The app
runtime `small` (`limit:runtime`) counts as no limits, because the controller
gives it to every process without limits.

When an instance is not brought up to date, the answer says why, for example
because the runtimes could not be read. Run maintenance again then.
`already current` means that nothing is left to do.

A primary on an older image is replaced by a new follower, also when one of its
other followers is on the current image already. When an earlier run left such a
new follower behind, the answer names it, and no other one is made. The plugin
removes it 30 minutes after it was made, unless something uses it. Run maintenance
again then.

## Safety

This appliance is designed to provide full consistency and partition tolerance
for all operations that are committed to the write-ahead log (WAL). Note that
this guarantee does not apply to advisory locks, as they are specific to the
server they are acquired and are not persisted to the WAL.

There is currently no support for tuning, and data transfer during recovery is
not optimized, so we do not recommend using the appliance for applications that
have high throughput or many records.
