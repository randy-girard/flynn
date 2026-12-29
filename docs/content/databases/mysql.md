---
title: MySQL
layout: docs
---

# MySQL

MySQL is a Flynn **plugin** (not part of the bootstrap tarball). The engine is
MariaDB 10.11 LTS. Install it on a cluster host, then provision from an app.
See [Plugins](../plugins.md). Canonical install name is `mysql`; `mariadb` is a
deprecated alias. The plugin app is `mysql-plugin` (provider
`http://mysql-plugin.discoverd/databases`).

```text
sudo flynn-host plugin:install mysql --ref vX
sudo flynn-host plugin:install mariadb --ref vX
sudo flynn-host plugin:install https://github.com/randy-girard/flynn-plugin-mysql.git --ref vX
sudo flynn-host plugin:install ../flynn-plugin-mysql
flynn addons:create mysql
```

Each `flynn addons:create mysql` starts a new instance: its own app, one
volume, and one process. The app strategy is `one-down-one-up`. One node does
not fail over, and a third Flynn host does not add peers. There is no
`mysql:scale`.

A login has rights on its own database only. In older versions of the plugin a
database whose name has a `_` in some places, such as `m_sql`, gave its login
rights on the system tables of the same instance. The first start on the current
image repairs that: run `mysql:maintenance` after an update of the plugin.

A follower is another resource (`flynn mysql:follow` or
`flynn addons:create mysql --follow`). It is an async read-only replica of
that leader. It has its own read-only login (`ro_<id>`), which the plugin
creates on the leader and replication copies to the follower, so the
follower's `DATABASE_URL` never carries the leader's password. It does not
follow another follower. You can only follow a resource of the same app;
another tenant's resource is refused as not found. A leader that you created a
moment ago may not answer yet: the follow waits up to 60 seconds for it, and then
asks you to run `flynn mysql:wait <leader>` and try again. `--auto-failover`
requires `--follow`. After the
primary job has been down for 30 seconds, that follower is promoted, the old
primary is fenced, and a replacement replica is started. Replication is
asynchronous, so the latest writes can be lost. There is no synchronous
replica.

Each resource user is created with `MAX_USER_CONNECTIONS` (default 20, override
with `MYSQL_MAX_USER_CONNECTIONS` on the API). The provider sets `tenant_safe`.
See [Plugins](../plugins.md).

Instances run with `performance_schema` on. The dashboard resource page has a
**Slow queries** tab listing the statement digests with the highest mean
latency (or, when `performance_schema` is off, queries running longer than
500 ms). Instances created earlier enable it on their next restart.

## Size

`flynn addons:create mysql --runtime <name>` takes CPU, memory, and disk from a
database runtime (`flynn addons:types`; default `small`). After
`flynn-host db-runtime:allow-custom`, `--cpu`, `--memory`, and `--disk`
override the runtime's values one at a time (the runtime is then `custom`).
The CPU and memory are the instance job's limits; `innodb_buffer_pool_size` is 50% of the memory limit. Memory below
256 MB is refused. Check it with `SELECT @@innodb_buffer_pool_size;`. See
[database runtimes](../databases.html.md) for the rules.

The volume holds the binary logs too, which followers read. MySQL deletes them after 3
days, and earlier when the volume is nearly full. A follower that was away for longer
copies the data again. An instance from an older plugin does this from its next start on.

## Usage

### Adding a database to an app

MySQL is available after the operator installs the plugin. After you create
an app, provision a database with:

```text
flynn addons:create mysql
```

This starts a new MySQL instance for the app and configures the app to
connect to it. The command returns after the instance is scheduled; MySQL
finishes starting in the background.

### Followers

A follower is a separate read-only instance, not a second process on the
leader. It stays caught up asynchronously and has its own read-only login,
not the leader's. Deleting the follower drops that login from the leader.
A follower created before per-follower logins has the leader's login until you
run `flynn mysql:maintenance <follower>`: it gives the follower a login of its
own and deploys the apps attached to it. Apps on the leader do not change.
A follower's login can only read: it cannot call stored routines or create
temporary tables. Run an app that needs these on the leader.

