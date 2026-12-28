---
title: Redis
layout: docs
---

# Redis

Redis is a Flynn **plugin** (not part of the bootstrap tarball). Install it on a
cluster host, then provision from an app. See [Plugins](../plugins.md).

```text
sudo flynn-host plugin:install redis --ref v20260914.0.0
sudo flynn-host plugin:install https://github.com/randy-girard/flynn-plugin-redis.git --ref v20260914.0.0
sudo flynn-host plugin:install ../flynn-plugin-redis
flynn addons:create redis
```

The controller app is `redis-plugin` (`flynn-host ps`, `flynn -a redis-plugin`).
Provider name stays `redis`.

The plugin provides Redis from the Ubuntu 24.04 package set in a
single process configuration. Redis writes an append-only file on a persistent
volume, so data survives job restarts and `flynn-host update`. A follower is a
separate resource (`flynn redis:follow` or `flynn addons:create redis --follow`).
`flynn addons:create redis --follow <primary> --auto-failover` places that
replica on another host and promotes it if the primary job is lost, then
creates a replacement replica. Failover is asynchronous (RPO is replication
lag). A single-node cluster cannot use auto-failover. The volume is **not** part of `flynn-host backup`.
With object storage configured, each primary is backed up there once a day
([Backups](#backups)). Without it there is no backup: treat the data as
ephemeral, for caching, development, and test use.

Each resource is its own Redis instance and must have a password (`requirepass`).
Provision fails if that password would be empty. The provider sets `tenant_safe`.
See [Plugins](../plugins.md).

## Size

`flynn addons:create redis --runtime <name>` takes CPU, memory, and disk from a
database runtime (`flynn addons:types`; default `small`). After
`flynn-host db-runtime:allow-custom`, `--cpu`, `--memory`, and `--disk`
override the runtime's values one at a time (the runtime is then `custom`).
The CPU and memory are the instance job's limits; `maxmemory` is 75% of the memory limit (the rest is replication and fork headroom); writes past it get an OOM error under the default `noeviction` policy instead of the job being killed. Memory below
64 MB is refused. Check it with `CONFIG GET maxmemory`. See
[database runtimes](../databases.html.md) for the rules.

## Usage

### Adding a server to an app

Redis is available after the operator installs the plugin. After you create
an app, provision a server with:

```text
flynn addons:create redis
```

This will provision a Redis server as a Flynn app and configure your application
to connect to it. The command returns after the instance is scheduled; Redis
finishes starting in the background. Check later with `flynn redis:wait` or the
dashboard, which live-updates while it starts.

### Connecting to the database

Provisioning the database will add environment variables to your app
release. A new provision sets `REDIS_URL` when that key is free, plus
`FLYNN_REDIS_<COLOR>_URL`. `--as CACHE` sets `CACHE_URL`. `--as AMBER`
sets `FLYNN_REDIS_AMBER_URL`. Attaching an existing resource does not set
`REDIS_URL`. `FLYNN_REDIS` (the Redis app name) and `FLYNN_REDIS_ROLE` stay on the
resource record.

### TLS

Redis takes connections with TLS only. The URL is `rediss://` on port 16379, and
nothing listens on 6379. Redis clients check the certificate of such a URL. It
is not from a public CA, so give your client the CA. Your app has it as PEM text in
`FLYNN_REDIS_TRUSTED_CERT`:

```js
const url = process.env.REDIS_URL, ca = process.env.FLYNN_REDIS_TRUSTED_CERT
// ioredis, also for BullMQ. With tls it uses TLS for a redis:// URL too, hence the condition.
new Redis(url, {tls: url.startsWith("rediss:") ? {ca} : undefined})
// node-redis
createClient({url, socket: {ca}})
```

```python
# redis-py. It takes ssl_ca_data for a rediss:// URL only.
url = os.environ["REDIS_URL"]
tls = {"ssl_ca_data": os.environ["FLYNN_REDIS_TRUSTED_CERT"]} if url.startswith("rediss:") else {}
redis.Redis.from_url(url, **tls)
```

```ruby
# redis-rb. Sidekiq takes the same url and ssl_params in config.redis.
store = OpenSSL::X509::Store.new
ENV["FLYNN_REDIS_TRUSTED_CERT"].to_s.scan(/-----BEGIN.*?END CERTIFICATE-----/m) do |pem|
  store.add_cert(OpenSSL::X509::Certificate.new(pem))
end
Redis.new(url: ENV["REDIS_URL"], ssl_params: {cert_store: store})
```

```go
// go-redis
opt, err := redis.ParseURL(os.Getenv("REDIS_URL"))
if opt.TLSConfig != nil { // rediss://
	opt.TLSConfig.RootCAs = x509.NewCertPool()
	opt.TLSConfig.RootCAs.AppendCertsFromPEM([]byte(os.Getenv("FLYNN_REDIS_TRUSTED_CERT")))
}
```

Without the CA the client fails with `self-signed certificate in certificate chain`
or `certificate verify failed`. Do not switch the check off: the
password would then go to any server that answers. The CA stays the same after a
failover, a promote and an upgrade.

A Redis from before TLS was required still has port 6379, and its apps
have `redis://` URLs. To move them:

1. Update Flynn on every host, then the plugin. Nothing changes for the apps yet.
2. Put the code from above into each app, and deploy it. It works with both URLs.
3. Run `flynn redis:maintenance`. It gives each attached app the `rediss://` URL and
   the CA in a new release, and looks whether the app connects. An app that does not
   connect within a minute gets its former release again, and the command names it.
   If only some of its connections come back, the command says so: look at the log
   of the app. An app without a connection, for example one that is scaled to 0, is moved
   without this test, and the command says so. Then the port 6379 closes.

The port stays open while something needs it: an app that could not be moved, a
`REDIS_HOST` with port 6379 or a copy of the URL in a variable of your own, or a client
that is connected without TLS. The command and the `tls` line of `flynn redis:info`
say what it is. Correct that, and run the maintenance again. After the port is
closed, a rollback to a release with the old URL ends in `connection refused`.

### Connecting to a console

To connect to a console for the database, run `flynn redis:cli` (alias
`flynn redis redis-cli`). This does not require the Redis client to be installed
locally or firewall/security changes, as it runs in a container on the Flynn
cluster using the image of the plugin. The console uses
`leader.<redis-app>.discoverd`, the same host as `REDIS_URL`, and TLS. User jobs
resolve that leader name only when Redis is attached to that app.

### Followers

A follower is a new Redis resource, not a second process on the leader. It
copies the leader with `REPLICAOF` and stays read-only until you promote or
unfollow it. It talks to the primary over TLS on port 16379. You can only follow a resource that
belongs to the same app. Another tenant's resource is refused as not found.
Each follower has its own password. The leader's password is used only for
replication and is not in the follower's attachment env. After a keep-service
failover the promoted primary also accepts the old leader's password, so the
old leader's apps keep working. A follower created before per-follower
passwords has its leader's password until you run `flynn redis:maintenance
<follower>`: it restarts the follower once with a password of its own and deploys
the apps attached to it. Apps on the leader do not change. An app that did not
deploy still gets in with the old password, also after you promote or unfollow the
follower.

`flynn redis:promote [--force] <follower>` (and the dashboard Promote button) is a
switchover. It pauses writes on the primary, waits until the follower has
the paused primary's replication offset (refused, and nothing changes,
otherwise), restarts the follower as a primary and checks it takes a write,
then stops the old primary and marks it deposed (it never takes writes
again). A primary whose data has reached `maxmemory` can be replaced too: the check
is then a `DEL`, because it refuses a `SET`. For a plain follower the old primary's apps are rewritten to the
promoted host and password and deployed (their URLs to any other redis are left
alone); the result's `Rewritten` lists
them. If a step fails after the old primary is stopped, the promote says what is
left, and running it again finishes it. A promote that stopped before that is
undone within seconds, and running it again starts over. An auto-failover follower keeps the old primary's name instead.
A promote is refused while the primary cannot be read, because it can have writes
that the follower does not. When it is lost for good, `--force` (a checkbox in the
dashboard) stops it for good and promotes the follower with the data it has: writes
that it had not received are lost, and the command says so. The old primary keeps
its volume until you destroy its resource, so it does not rejoin as a follower. `--force` does not
skip the wait for a primary that answers, and a follower that has no data or is
still copying is refused also with it.
`flynn redis:unfollow` restarts the follower standalone and checks a write. It is
refused while the follower still copies its data or does not answer. An
old primary that follows the one that took over its name cannot be unfollowed;
promote it instead.
`redis:info` reads roles from the releases, so it is right on either plugin
process. One promote, failover or unfollow runs per primary at a time, also
across the two plugin processes, and a promote or unfollow is refused while
`redis:upgrade` runs. If the controller does not answer, these commands,
`redis:info`, `redis:follow`, `redis:upgrade` and `addons:destroy` fail and can
be run again; they change nothing.

```text
flynn redis:follow <primary>
flynn redis:follow <primary> --runtime <name>
flynn redis:wait <follower>
flynn redis:promote [--force] <follower>
flynn redis:unfollow <follower>
flynn addons:create redis --follow <primary> --auto-failover
```

A follower without `--runtime` gets the runtime of its primary. It has the CPU
and memory that its primary has at that time, also when
`flynn -a <instance> limit:set` changed them. The same goes for the copy of an
upgrade and for the replacement after a failover.
A follower with a smaller runtime still gets the memory and the disk of its primary.
A follower that is made again, because it broke or by an upgrade, keeps its CPU,
memory and disk when one of them differs from what its primary had until then.
Else it gets what its primary has now. Its memory and its disk are never less
than the primary's. After a `limit:set` on the primary alone the follower
differs, and keeps what it has: run `limit:set` on the follower too when both
are to have the same.

`redis:wait` prints live copy progress (full resync, then streaming catch-up).
The dashboard Followers tab has **Add follower**, the same progress, and
**Remove**, which needs Admin on the app that owns the follower and the name of
the follower typed to confirm, as a destroy does. A
follower is ready only when its own `INFO` was read and shows the link up, no
sync in progress, the dataset loaded, and a replication offset that has
reached the primary's. A follower whose `INFO` cannot be read (connection
refused, wrong password, timeout) is still starting, even once it is
registered in discoverd.

`redis:upgrade`, `redis:maintenance` and image refresh replace a primary only
through such a caught-up follower. The old primary is fenced with
`CLIENT PAUSE WRITE` (reads continue, writes wait), the follower reaches the
fenced primary's offset, and the follower is restarted as a primary and
checked with a `SET`/`GET`/`DEL` roundtrip before the old primary is stopped
and the name moves. Any failure before that point lifts the pause, deletes the
new follower (unless it can have the only copy of the data, see below), and leaves
the old primary serving. Image refresh deletes the
old primary only after the switch succeeded. So does **Upgrade** on the Followers page
of the dashboard. The page shows the running upgrade, and why the last one failed. When
it does not have the reason, the log of the instance does.

`flynn-host redis:availability` is `manual` or `system` for the whole cluster.
Hosted and self-hosted use the same values. `manual` is the self-hosted
default and creates no platform replica. `system` is the default only for a
cluster that was already hosted when the controller migrated, and for a fresh
`flynn-host plugin:install hosted` that has no Redis resources yet. A cluster
admin sets it with that command or on Cluster → Settings. Changing it does
not restart user apps.

`system` keeps one platform replica per primary when another host can take
the volume. The watch promotes only that replica, after fencing the old
primary, and keeps `REDIS_URL` on `leader.<original>.discoverd`. User
followers stay read-only and are repointed at that name. A fenced primary
can be reused as the next platform replica. Replication is asynchronous, so a
failover can lose the last writes (see below). Synchronous replication stays off, and `min-replicas-to-write` stays unset.
**Remove** stops replication and deletes the replica, including while it is
still copying. Unfollow still leaves a standalone copy. Auto-failover
places the replica on another host, promotes it if the primary job is gone, then
recreates a replica. When the old primary rejoins as the new primary's
replica and its data volume is on the new primary's host (or on a host that
is gone), the plugin decommissions that volume so the replica starts on
another host with a new one and does a full sync; the old primary's unsynced
writes are dropped either way. It waits with that until the new primary answers, because the
volume can be the only other copy of the data. When the host of that volume is gone and
no other host has room for a replica, it keeps the volume and waits for either. A follower counts as broken only when its
INFO shows it is not a replica, never synced after two minutes, or has had
its link down for 60 seconds; a follower whose INFO cannot be read is kept. A broken
follower is replaced only when its primary answers the plugin for a minute and the follower
stays broken in that time. When the primary does not answer, the follower stays, because it
can be the only copy. A failover or a promote of a follower does not wait until its
replacement has copied the data. The plugin worker holding the failover lease promotes only
after it has itself seen the primary job gone on every 5-second check for 30
seconds; a lease change, or a gap of more than 10 seconds between checks,
starts the 30 seconds over.

Both plugin API processes read the replication offset of the primary every 5
seconds and store it, so a failover also works after the plugin itself restarted. A
follower is promoted only when it has all that the primary had then. What the primary
acknowledged later can be lost: normally the last seconds, at most the last 30. It can
be up to about 4 minutes when the network of the host fails first and the host is lost
later: your apps can still reach the primary in that time, and the plugin cannot. When
nobody read the offset shortly before the end, for example because the primary hung, the
follower must have lost its link no more than 30 seconds before the primary job stopped. A
primary that is lost after it loaded its data for more than 30 seconds needs a forced promote. A follower that is behind, never
finished its first sync or started again since is not promoted. The plugin logs why;
`flynn redis:promote --force` is the way out.

After its first sync a follower saves the copy to its disk, which can take minutes when
the data is large. If it stopped before that, it could lose the copy. So `redis:wait`
ends only after it, a promote and an unfollow are refused until then, also with `--force`,
and a failover waits for it. If the follower cannot save its copy, for example because its volume is full, it is not
promoted: make room, or bring the primary back. An upgrade and a promote also compare the
number of keys before they stop the old primary. After a failover that is too late: if
keys are missing then, the plugin logs it, and the old primary keeps its volume and does not
rejoin.

A primary whose volume is lost can start again on another host with a new, empty volume.
A follower with data does not copy from it, so it keeps the data. Its log and
`flynn redis:wait` say so. Both have data then: the follower that from before, and the
primary what it got since. Flynn does not know which one you need, so you decide:

- `flynn redis:promote --force <follower>` puts the follower in the place of the primary. The
  primary is stopped. What it got since stays on its volume until you destroy its resource,
  but no app gets it. Without `--force` the command is refused, and says how many keys each of
  them has.
- A follower that you made since the primary came back empty has the data that `--force` decides
  against. It keeps that, copies nothing from the new primary, and blocks its upgrades until
  you remove it. The answer of `--force` names these followers.
- `flynn redis:unfollow <follower>` makes the follower a primary of its own. Then move your
  apps to it.
- To go on with the data of the primary, or with a backup, restore a dump of it on the primary
  (`flynn redis:dump` and `flynn redis:restore`): the follower copies that.

`FLUSHALL` is no such case: it empties the followers too. A new follower is protected
about a second after its first copy is complete.

While the primary is empty and a follower can have the only data, `flynn redis:upgrade` is
refused, because it replaces the followers. If the primary loses its volume during an upgrade
or a maintenance, the plugin keeps the instance that can have the last copy: the copy of the
upgrade, or the primary from before. The task that failed names it. A copy is in the
`followers` of `flynn redis:info`. It has no resource, so your app may not promote it. Restore a
dump on the primary, or ask a cluster admin to put the copy in the place of the primary:
`flynn -a redis-plugin run /bin/flynn-redis-api task promote <copy> --force`. The plugin deletes
the copy when the primary has the data again.

The replica that `system` makes has no resource, so your app may not promote it, and it cannot be
unfollowed. In the case above, and when Flynn does not promote the replica of a lost primary, a
cluster admin can: `flynn -a redis-plugin run /bin/flynn-redis-api task promote <replica> --force`.
Its name is in the `followers` of `flynn redis:info`.

When a host loses its power, Flynn lists its jobs as down after 15 to 131 seconds.
The failover follows about 30 seconds later, and not before the follower has noticed
that its connection is dead (up to 60 seconds after the power failure). When only
`flynn-host` does not answer, the primary can still run. As long as the plugin or the
follower reaches it, nothing is promoted, and `redis:promote` is refused, also with
`--force`: repair `flynn-host`, or switch that host off. A host that is cut off from
the plugin and from the follower looks the same as one without power. If your apps
still reach the primary there, what they write after that is lost: the old primary
becomes a follower and copies the new one.

A primary that starts and ends again and again has a job for most of the time, so it
does not count as down. Flynn promotes its follower when all of this is true:

- the scheduler has restarted the primary at least three times in a row, and its job
  waits for the next start;
- no plugin process has got a position from it for two minutes;
- nobody deploys, upgrades or restarts it;
- the follower has all that the primary had when a plugin process last read its position, no
  more than 30 seconds before the end of that run.

A primary that needs long to load its data does not count: its job runs. What can be lost is
what the primary acknowledged after that position, and in later runs that were too short for
a read. This happens at most once an hour for a database. A new primary that crashes too
likely has the same cause, for example too little memory for the data, so look at
`flynn -a <name> log`. The line `crash_loop` of `flynn redis:info` shows how often the
instance was restarted, and until when there is no other failover.

The cause can also be on the volume of the old primary, for example a damaged file or a full
disk. So Flynn keeps that volume until the new primary has run for five minutes, then gives
it up, and the old primary becomes a follower with a new volume. In those minutes the
database has no follower.

A primary that gives its position in each of its short runs is replaced later: the pause
before its next start grows with each restart, and after about ten of them it is longer
than the two minutes. With runs of one minute that takes about 15 minutes.

Flynn does not promote for one that answered in a later run and did not say its position, or
for one whose job stays up and does not answer. `flynn redis:promote --force` is the way out.

Promotion restarts the follower's job
as a writable primary and the fenced old primary rejoins as its follower.
The rejoined old primary registers in discoverd as `<old-name>-follower`, so
`leader.<old-name>.discoverd` stays on the promoted primary when either job
restarts. It starts on the plugin's current image when its own is an older one of
the same engine line.
Followers of a primary with no running job, and follower jobs younger than two
minutes, are not replaced as broken. The replica avoids the primary's host when the
controller's host stats show another host with room for the runtime; a user
follower otherwise starts on any host. When an upgrade replaces a follower, the replacement takes
the old follower's name and is scaled back up to its original process count; a
failed switch restores both apps. A primary cannot be deleted while it still has
followers. After a failover the fenced old primary is the follower, so
`flynn addons:destroy` takes it first and then the promoted primary. While an app
would lose the database with it, because it has only that add-on or still uses the name
of the old primary, the destroy is refused: run the commands of the answer first. After a
promote or failover the promoted instance stays until both resources that need it
are destroyed: its own, and the one of the old primary. Until then both have the promoted instance's name.
The add-on commands refuse that name and print both IDs, with the variables of
each; pass the ID. Destroying one of the two leaves the app's env as it is; the
second takes every `*_URL` that points at the instance.
With the instance go the primaries
that were retired when it was promoted, and the old instances that upgrades put
aside. Those last ones also go a week after the upgrade.
A failover that stops half way, because a step failed or the plugin process
died, is finished by the next check; until the old primary is stopped and
marked retired nothing takes writes. When you destroy the follower before that check,
the old primary starts again first. The promoted primary's claim on the old name (`FLYNN_REDIS_SERVICE_ALIAS`) does
not stop the old primary's app from being deleted: the controller's delete
guard counts an app that reads another app's data, not one that only answers
on its discoverd name. Postgres and MySQL `*_SERVICE_ALIAS` keys are treated
the same way. When the old primary rejoined as a follower and is replaced, its app
and volume are deleted too. The apps on its name stay on the promoted primary and
are not deployed again; their resource names the promoted primary from then on.
Until then it names the old primary: `flynn redis:info` shows that one, and as
`served_by` the primary that serves its name now. That is the one to upgrade.

### Dumping and restoring

`flynn redis:dump` writes an RDB dump. `flynn redis:restore` loads one. If
`-f` is omitted, dump writes stdout and restore reads stdin:

```text
flynn redis:dump -f db.dump
flynn redis:restore -f db.dump
```

Restore validates the upload before it touches live data: the file must start
with the `REDIS` header, be at least 18 bytes and pass `redis-check-rdb` when
the image ships it. A rejected upload leaves the running instance and its data
unchanged. The previous `dump.rdb` and AOF are moved to `restore-backup/` and
put back if the restored instance fails to start. `redis:dump` exits non-zero
(and writes nothing to stdout) when `redis-cli` fails or returns an empty or
non-RDB file.

`redis:dump`, `redis:cli`, `redis:info`, `redis:wait`, `redis:follow`,
`redis:promote`, `redis:unfollow`, `redis:upgrade`, `redis:maintenance`,
`redis:backups` and `redis:restore` work with the app owner's own login. `redis:restore` streams the
dump to the redis plugin API through the controller with a token for that one
job and needs `app:resources:write` on the app (NEW-90); the plugin forwards it
to the instance's admin API with the instance's appliance key, which the job
never holds. Another app's instance is refused.

### Backups

With object storage as the default blobstore backend, Flynn backs up every
Redis primary once a day and keeps the newest 7 backups:

```text
flynn redis:backups
flynn redis:backups:create
flynn redis:backups:restore 20261225T020000Z
```

`redis:backups` lists the timestamps, newest first, and the last failed attempt.
`redis:backups:create` takes one now. Creating and restoring need
`app:resources:write` on the app. On a cluster whose default blobstore is
Postgres, every attempt fails and says so; a cluster admin configures object
storage with `flynn-host blobstore:set`.

A backup is one RDB file. A restore replaces all data in the instance, with
the same checks as `redis:restore`.

A follower is refused; back up its primary. After an auto-failover the backups
continue from the promoted replica under the same resource. Destroying the
resource deletes its backups.

### External access

Export Redis on a TCP route with a stable hostname. The host firewall opens
that one port:

```text
flynn addons:expose redis
# The cluster firewall will open that one port. Do not open 10000–29999 as a range.
```

The default hostname is the Redis app name on the cluster domain (from
`flynn redis`). The router passes the connection on to the TLS port of the
instance: external clients use `rediss://` with the CA from
`FLYNN_REDIS_TRUSTED_CERT`. The certificate names `leader.<redis-app>.discoverd`,
so set that as the server name in the client (`servername` in Node, `TLSConfig.ServerName`
in Go). `redis-cli --tls --cacert ca.pem` checks no name. The router cannot end the TLS itself
(`--auto-tls`, `--tls-mode terminate`), because Redis refuses its connection without TLS.

The route to a Redis from before TLS was required leads to port 6379 without TLS until
its maintenance. Limit the port to trusted networks until then.

You can still create the route yourself:

```text
flynn -a redis-harbor-48291 route:add tcp --service redis-harbor-48291 --leader --domain redis.example.com --tls-mode passthrough
```

The host daemon opens that port. Remove with `flynn addons:unexpose redis`.
The daemon closes the port. See
[Production — Firewalling](../production.html.md#firewalling).

### Maintenance

`flynn redis:maintenance [--all] [<instances>]` moves the resources attached to
the current app onto the plugin's current image and engine. With one attached
resource the name is optional; otherwise pass a name, a comma-separated list,
or `--all`. A resource that is already current is reported as
`already current` and left running. `flynn-host redis:maintenance
<name>|<list>|--all` does the same for any resource on the cluster.

The `image` line of `flynn redis:info` and the Overview page of the resource in the
dashboard say whether it needs maintenance.

Both run `/bin/flynn-redis-api task maintenance` in the plugin's current image.
The `flynn` form runs on your app with a token the controller mints for that
one job and calls the plugin through the controller, so the app's owner can run
it for the resources attached to the app; the `flynn-host` form runs on
`redis-plugin` with the plugin's key. Set `MAINTENANCE_AUTO=true` on the plugin app to run
maintenance when the plugin starts.

#### Resources made by an older plugin

`redis:maintenance` also adds what such a resource lacks. A resource that lacks
something is not `already current`, even on the current image.

- Its own admin key (`APPLIANCE_KEY`), one for all its instances, instead of the
  cluster's keys. Without one its instances refuse every admin call.
- The CPU and memory limits of its database runtime, and `maxmemory`
  (`FLYNN_DB_MAXMEMORY`) for that memory. The runtime was not recorded, so it is
  the one published runtime with the disk size of the volume, otherwise `small`.

Only what is missing is added. Limits from `flynn -a <instance> limit:set` and
settings in the instance's own env stay, and no limit gets lower. The app
runtime `small` (`limit:runtime`) counts as no limits, because the controller
gives it to every process without limits.

An instance without `maxmemory` can hold data up to twice its memory limit, where
the host ends the job. It gets 75% of that, 768 MB for a limit of 512 MB, or
75% of its new limit when that is more. A follower or upgrade copy gets at least the
`maxmemory` of its leader. Maintenance reads `used_memory` first: the data and a
quarter more must fit. When it does not fit, or cannot be read, maintenance changes
nothing and says so, with the smallest database runtime that is large enough, if
there is one. Move to it:

```text
flynn addons:create redis --follow <instance> --runtime <name>
flynn redis:wait <follower>
flynn redis:promote <follower>
```

A cluster admin can give the instance a larger app runtime instead, which restarts
it (`flynn -a <instance> limit:runtime redis <runtime>`), and run maintenance again.
Tenants cannot: an instance is a system app.
A `FLYNN_DB_MAXMEMORY` that is not a number of bytes above 0 is no limit.

When an instance is not brought up to date, the answer says why, for example
because the runtimes could not be read. Run maintenance again then.
`already current` means that nothing is left to do.

A primary on an older image is replaced by a new follower, also when one of its
other followers is on the current image already. When an earlier run left such a
new follower behind, the answer names it, and no other one is made. The plugin
removes it 30 minutes after it was made, unless something uses it. Run maintenance
again then.

When `redis:promote` says that the promote is not complete, apps can still use the
old primary. Until you run it again, `redis:upgrade` and `redis:maintenance` make no
new primary and say so.

## Safety

No safety or availability guarantees are currently provided for the Redis
appliance. Data loss and inconsistency is likely. Any data stored should be
treated as ephemeral and only used for caching, development, and testing.