```text
flynn addons:create mysql --follow <resource>
flynn mysql:follow <resource>
flynn mysql:follow <resource> --runtime <name>
flynn mysql:follow <resource> --auto-failover
flynn mysql:wait <follower>
flynn mysql:promote [--force] <follower>
flynn mysql:unfollow <follower>
```

A follower without `--runtime` gets the runtime of its primary. It has the CPU
and memory that its primary has at that time, also when
`flynn -a <instance> limit:set` changed them. The same goes for the copy of an
upgrade and for the replacement after a failover.
A follower that is made again, because it broke or by an upgrade, keeps its CPU,
memory and disk when one of them differs from what its primary had until then.
Else it gets what its primary has now. The disk is never smaller than the
primary's. After a `limit:set` on the primary alone the follower differs, and
keeps what it has: run `limit:set` on the follower too when both are to have the
same.

`mysql:wait` reads the follower itself. A follower still restoring its
backup is not ready; it is ready when both replica threads run with no error,
its lag is at most 30 seconds, and its GTID position covers the primary's.

Maintenance and image refresh replace a primary only through such a caught-up
follower. The old primary is fenced read-only, the follower applies its last
transactions, and the follower is restarted as a primary and checked writable
with all of them before the old primary is stopped and the name moves. Any
failure before that point lifts the fence, deletes the new follower (unless it
can have the only copy of the data), and leaves the old primary serving.

`flynn mysql:promote <follower>` (and the dashboard Promote button) is a
switchover: the follower becomes the primary, the leader's apps follow it,
and the old primary is retired. It restarts the follower's job as a primary; rewriting its release alone would leave the
running server read-only and still replicating. The primary is fenced
read-only and the follower must apply its final GTID within 20 seconds, or
the promote is refused, the fence lifted and nothing else changed (run
`mysql:wait` first). If the primary cannot be read, the promote is refused
unless you pass `--force`, which loses any transaction the follower has not
received. The old primary is then stopped and marked deposed (it never takes
writes again); an auto-failover follower keeps `leader.<original>.discoverd`. The
restarted server clears its old replica configuration (`RESET SLAVE ALL`) and
must be writable, with the final GTID, and accept a write from its own login
within 3 minutes; otherwise the follower goes back to its previous release
and the old primary serves writes again. The follower then copies all data
again, because it can have writes that the old primary does not have. Those are lost
with the copy, and the error of the promote says so. When the old primary is lost before
the copy, the next promote keeps them instead and names the last transaction that the
previous primary does not have. Only a verified promote changes the
roles the plugin reports. For a plain follower the plugin then rewrites the
old primary's attachments (`DATABASE_URL` and the rest) to the promoted host
with the leader's login and database, deploys each app and waits for it; the
result's `Rewritten` lists them and the CLI prints the apps and keys. Apps
cannot write between the stop and their deploy. If a step fails after the old
primary is stopped, or the plugin process dies, run the promote again to finish
it; it asks for `--force` only when the old primary was stopped but not yet
marked deposed. One promote, failover or unfollow runs per primary at a time,
also across the two plugin processes, and a promote or unfollow is refused while
an upgrade of it runs. If the controller does not answer, these commands,
`mysql:info`, `mysql:follow` and `addons:destroy` fail and can be run again; they change nothing. The old primary stays stopped with its data, and goes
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
promoted, and the old instances that upgrades put aside. Those last ones also go
a week after the upgrade. `flynn mysql:unfollow <follower>` restarts the follower
the same way as a standalone copy and leaves the old primary untouched.

`--auto-failover` places the replica on another host. If the primary job
stays down for 30 seconds, Flynn promotes that follower, fences the old
primary, and starts a replacement replica. Both plugin API processes read the
primary's GTID position every 5 seconds and store it, so a failover also works
after the plugin itself restarted. The follower is promoted only when it has applied
the last one, read no more than 30 seconds before the primary stopped. Its IO
thread cannot connect to a stopped primary, so its connect errors do not count.
What the primary acknowledged after that position can be lost: normally the last
seconds, at most the last 30. It can be up to about 4 minutes when the network of the
host fails first and the host is lost later: your apps can still reach the primary in
that time, and the plugin cannot. With no such position, or a follower that is behind,
nothing changes and the plugin logs why; `flynn mysql:promote --force` is the way
out. The same goes for a follower that the primary refused before it stopped. Then
`flynn mysql:wait` fails with error 1236.

When a host loses its power, Flynn lists its jobs as down after 15 to 131 seconds. It
also lists a new job of the primary, `pending` or `blocked`, which waits for that host.
The failover ends that one.
The failover follows about 30 seconds later, and not before the follower has noticed
that its connection is dead (up to 60 seconds after the power failure). When only
`flynn-host` does not answer, the primary can still run. As long as the plugin or the
follower reaches it, nothing is promoted, and `mysql:promote`, also with `--force`, and
`mysql:upgrade` are refused with `still runs`: repair `flynn-host`, or switch that host
off. A host that is cut off from the
plugin and from the follower looks the same as one without power. If your apps still
reach the primary there, what they write after that is only on the old primary. That
one is stopped when its host is back, and keeps its data.

A primary that took connections and answered no question for the last 30 seconds before its
host was lost, for example because it was overloaded, is not failed over by itself: it can
have taken writes that nobody knows of. Promote by hand with `flynn mysql:promote --force`.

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
full disk, so look at `flynn -a <name> log`. The line `crash_loop` of `flynn mysql:info`
shows how often the instance was restarted, and until when there is no other failover.

A primary that gives its position in each of its short runs is replaced later: the pause
before its next start grows with each restart, and after about ten of them it is longer
than the two minutes. With runs of one minute that takes about 15 minutes.

Flynn does not promote for one that took writes in a later run but had no connection left
for the plugin, or for one whose job stays up and does not answer. `flynn mysql:promote --force` is the way out.

The promote is the verified `mysql:promote` sequence: the old primary is stopped
and stamped `deposed` (it refuses to start) before the follower restarts as
the primary, which must be writable with that GTID and accept a write. A
failover that stops half way, because a step failed or the plugin process died,
is finished by the next check; nothing takes writes until the old primary is
stopped and marked deposed. It stays stopped with its data, which can include
writes that the follower never got. The new primary serves both names. While an
app uses the old name, the add-on of the old primary cannot be destroyed: run the
commands of the answer first. The old
data goes with the old primary's add-on or with the new primary, whichever you
destroy first. **Nothing removes it by itself after a failover**: see [The old primary](#the-old-primary).
The replacement replica is owned by the tenant that owns the resource;
destroying it turns auto-failover off for the primary. One node, with no follower, does
not fail over.

An app that uses the add-on of an auto-failover follower has the name of that follower
in its URL. When the follower was promoted and a later failover replaces it, Flynn moves
these apps to the name that the new primary serves and deploys them, within about a
minute. `flynn mysql:promote <primary>` does it at once.

A primary can come back without its data, when its volume is gone. Its follower then has
the only copy. Flynn does not replace that follower, and the follower keeps the data and
does not replicate. `mysql:upgrade` and maintenance of that primary are refused, because they
copy the followers again. They are refused as well while a follower does not answer, because
that one can have the only copy: start or remove it, and try again. To use the copy, stop the
primary and run `flynn mysql:promote <follower> --force`. To give it up, remove the follower
and add a new one.

When an upgrade fails, Flynn deletes the copy that it made, also when that copy does not
start, if the primary still has the data that it had when the copy began. When Flynn cannot
tell, the copy stays, and the answer names it. It is no add-on, so only a cluster admin can
remove it, with `flynn -a <copy> apps:destroy`.

The dashboard Followers tab can remove a follower while it is
still replicating. Remove needs Admin on the app that owns the follower and the name
of the follower typed to confirm, as a destroy does. It stops replication and
deletes the replica.

`flynn-host mysql:availability` is `manual` or `system` for the whole cluster.
Hosted and self-hosted use the same values. `manual` is the self-hosted
default and creates no platform replica. `system` is the default only for a
cluster that was already hosted when the controller migrated, and for a fresh
`flynn-host plugin:install hosted` that has no MySQL resources yet. A cluster
admin sets it with that command or on Cluster → Settings. Changing it does
not restart user apps.

`system` keeps one platform replica per primary when another host can take
the volume. It is not an add-on and it is not a user follower. The watch
promotes only that replica, after fencing the old primary, and keeps
`DATABASE_URL` on `leader.<original>.discoverd`. User followers stay
read-only and are repointed at that same name. A one-host cluster stays
standby pending. Replication is asynchronous GTID. A failover can drop
commits the primary already acknowledged. Semi-sync stays off. A stopped
replica thread is recreated, not promoted. When an image refresh replaces a follower, the replacement takes the old follower's name and is scaled back up to its original process count; a failed switch restores both apps to their previous names and scale.

#### The old primary

A promote and a failover leave the old primary stopped, with its volume. The volume needs
as much disk as before.

**When it goes.** The plugin removes the app and the volume 7 days after `flynn mysql:promote`
without `--force`. That command shows that the new primary has every transaction of the old one.

At that time nothing may name the old primary: no follower or replica, no older primary, no
add-on, and none of your apps in a variable. It must not have run since. The new primary must
answer, take writes, and say that it has the last transaction of the old one. Every doubt keeps
the old one.

Changes that a session made with `sql_log_bin = 0` were never replicated. They are only on the old
volume, and the plugin cannot see them. Copy them before the 7 days are over.

**When it stays.** After every other switch it stays until you remove it, because its volume can
have transactions that nobody else has. That is so:

- after **every failover**. A primary that was lost cannot be asked what it wrote last, so the
  disk space does not come back by itself;
- while a copy is there that an upgrade put aside for the old primary (`<old primary>-retired1`): both
  stay. A cluster admin removes the copy with `flynn -a <old primary>-retired1 apps:destroy`, and the
  old primary then goes by itself;
- after `mysql:promote --force`;
- after a switch by a version of the plugin from before this;
- when the cluster was restored from a backup since: the controller then does not know whether the
  old primary ran again.

`flynn mysql:info` has a line `old_primary` for each one. It says after which time the old primary
is removed, or why it stays. It can say `stays` before the 7 days are over.

To keep one that would go, take the variable with the record away. To remove one now, mark it:

```bash
$ flynn -a <old primary> env:unset FLYNN_MYSQL_DEPOSED     # it stays until you remove it
$ flynn -a <old primary> meta:set flynn-mysql-deleting=now # it goes within about a minute
```

**The mark deletes the volume, also when it has transactions that the new primary lacks. They are
gone then.**

The 7 days are counted with the clocks of the hosts. Keep them in step (NTP): a clock that was a
day ahead at the promote takes a day away.

### Connecting to the database

Provisioning the database will add a few environment variables to your app
release. `MYSQL_HOST`, `MYSQL_PORT`, `MYSQL_USER`, `MYSQL_PWD`, and
`MYSQL_DATABASE` provide connection details for the database and are used
automatically by many MySQL clients. `FLYNN_MYSQL` is the instance app
name. `MYSQL_HOST` is `leader.<that-app>.discoverd`. Do not use
`leader.mysql.discoverd`.

Every provision and attach sets `FLYNN_MYSQL_<COLOR>_URL` unless `--as NAME` names
the attachment (`NAME_URL`, or `FLYNN_MYSQL_<COLOR>_URL` when `--as` is a color
short name such as `AMBER`). A new provision also sets `DATABASE_URL` when the
app does not already have it; attaching an existing resource does not. `DATABASE_URL`
is utilized by some frameworks to configure database connections. Colors are assigned
per app and instance and are not reused while the instance exists, so two apps on one
instance never share a key. While the app is attached, the controller rejects
`flynn env set` / `env unset` for that key. The server takes clients with TLS only,
and most clients need a setting for that: see [TLS](#tls).

The plugin's own connections to an instance (dashboard, dump and restore,
metrics, failover checks) verify the server against that instance's
`MYSQL_TLS_CA_CERT` and host name. The dashboard Databases, Users, Metrics
and Backup (dump and restore) pages act only on the signed-in app's own
instances: each connects to that instance's service with that instance's
admin login, never to the shared `leader.mysql.discoverd`. Restore needs a
writable instance; with two primaries pick one with `?instance=<name>`. A
restore from the dashboard runs with the login of the app: a file that changes
logins or server settings, or that has the schema `mysql`, fails. An instance whose release has no CA is
reached with encryption only until its maintenance gives it a certificate.

The server private key is never published in discoverd metadata (only the
public CA is). Instances created by older plugin releases published it under
`flynn-tls-key`. Run the maintenance of such an instance: it gets a new
certificate and key.

### TLS

MySQL takes connections with TLS only. A client without TLS gets
`Access denied for user … (using password: YES)`, error 1045, although its password is right.
The `tls=skip-verify` in `DATABASE_URL` turns TLS on for Go. Other clients ignore it, or warn, and
need this:

```js
// mysql2. It checks the name in the certificate only with verifyIdentity.
mysql.createConnection({uri: process.env.DATABASE_URL, ssl: {ca: process.env.FLYNN_MYSQL_TRUSTED_CERT, verifyIdentity: true}})
```

The clients of the other languages want the CA as a file. Write it when the app starts:

```sh
printf '%s\n' "$FLYNN_MYSQL_TRUSTED_CERT" > /tmp/mysql-ca.pem
```

| Client | Setting |
| --- | --- |
| Python, PyMySQL | `ssl={"ca": "/tmp/mysql-ca.pem"}` |
| Python, `mysqlclient` | the same. In Django: `"OPTIONS": {"ssl": {"ca": "/tmp/mysql-ca.pem"}}` |
| Python, `mysql-connector-python` | uses TLS by itself. `ssl_ca="/tmp/mysql-ca.pem", ssl_verify_cert=True` also checks the certificate |
| Ruby, `mysql2` (Rails) | `sslca: "/tmp/mysql-ca.pem"` |
| Ruby, `trilogy` | `ssl: true, ssl_mode: Trilogy::SSL_VERIFY_IDENTITY, ssl_ca: "/tmp/mysql-ca.pem"` |
| PHP, PDO | `PDO::MYSQL_ATTR_SSL_CA => "/tmp/mysql-ca.pem"` |
| PHP, mysqli | `$db->ssl_set(null, null, "/tmp/mysql-ca.pem", null, null)`, and `MYSQLI_CLIENT_SSL` as the flag of `real_connect` |

The CA stays the same after a failover, a promote and an upgrade.

A MySQL from before TLS was required still takes clients without it. To end that:

1. Update Flynn, and then the plugin. Nothing changes for the apps.
2. Run `flynn mysql:maintenance`. It gives each attached app the CA in a new release. The
   database still takes clients without TLS, and the command says so.
3. Give the client in each app its setting, and deploy it.
4. Run `flynn mysql:maintenance` again. It looks for 10 seconds who is connected without TLS.
   When nobody is, the database requires TLS from then on. When somebody is, everything stays
   as it is, and the command and the `tls` line of `flynn mysql:info` name the user and the address.
   Correct that client, and run the maintenance again.

The maintenance cannot see an app that is not connected at that time, for example one that is
scaled to 0. Such an app gets the error 1045 later, so do step 3 for it too.

### Connecting to a console

To connect to a `mysql` console for the database, run `flynn mysql:cli` (alias
`flynn mysql console`). This does not require the MySQL client to be installed
locally or firewall/security changes, as it runs in a container on the Flynn
cluster.

### Dumping and restoring

The Flynn CLI provides commands for exporting and restoring database dumps.

`flynn mysql:dump` saves a complete copy of the database schema and data to a local file.

```text
$ flynn mysql:dump -f latest.dump
60.34 MB 8.77 MB/s
```

The file can be used to restore the database with `flynn mysql:restore`. It may
also be imported into a local MySQL database that is not managed by Flynn with
`mysql`:

```text
$ mysql -D mydb < latest.dump
```

`flynn mysql:restore` loads a database dump from a local file into a Flynn MySQL
database. Any existing tables and database objects will be dropped before they
are recreated.

```text
$ flynn mysql:restore -f latest.dump
62.29 MB / 62.29 MB [===================] 100.00 % 4.96 MB/s
```

The restore command may also be used to restore a database dump from another non-Flynn
MySQL database, use `mysqldump` to create a dump file:

```text
$ mysqldump mydb > mydb.dump
```

### Backups

With object storage as the default blobstore backend, Flynn backs up every
MySQL primary once a day and keeps the newest 7 backups:

```text
flynn mysql:backups
flynn mysql:backups:create
flynn mysql:backups:restore 20261225T020000Z
```

`mysql:backups` lists the timestamps, newest first, and the last failed attempt.
`mysql:backups:create` takes one now. Creating and restoring need
`app:resources:write` on the app. On a cluster whose default blobstore is
Postgres, every attempt fails and says so; a cluster admin configures object
storage with `flynn-host blobstore:set`.

Each database is dumped on its own. Users and grants are not in a backup. A
database is backed up only when its name uses letters, digits and `_` and does
not start with a digit; `mysql:backups:create` names the ones it skips. A
restore drops and recreates every table in the backup. A table made after the
backup stays.

While `mysql:restore`, `mysql:backups:restore` or a restore from the dashboard
runs, `mysql:promote` of a follower of that instance is refused, because the new
primary would have only a part of the dump. Run it again when the restore has
finished. When the primary fails during a restore, a failover goes ahead and the
restore fails. Run the restore again then.

A `mysql:restore` that runs for more than 30 minutes goes on when Flynn or the
MySQL plugin is updated meanwhile, but Flynn does not refuse a promote any more
then. The command says so: do not promote until it has finished.

A follower is refused; back up its primary. After an auto-failover the backups
continue from the promoted replica under the same resource. Destroying the
resource deletes its backups.

A database that cannot be dumped, for example because a view names a dropped
table, fails the whole backup, and `mysql:backups` shows the error.

### External access

Export the database on a TCP route with a stable hostname. The host firewall
opens that one port:

```text
flynn addons:expose mysql
# default hostname mysql.<cluster-domain>, tls_mode=passthrough
# The cluster firewall will open that one port. Do not open 10000–29999 as a range.
```

Passthrough is required for MySQL: clients negotiate SSL after a
plaintext handshake, so router TLS terminate breaks those clients. Point DNS
(or the cluster wildcard) at the hosts and connect with TLS to
`mysql.<cluster-domain>:PORT`.

You can still create the route yourself, on the instance app (the value of
`FLYNN_MYSQL`), not on `mysql-plugin`:

```text
flynn -a <instance-app> route:add tcp --service <instance-app> --leader --domain mysql.example.com --tls-mode passthrough
```

The host daemon opens that port. Do not open 10000–29999 as a range. Have external
clients use TLS with the CA in `FLYNN_MYSQL_TRUSTED_CERT`. The certificate has the name
inside the cluster (`leader.<instance-app>.discoverd`), so tell the client to expect that one, or have it
check the CA only. A database from before TLS was required takes clients without TLS on this
port too, until its [maintenance](#tls). In-cluster clients keep using the discoverd host in
`DATABASE_URL`.
Remove with `flynn addons:unexpose mysql`. The daemon closes the port. See
[Production — Firewalling](../production.html.md#firewalling).

### Maintenance

`flynn mysql:maintenance [--all] [<instances>]` moves the resources attached to
the current app onto the plugin's current image and engine. With one attached
resource the name is optional; otherwise pass a name, a comma-separated list,
or `--all`. A resource that is already current is reported as
`already current` and left running. `flynn-host mysql:maintenance
<name>|<list>|--all` does the same for any resource on the cluster.

Run it after each update of the plugin. An instance keeps its old image until then, so a
fix in the image, also one for security, does not reach it before. Images from before
December 2026 can show a password of the instance in the arguments of a process on its host. Maintenance does not change the passwords of an instance. To replace
them, make a new resource and copy the data into it.

The `image` line of `flynn mysql:info` and the Overview page of the resource in the
dashboard say whether it needs maintenance.

Both run `/bin/flynn-mysql-api task maintenance` in the plugin's current image:
the `flynn` form on your app with a token for that one job (it needs
`app:resources:write` on the app), the `flynn-host` form on `mysql-plugin` with
the plugin's API key. Set `MAINTENANCE_AUTO=true` on the plugin app to run
maintenance when the plugin starts.

Run maintenance after every plugin update, also when the engine version stays
the same. `plugin:update` does not touch running instances, and fixes in the
code around the engine come with the image.

Images of plugin releases up to v20261126.0.0 put the superuser password in the
arguments of `mariabackup` while a new follower copies from the instance. The
host's process list shows it. Maintenance ends this, but it does not change a
password. If someone may have seen one, make a new resource and move the data
there.

#### Resources made by an older plugin

`mysql:maintenance` also adds what such a resource lacks. A resource that lacks
something is not `already current`, even on the current image.

- Its own admin key (`APPLIANCE_KEY`), one for all its instances, instead of the
  cluster's keys. Without one its instances refuse every admin call.
- The CPU and memory limits of its database runtime, and the InnoDB buffer pool
  (`FLYNN_DB_INNODB_BUFFER_POOL_SIZE`) for that memory. The runtime was not
  recorded, so it is the one published runtime with the disk size of the volume,
  otherwise `small`.

Only what is missing is added. Limits from `flynn -a <instance> limit:set` and
settings in the instance's own env stay, and no limit gets lower. The app
runtime `small` (`limit:runtime`) counts as no limits, because the controller
gives it to every process without limits.

When an instance is not brought up to date, the answer says why, for example
because the runtimes could not be read. Run maintenance again then.
`already current` means that nothing is left to do.

A primary without a key restarts in place on the current image, after its
followers. It is not replaced by a new follower, because it would refuse to
give that one a backup. Expect a short outage. The command waits up to 3 minutes
until the primary takes writes again. When it does not, the primary runs on its
old release again and the answer says why. When the plugin itself stops in
between, its watch or the next maintenance does the same.

A primary on an older image is replaced by a new follower, also when one of its
other followers is on the current image already. When an earlier run left such a
new follower behind, the answer names it, and no other one is made. The plugin
deletes that follower 30 minutes after it was made, when the primary runs and takes
writes and nothing uses the follower: no resource, no app, no failover, no running
upgrade. Run maintenance again then.

While a failover to this primary is not complete, no new follower is made either.

## Dashboard

The Overview's Provision, Detach and Destroy buttons go through the
controller as you (with your own dashboard sign-in, not the plugin's key), the
same as `flynn addons:create mysql`, `flynn addons:detach`
and `flynn addons:destroy`. Provision (Manage or Admin on the app) creates a
database owned by the app and sets its connection env on the app. An app that
is only attached to another app's database gets Detach (Manage or Admin), which
unbinds it and removes the env from that app; the database keeps running. The
owning app gets Destroy instead (Admin on the app), which asks you to type the
resource name and then deletes the database for every attached app.

**Upgrade** on the Followers page does for one database what
`flynn mysql:maintenance` does: a new follower on the current image takes over,
and the old primary is deleted. Apps lose their connections for a moment. The page
shows the running upgrade, and why the last one failed. When it does not have the
reason, the log of the instance does.

## Safety

A single node has no replica. Writes acknowledged by that node are on that
volume only. A follower replicates asynchronously, so a failover can lose
writes that had not reached it yet. This is not a synchronous three-peer set.

There is currently no support for tuning, and data transfer during recovery is
not optimized, so we do not recommend using the appliance for applications that
have high throughput or many records.
