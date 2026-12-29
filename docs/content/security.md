---
title: Security
layout: docs
toc_min_level: 2
---

# Security

If you have an issue to report, please jump to the [reporting
issues](#reporting-issues) section.

Security is extraordinarily important to us.

Because Flynn is an integrated platform that we control end-to-end we are able
to implement many best practices by default and deploy technologies that would
be extremely difficult for users to take advantage of on their own.

This community fork is still working toward secure-by-default. Until that is
true, it is important to understand the current security properties of Flynn.

## Distribution Security

All binaries that we provide including `flynn-host`, the `flynn` CLI tool, and
container images are distributed using [GitHub
Releases](https://github.com/randy-girard/flynn/releases). Content is served over
HTTPS.

## Internal Communication

Flynn uses several ports to communicate internally. The host HTTP API
authenticates with `FLYNN_HOST_AUTH_KEY`, discoverd's HTTP API with
`DISCOVERD_AUTH_KEY`, and controller, tarreceive, and blobstore with the
cluster key (or a scoped token). Other internal services still rely on
network isolation, so access to these ports must not be exposed to the
Internet. A firewall must be configured so that the only Flynn ports
accessible are 80 and 443 to prevent compromise. Access to unauthenticated
internal ports is equivalent to root access, so be careful. After
install, `flynn-host firewall` manages extra peer IPs and TCP ports on the
host UFW rules; see [Production — Firewalling](production.html.md#firewalling).
`flynn addons:expose` opens a TCP route on the lowest free port in 10000–29999.
The cluster firewall opens that one port on every host. It does not open the
rest of the window. Treat the allocated port as public; prefer TLS
passthrough (backend certs) or terminate (`--auto-tls`). The platform's own
Postgres enables `ssl=on` with a cluster-generated certificate; in-cluster
`sslmode=disable` clients of it still work. The Postgres instances of the
plugin refuse clients without TLS.

The flynn-host HTTP API (`:1113`) uses `FLYNN_HOST_AUTH_KEY` (the `Auth-Key`
header or HTTP Basic password). Bootstrap writes one cluster-wide key to
`/etc/flynn/host.json` (mode `0600`) via `POST /host/auth-key` and restarts
the daemon. After that, host-to-host update pulls and the `flynn-host` CLI
present the same key.

When no key is configured (fresh host, missing `host.json`, or before
bootstrap) the API **fails closed**, with these exceptions:

* `GET /host/status` stays unauthenticated (health checks and bootstrap host
  discovery). Before a key is configured the body is the full status, so
  bootstrap can read the host id, URL, and discoverd address without sending
  a secret to a discovery URL. After the key is set, a request that does not
  present it is liveness only: host id, advertised URL, version, flags, and
  `auth`. The discoverd job id and address, and the flannel job id and overlay
  subnet, are returned only when the request presents `FLYNN_HOST_AUTH_KEY`.
* `POST /host/auth-key` on a host with no key is accepted from **this host**
  (loopback, a Unix socket, or a local interface IP), or from a peer that
  sends the host's one-time join token (`join_token` in the body; set with
  `flynn-host init --join-token` or `FLYNN_HOST_JOIN_TOKEN`). Multi-node
  bootstrap runs `configure-host-auth` on one coordinator and must reach
  every host's `:1113`, so every host gets the same join token at install.
  A host with no key and no join token answers a remote claim with `403`;
  a wrong token is `401`. The host deletes the token from `host.json` and
  from its environment once a key is set, so it cannot be replayed. The
  claim may write only `FLYNN_HOST_AUTH_KEY`, `DISCOVERD_AUTH_KEY`,
  `AUTH_KEY`, `CONTROLLER_KEY`, and `DISCOVERD` into `host.json`; any other
  env key is `400`, so a caller cannot inject `LD_PRELOAD` or `PATH` into the
  root daemon. Claims are serialized, so two racing claims cannot both win.
* Every other method is `401` unless the client is on **this host**: TCP
  loopback (`127.0.0.0/8` or `::1`), a **Unix domain socket**, or a **local
  interface IP**. `flynn-host` often listens on `--listen-ip` rather than
  `127.0.0.1`; discoverd, flannel, and the image builder notify that address
  from the same machine. Job, volume, and update APIs stay closed to other
  hosts on the subnet.

After a key is set, loopback is not a bypass; the request must present
`authKey`. Forwarded headers (`X-Forwarded-For`, `X-Real-IP`) are ignored.
The per-IP limit (100 requests a minute) is always on. Requests that
present the key, and requests from this host while it has no key, are not
counted. A host that got its key in-process (not under systemd) is limited
the same way as one that started with it.

The cluster status app (`status.$CLUSTER_DOMAIN`) uses a separate
`AUTH_KEY`. Private overlay, loopback, and RFC1918 TCP peers may skip
the key so in-cluster health checks work. `X-Forwarded-For` is trusted
only when that TCP peer is already private (Flynn's router). A public
socket with a forged private `X-Forwarded-For` still requires the key.

`flynn-host init` does **not** generate a unique per-host key. A random key
at init would desynchronize multi-node bootstrap, which installs one shared
secret. If `FLYNN_HOST_AUTH_KEY` is already in the environment, init persists
it into `host.json`. Joining hosts should set that cluster key before the
daemon listens. Bootstrap still prefers `127.0.0.1` when configuring the
local host (faster); remote peers use the advertised address and the join
token. Bootstrap configures remote hosts first and its own host last, so a
run that fails on a remote host keeps the coordinator's token for a retry.
See [Manual installation — Join token](installation/manual.md#join-token-multi-node).

Access to the controller is available via HTTPS over port 443, and
a randomly generated bearer token is used for authentication. Cluster
administrator access is the install key (`ClusterKey`, on hosts and system
jobs), a user JWT with scope `cluster:admin`, or scope `*`. A JWT with empty scopes and
empty app grants is not an administrator; it has no controller access.
For a token that names a controller user (a `flynn login` token, a dashboard
session token, or a personal access token), admin comes only from that
user's `cluster_admin` flag. The controller drops `cluster:admin` and `*` from
the token and adds `cluster:admin` back when the user is an admin, so a
demoted admin loses admin at once, before the login token expires. When the
user is deleted, their tokens get `401` at once. That does not hold for a person
who signs in to the dashboard with SSO and has no user in the controller: the
controller does not know them, so a token that the dashboard gave them is good
until it expires, for up to 55 minutes. When the controller cannot read
its database, it answers `503`: the credential may be valid, so try again.
The git server (`git push` and `git fetch`), tarreceive (`flynn docker:push`)
and the blobstore ask the controller about the token of an admin on every
request, so the same holds there. tarreceive also asks about every user who is no
admin (see [The images of an app](#the-images-of-an-app)). They answer `503` when
the controller cannot say.
The gRPC API (`StreamApps` and the other controller RPCs, including
grpc-web) checks the user row the same way on every call: a demoted admin
gets `PermissionDenied`, a disabled or suspended user or account gets
`PermissionDenied` ("this account is suspended"), and a login token signed
before a password change, or of a deleted user, gets `Unauthenticated`. gRPC
does not accept personal access tokens.

An open stream is checked again every 15 seconds: the gRPC streams, the HTTP
event streams (`/events`, `/formations`, `/volumes`, `/sinks`,
`/managed-certificates`) and a followed app log. It ends when the same user
could not open it any more: the user was demoted, suspended, disabled or
deleted, lost their role on the app, changed their password or revoked the
personal access token. The scopes and app roles that are signed into a login
token count until it expires. After that the stream goes on only while the user
has the access in the controller. A role that only the dashboard knows is no
such access: that stream ends, and the user opens it again with a new token,
unless the role was taken away. A gRPC stream ends with the status that a new
call would get, an event stream with an `error` event. `flynn log -f` prints
that the log stopped and exits with status 1.

These checks run one at a time in each controller process and give up on a
query after 2 seconds, so they never use more than one database connection. A
stream does not end while the database does not answer, and with thousands of
open streams a check can come later than after 15 seconds. A deployment that
`CreateDeployment` has started runs to its end.

The same check is made for an attached one-off job: `flynn run`, the console of the
dashboard and a plugin command such as `flynn pg:psql`. When a new run would be
refused, the job is stopped (`SIGTERM`, then `SIGKILL`), and the command prints why and
exits with status 1. A run that a cluster admin started ends when they are none any
more, because its job may have got what only an admin gets. That the login token
expires ends no run. When the user had the access in the controller at the start, only
that counts, whatever roles the token has. A person who has no user in the controller
(SSO only), or a role that only the dashboard knows, is another case: the controller
cannot see that such an access was taken away, so that run goes on until it ends or
its user is disabled in the controller. A detached job (`flynn run -d`) and the other
jobs of the app go on in any case.

Personal access tokens (`POST /tokens`, `flynn token:create`) accept only the
scope `user` (or none). `cluster:admin`, `*`, `account:quota`, `acme:issue`,
`build:artifacts`, `gitreceive:build`, and any other scope get `400`. A token
acts as its user: an admin's token is admin while the user is an admin, and a
tenant's token reaches the tenant's apps. On authentication a stored row keeps
only allowlisted scopes, and controller migration 92 clears every other scope
from existing rows.

Every personal access token expires. A token created with no `expires_at`
(including `flynn-host user:token`) expires after 90 days, and `POST /tokens`
refuses an `expires_at` more than 365 days away, or one in the past, with
`400`. Set `PAT_DEFAULT_LIFETIME` and `PAT_MAX_LIFETIME` on the controller app
to change them (`flynn -a controller env:set PAT_MAX_LIFETIME=30d`; days such
as `30d` or a Go duration such as `720h`). A default longer than the maximum is
cut to the maximum. `0` or `none` turns a limit off on a `self_hosted` cluster
only: a hosted cluster with no maximum still uses 365 days. A value that does
not parse is logged and the built-in value is used. Controller migration 98
gives every live token that had no expiry, or one more than 365 days out, an
expiry 365 days after the upgrade. A token is still revoked at once by
`flynn token:revoke`, a password change, or disabling the user.

A GitHub deploy (`flynn github:deploy`, the dashboard, auto-deploy) gives the
build job a GitHub App token that can only read that one repository, in the
job's environment. The token is not in the clone URL, so it is not in the
release meta, the job's arguments or the audit log. The controller removes a
user and password from the `clone_url` of every new release. Versions before
schema 106 stored the URL with its token; the upgrade removes it from releases,
jobs and events. A GitHub App token stops working after one hour. If you ever
started taffy with a personal access token in the URL, revoke that token on
GitHub: readers of the app could see it, and backups made before the upgrade
still have it.

The TLS certificate used for communication is generated during installation
(self-signed). Operators should not pass `--insecure` or skip-verify to talk
to the controller, git, or dashboard:

1. **`flynn cluster:add`** stores a TLS pin in `~/.flynnrc` and writes the
   Flynn CA to `~/.flynn/ca-certs/<cluster>.pem`. The CLI verifies the pin;
   git uses `http.<git-url>.sslCAInfo` on that file. Print the CA with
   `flynn cluster:ca` if you need it in an OS or browser trust store.
2. **Let's Encrypt on system routes** (`flynn-host plugin:install letsencrypt`,
   `letsencrypt:configure`, `letsencrypt:enable-system-routes`) replaces the
   bootstrap cert with a publicly trusted certificate. Then run
   `flynn cluster:refresh --clear` so the CLI uses system CAs instead of the
   pin. Intra-cluster mTLS (discoverd, host APIs, appliances) still uses the
   Flynn CA.

Configure Let's Encrypt after bootstrap with
`flynn-host plugin:install letsencrypt`,
`flynn-host letsencrypt:configure --email=<you> --agree-tos` and
`flynn-host letsencrypt:enable-system-routes` so the dashboard and controller
present a trusted certificate; see [Apps — HTTPS](apps.md#https).
A cryptographic hash of the certificate is pinned as part of the CLI
configuration string to prevent man-in-the-middle attacks.

discoverd's HTTP API (`:1111`) requires `DISCOVERD_AUTH_KEY` (a 128-bit
secret generated at bootstrap, the same size as `CONTROLLER_KEY` /
`FLYNN_HOST_AUTH_KEY`). System jobs receive the key in their environment;
`flynn-host` persists it in `/etc/flynn/host.json` and injects it into
system-class containers. `flynn-host bootstrap --from-backup` writes that
key onto each host and restarts the daemon before starting discoverd, so
the host can register and `wait-hosts` can finish. The client sends it as an `Auth-Key` header
(or HTTP basic password). `POST /heartbeats` uses that same key. A missing
key is 401, and a discoverd proxy checks the key before it redirects.
`/ping` and `/.well-known/status` stay
unauthenticated so health checks work. Those responses omit `Discoverd-Peers`
and the raft index unless the request presents `DISCOVERD_AUTH_KEY`.
Authenticated clients still receive the peer list on those paths and on
`GET /raft/peers`. DNS on `:53` is unauthenticated
because user jobs need it. User and build jobs still cannot open
`:1111` (host iptables). Do not bind discoverd only to loopback; hosts
need peer HTTP.

The controller no longer publishes `AUTH_KEY` (the cluster admin key) in
discoverd instance metadata. `GET /services/controller/instances` does
not return that secret. System consumers (router, status, updater,
flynn-host CLI) read `CONTROLLER_KEY` or `AUTH_KEY` from their
environment (including `/etc/flynn/host.json` via the flynn-host CLI)
and only fall back to instance meta during mixed-version rolling
updates. If both are empty, `flynn-host` and the in-cluster updater read
`AUTH_KEY` / `CONTROLLER_KEY` from a running controller job so `volume:gc`,
volume/sirenia repair, and `POST /artifacts` during `flynn-host update` do
not 401. HTTP 401 is not retried as a transient error. When the key is
found on a job, `flynn-host` also writes it to `/etc/flynn/host.json`.

The controller limits authenticated requests per `web` process. JWTs and
personal access tokens are bucketed by user id, not by token signature
and not by client IP. Reminting a dashboard JWT does not reset the
budget. The install key has a separate, higher budget so router sync,
the scheduler, and git push keep working when a user is over theirs. A
`cluster:admin` user JWT stays on the user budget. Build tokens carry
`build:<owner>` (`user:<id>` as `build:<id>`, `org:<id>` as `build:org:<id>`)
so all builds for one owner share one budget that is separate from the
owner's own. Over the budget the response is HTTP 429
with `Retry-After` and JSON `retry: false`. The Go client retries
`retry: true` for ten seconds, which would multiply the load. gRPC,
including grpc-web, uses the same buckets and returns `ResourceExhausted`.
`GET /ping` is unlimited. Cluster-key `GET /.well-known/status` is
unlimited so a full cluster budget does not flap health. Login, OAuth,
the GitHub webhook, and `GET /ca-cert` are unlimited because they run
before authentication. There is no per-IP limit: external clients arrive
through the router. Hosted and self-hosted clusters use the same limits.

## Controller API authorization

Each controller HTTP route names who may call it where it is registered
(`registerRoutes` in `controller/controller.go`): cluster-only (the cluster
key or a `cluster:admin` token), any user or app credential (the read-only
cluster catalogs: hosts, providers, runtimes, availability), a user session, a
permission on the app in the path, or a public route with its reason
(`/ca-cert`, the OAuth login endpoints, `GET /cluster/region`, the GitHub
webhook). A service token (`account:quota`, `acme:issue`,
`gitreceive:build`) reaches only the routes that list its scope. The token of
a build job (`build:artifacts`) or of one app's event stream (`events:read`)
does not reach the catalogs or the routes of a user session either, whatever
user it names. `GET /events` and `GET /events/:id` are for that token and for users;
the handler decides which events they get (see
[events](#events-that-a-user-may-read)). A plugin job
token (`plugin:job`, see [Plugin CLI jobs](#plugin-cli-jobs)) reaches only the
plugin API proxy of its own app, and that proxy takes no other credential. A request
that no route serves is cluster-only: the cluster key gets the router's
404 and every other caller gets 403. A route cannot be registered without a
requirement, and `controller/testdata/route_authz.golden` records, for every
route and a matrix of callers, who gets through.

When a route's requirement refuses a token, the controller logs
`scoped token rejected`, with the `caller` (the user id, or the
label of a token without one), the token's scopes, the method and the path. The
scopes are empty for a `flynn login` or dashboard token. The token itself is
never logged.

### Events that a user may read

A user's login token or personal access token may read the events of one app
(`GET /events?app_id=<app>` and `GET /events/:id`), so that `flynn scale`,
`limit:set`, `release:rollback`, `docker:push`, `release:destroy` and
`apps:destroy` can say when they are done. Each type takes the permission on the
app that the route with the same data takes:

| `object_types` | Permission | Same as |
| --- | --- | --- |
| `job` | `app:jobs:read` | `GET /apps/:id/jobs` |
| `deployment` | `app:activity:read` | `GET /apps/:id/deployments` |
| `scale_request` | `app:scale:read` | `GET /apps/:id/formations` |
| `release_deletion` | `app:activity:read` | `GET /apps/:id/releases` |
| `app_deletion` | `app:read` | `GET /apps/:id` |

A `deployment` event also says why a deployment failed, which the list of
deployments does not. The deletion events say how many things were deleted, but
give no env, no keys and no files. When an app cannot be deleted because another
app of the same account still uses its database, the error names that app, here and
in `GET /apps/:id`. One request gives a user no more than the newest 10,000 stored
events of the app; ask for older ones with `before_id`. Without `object_types` the user
gets the types of this table that their role covers. A request for any other type
is HTTP 403 and names the ones they may read. System apps, apps of others and apps
that do not exist all get the same 403. The stream ends when the user loses the
app or a permission that it takes, as every open stream does. A stream that a
cluster admin opened ends when they are no cluster admin any more.

With a controller that does not have this yet, a newer `flynn` does the work and
then asks for the jobs or the deployments of the app until it is done.

### Log sinks of an app

A user with the role Manage or Admin (`app:sinks:write`, and `app:env:read` because
a log can show values of the env) can send the log of an app to a syslog server:
`flynn log-sink:add`, or `POST /apps/:id/sinks`. `GET` of the same path needs
`app:logs:read`, and `DELETE /apps/:id/sinks/:id` `app:sinks:write`. A build token can
only list. `/sinks`, the sinks of the cluster, stays for cluster admins.

Such a sink has the kind `app_syslog`. A host connects for it, from its own network, so
it does not trust the sink:

* **Lines.** It gets what the jobs of its app print from now on, and the lines of Flynn
  about these jobs. It gets no line of another app, of a platform app, of `slugrunner`
  or of `flynn-init`, and no older line from the log files.
* **Target.** The host connects only to a public IPv4 address. Private, loopback,
  link-local and shared (`100.64.0.0/10`) addresses and those of the metadata services
  are refused. So are the addresses of the hosts of the cluster, the networks of their
  jobs and what is in `FLYNN_JOB_EGRESS_DENY`. This is checked for the address that DNS
  gave, at each connection. While discoverd does not say which hosts there are, no new
  connection is made. An IPv6 target is refused.
* **Addresses that a host does not know.** A second public address of another host is not
  refused. The firewall of a host lets its peers in by the address that they come from, to
  every address and port, so a sink can connect there to ports that are closed to the
  internet. If your hosts have such addresses, add them to
  [`FLYNN_JOB_EGRESS_DENY`](production.html.md#job-egress-deny-list) on every host. The
  address of a load balancer in front of the cluster is not known either: there a sink is
  like any client in the internet, and the same setting refuses it.
* **Load.** An app can have five. A host keeps at most 512 KiB of lines for each, or
  32 KiB when all of them together have 64 MiB, and sends at most 1 MiB a second to
  each. More lines are dropped, and the target gets a line that says how many. No job,
  and no other sink, waits for a slow target. After a failure the host waits 10 seconds.
* **Secrets.** The prefix is plain text and no template, because a template can read the
  env of the job. No answer and no event for a user has the prefix again, and
  `flynn-host log-sink` does not print it. A URL with a login, a path or a query is
  refused. The database keeps the settings encrypted when the
  [stored secrets](#stored-secrets) are, and they are deleted with the sink. The event of
  its creation, which only cluster admins see in full, has them until
  [old events](production.html.md#old-events) are deleted.

`flynn log-sink:add` is refused while the account of the app is suspended.

A sink belongs to the app, like a route. It stays when the user who made it loses their
role or is deleted, and when the app is transferred: look at `flynn log-sink` then. It is
removed with the app.

A sink that a cluster admin makes for an app (`flynn log-sink:add` with the cluster key,
or `flynn-host log-sink:add --app`) has none of these limits, and users of the app do not
see it. A `flynn-host` from before this kind refuses it, so while a cluster is updated
the lines of jobs on an old host are not sent. It gets the sink within a minute after
its update.

### The images of an app

`flynn docker:push` and `flynn release:add` send a Docker image to tarreceive
(`images.$CLUSTER_DOMAIN`). It takes these callers:

* the cluster key and cluster admins, for every app,
* a build (`build:artifacts`), for its app,
* a user with `app:deploy` on the app, the right of `git push`. The request names
  the app by its ID (`?app=<id>`).

A login token names the user and no rights, and only the controller knows a
personal access token. So tarreceive asks the controller on every request what
the user may do (`GET /whoami/grants`) and answers `503` when it does not say. A
suspended user gets `403`, and the apps of a suspended account are not in the
answer.

tarreceive stores layers and registers images with the cluster key, and a host
reads layers with it. So what a build or a user sends is checked:

* The ID of a layer is the SHA-256 of its tar and nothing else, for every caller:
  it becomes a part of a blobstore URL.
* An image has one root file system of 1 to 127 layers, and tarreceive stored each
  of them for this app. The length and the hash come from what is stored and not
  from the request. `linux_capabilities` of an entrypoint are dropped. A manifest
  can have 1 MiB (16 MiB from an admin), and one user, or the builds of one app,
  register two images at a time.
* A user sends a tar and never a file system image: tarreceive makes the squashfs
  that a host mounts. Together the files may not have more bytes than the tar (a
  file with holes has a size and no bytes). On the disk they take more, as each file
  and directory takes whole blocks: tarreceive counts what it unpacks and stops at a
  limit. `trusted.*` attributes, which belong to the overlay file system of the host,
  are refused.
* No user keeps the others from pushing: one user sends two layers at a time, has one
  of them unpacked and gets at most half of the temp disk, and a client that sends a
  byte now and then, or a large layer too slowly to arrive within 4 hours, is cut off
  ([Production](production.html.md#what-the-layers-of-users-may-take)). Several
  accounts together can, for a while: users have half of the upload slots of a
  tarreceive instance, so with the default of 8 three accounts that send slowly can
  fill them for up to 4 hours, and then start again. Builds and admins still get a
  slot. When that happens, raise `MIN_UPLOAD_RATE` or suspend the accounts, which
  refuses their next upload.
* All of it counts toward the `APP_QUOTA` of the app.

An image that was sent does nothing yet. A release needs `app:env:write`.

An image has no owner, and everybody who ever had a role on an app has seen the
IDs of its images. So the controller checks each image that a caller other
than a cluster admin names in a release (`artifacts` and `processes.*.artifact`
of `POST /releases`) or in a one-off (`artifacts` of `POST /apps/:id/jobs`). It
must be one of these:

* an image of a release of this app that is not deleted, or of its current
  release,
* an image that a build, `flynn docker:push` or `flynn release:add` stored for
  this app. Its layers are in the store of the app, or in the old shared one
  (`/tarreceive/layers/`), which belongs to no app,
* the slugrunner, which runs the slugs,
* an image of a release of another app, when the caller has `app:activity:read`
  and `app:env:read` on that app (View and above). A pipeline promotion copies
  the image this way. A role with less cannot copy it, because who runs an image
  reads everything in it.

Before this change nothing was asked about the other app. A custom role that promotes
from an app, and has not both rights on it, gets `400` after the update. Give it
`app:activity:read` and `app:env:read` on the app that it copies from. View, Deploy,
Manage and Admin have both.

Every other ID is `400 validation_error` on `artifacts`, with the same words for an
image that does not exist. `processes.*.artifact` must also be one of the
`artifacts` of the release. The controller drops
`flynn-controller.build-placeholder` from the `meta` of a user's release: that mark
hides a release from the lists, and only a build has such releases. A build
cannot register an image with a `flynn.*` mark or with a `docker-receive.repository`,
which the [image allowlist](apps.md#cluster-policy) matches.

Who may read the env of an app (`app:env:read`) may also read the images of its
releases (`GET /artifacts/<id>`): what the image sets and the IDs of its layers.
`flynn docker:push` needs it to take the `ENV` of the last image out of the env of
the app. Every other ID gets the `403` of a call that the credential may not make,
also one that does not exist.

## Plugin CLI jobs

Plugin commands that start a job (`flynn redis:cli`, `redis:info`,
`pg:wait`, `<plugin>:maintenance`, dumps) run as one-off jobs on the caller's
app. The CLI names the plugin and, for a client tool, the attached resource;
the controller picks the release (the resource app's or the plugin app's
current one) and refuses a resource that is not that plugin's or not attached
to the app. A caller therefore never reads a system app's release, and a
tenant's plugin job never gets that release's env (`release_env` is honoured
only for a cluster admin), so it does not see the appliance key or the server
TLS key of its own instance.

A task that calls the plugin API (`/bin/flynn-*-api task ...` and owned
actions, for a plugin that sets `cli.job_token`) gets no shared key. The
controller mints a token for that one job when it creates it: scope
`plugin:job`, one grant on the app, no user id (it is never expanded into an
account), 30 minutes at most, and refused as soon as the job is down. It also
records who started the job: the user id (or that a cluster admin did) and
that user's fine permissions on this one app at that moment. Those never
become controller grants; the proxy passes them to the plugin. The
token reaches only `/apps/<its app>/plugin-api/...` (and
`/plugin-api-leader/...`, the same proxy aimed at the plugin API's discoverd
leader), which forwards to the
plugin with a signed caller identity naming the app and the job and no
controller key; the plugin acts only on resources attached to that app, and a
plugin without resources (scheduler, autoscale, github, `pipeline:promote`)
only on that app, with the starter's own permissions on it (an app grant of
`plugin:job` plus those permissions; `pipeline:promote` also checks each
target app against the starter, see the pipeline plugin). On the
network the job is a user job that may also resolve `controller.discoverd`
and open the controller over TCP; the plugin APIs, the blobstore and the other
system services stay dropped. A plugin API task never gets its release's env,
not even for a cluster admin: that release is the plugin app's, whose env holds
the plugin's `CONTROLLER_KEY`, and the job runs on a user's app. A plugin that
does not set `job_token` keeps the operator path for its API tasks (the CLI
reads the plugin release and copies its key and, with `release_env`, its whole
env into a job on the user's app), which a tenant's credential cannot do; the
CLI then says so.

Account-wide plugin commands (`pipeline:create`) have no user app to run on. For
a plugin that sets `cli.account_api` the CLI starts no job: it calls `POST
/plugin-api/<plugin>/cli` on the controller with the user's own credential. That
is a user-session route: it takes a user's login token or personal access token,
or a cluster admin's credential, and refuses the token of a plugin job, a build, an
event stream or a service, a token with app grants and no user, and a token whose
user was deleted. The
controller forwards the arguments to that one path of the plugin, with a signed
caller identity that holds what the token may do and no more, and without the
token or a controller key. The identity is good for these arguments and for one
use: a plugin refuses it the second time. An app that is not an installed plugin is
never called; only a cluster admin can mark an app as one. No user app may take
the discoverd name that the plugin is called by, and while an older app has it
no command is sent (see [Service names](plugins.md#service-names)). The router
drops `X-Flynn-Caller` from every request, so nobody outside the cluster can
present one. The plugin decides what the caller may see and change. The
controller's audit log has these calls as `plugin.command`. For a plugin
without `account_api` these commands run on the plugin's own app and stay
cluster-admin commands; a tenant uses the plugin's dashboard page.

## Browser login (OAuth authorize)

`GET /oauth/authorize` on `auth.<domain>` (used by `flynn login --oauth`)
only serves the registered client `flynn-cli`. `redirect_uri` must be the
out-of-band URN `urn:ietf:wg:oauth:2.0:oob` or plain `http` on a loopback
address (`127.0.0.1`, `[::1]`, `localhost`, any port and path) with no
userinfo or fragment. Anything else, including `https://` hosts and
look-alikes such as `http://127.0.0.1.example.com/`, is HTTP 400 with no
redirect and no code. A login session cookie (`flynn_oauth_session`,
SameSite=Lax, 12 hours) no longer issues a code by itself: the page shows
the signed-in email and the redirect target, and the code is issued only
after the user presses Continue. That POST is refused (HTTP 403) when the
browser marks it cross-site or same-site (`Sec-Fetch-Site`), when `Origin`
(or `Referer`, when there is no `Origin`) is another host, or when the request
says nothing of where it comes from, so an app on another subdomain of the
cluster domain cannot submit it. The dashboard's own `/oauth/authorize` applies
the same redirect rule and the same consent step: a dashboard session shows
the signed-in email and redirect target, and the code is issued only by a
POST of that page from the dashboard host.

`POST /oauth/token` with `grant_type=authorization_code`, on the controller
and on the dashboard, checks the code against the `redirect_uri`, the PKCE
`code_verifier` and the `client_id` it was issued for. A different
`client_id` is HTTP 400 `invalid_grant`, and the code cannot be used again.
`grant_type=refresh_token` checks the `client_id` that the refresh token was
issued for in the same way: a different one gets `invalid_grant`, and the
refresh token cannot be used again. A request with no `client_id` is still
accepted so older clients keep working; `flynn login` sends
`client_id=flynn-cli` at every step. A refresh token from a dashboard that did
not record its client yet is bound to the client that uses it next.
`grant_type=password` on the controller takes only `flynn-cli` and
`flynn-dashboard` as `client_id`; no `client_id` means `flynn-cli`. Any other one
is HTTP 400 `invalid_client`, whatever the password is.

## Sign-in attempts and password changes

Password sign-in (`POST /oauth/token` with `grant_type=password`, which
`flynn login` and the dashboard use, and the form on `POST
/oauth/authorize`) is throttled. All controller `web` processes count
together, in the controller database, so a restart gives nobody more attempts.
A process counts a failure for the others only when the password was checked.
Attempts that reach several processes at the same moment can therefore pass
together: with `web=4`, someone who keeps all four in step gets about four times
the budgets below. A wait is never longer than one refill.
While the database cannot be read or written, each process counts on its own.
The table (`login_limits`, controller migration 112) holds hashes that are keyed
with the controller key (the first one of `AUTH_KEY`), so whoever has only this
table cannot find out which emails and addresses are in it. A new first key
starts the counts again. Old rows are deleted. Only failed attempts
count; a correct password gives its attempt back, also when the user may not
sign in because their email is not verified. Four
budgets apply, each refilling at a steady rate, so a client that keeps
failing is slowed down but never locked out for good:

| Budget | Burst | Refill |
| --- | --- | --- |
| One account from one address | 5 failures | 1 per minute |
| One account from one address that is not known | 9 failures | 1 per 10 minutes |
| One account from all addresses | 20 failures | 1 per 2 minutes |
| One address, all accounts | 30 failures | 1 per 20 seconds |

An address is known when it signed in to the account in about the last 24 hours. It
skips the second and the third budget, so failures from other addresses cannot
keep the owner out from where they usually sign in. The second budget leaves
something of the third one for the owner at a new address: one attacker's address
cannot use it up, and up to four can do so only for the first hours. Someone
with more addresses, or with two and in step with several controller processes, can
still keep the owner out at a new address for as long as they go on. An IPv6
address counts as its /64 network. Unknown emails are counted the
same way as real ones, and the answer takes as long. Each controller process
checks at most four passwords at once (fewer on a machine with fewer CPUs), so
that many sign-ins together do not use up its memory; the others wait their
turn. A sign-in form of more than 64 KiB is refused. A request over a budget is HTTP 429 with
`Retry-After`; the token endpoint answers `{"error":"too_many_attempts"}`
and the authorize form shows the wait. The address is the last
`X-Forwarded-For` entry (the one the router appends) or the TCP peer. The
dashboard signs browser users in with the cluster key and forwards the
browser's address, so users behind the dashboard do not share one
address budget; a cluster-key caller that forwards no address is counted
per account only. Users behind one NAT share the address budget; raise it
with `flynn -a controller env:set CONTROLLER_LOGIN_IP_BURST=200`. The cluster
key, personal access tokens and service tokens never go through password
sign-in and are not affected. A caller inside the cluster that reaches the
controller directly can choose its `X-Forwarded-For`, so only the account
budgets hold against it.

Changing a user's password with `PATCH /users/:id` (the dashboard,
`flynn-host user:bootstrap-admin`) signs that user out everywhere: their
refresh tokens, authorization codes and `/oauth/authorize` sessions are
deleted, their personal access tokens are revoked, and login tokens signed
more than a second before the change are refused with HTTP 401 (the second
covers clock skew with the dashboard, which signs its own login tokens). This includes the session of
the person making the change; the CLI has to `flynn login` again. The
dashboard keeps its own session and mints new tokens, so a user who
changes their password there stays signed in to the dashboard. Setting the
password a user already has (the dashboard re-sends it when it syncs a
user) is not a change and revokes nothing. The `user.update` audit row
records `password_changed` and `credentials_revoked`.

Authorization codes and refresh tokens are single use: the controller
deletes a code as it reads it and replaces a refresh token by the new one in
one statement, so two concurrent requests with one code or one refresh token
cannot both succeed. When the controller cannot reach its database, it answers
503 `temporarily_unavailable` and the refresh token stays valid. If two `flynn` processes refresh at
the same moment, the one that loses picks up the tokens the other wrote to
`~/.flynn`. Expired codes, refresh tokens and sessions are deleted every
hour.

The controller database holds only the SHA-256 of each refresh token,
authorization code and `/oauth/authorize` session token, the same way it
holds personal access tokens, so none of those three can be read out of the
database or a cluster backup and used. Before controller migration 104 the
tables held the values themselves. Migration 104 deletes those rows, so a
value copied out of an older dump or backup no longer works on this cluster.
A CLI that signed in with `flynn login` is asked to sign in again once its
current login token runs out (within the hour), and a browser that was signed
in to `auth.<domain>` signs in again. Personal access tokens, the cluster key
and CLI logins issued by the dashboard are not affected. Login tokens (JWT
access tokens) are not stored at all.

This alone does not make a database dump or a cluster backup safe to share.
While the [stored secrets](#stored-secrets) are not encrypted, it still holds the
cluster key, the login token signing key and every app's environment in release
rows. The dashboard keeps its own sessions and refresh tokens in the same Postgres
cluster in both cases. Guard a backup like the cluster key. A backup taken before
migration 104 also holds the old refresh tokens, which work again if it is restored onto a release older than the migration.

## Stored secrets

The controller encrypts the secrets that it keeps in its database, and
`flynn-host backup` encrypts the whole backup file. A copy of the database, of
its volume or of a backup is then of no use without the secrets key of the
cluster.

**Who cannot read the encrypted secrets:** somebody who has a dump of the database, a backup, a
copy of the disk of the Postgres volume, or a login to the database that can only
read, and does not have the secrets key.

**Who still can:**

* Somebody who can write to the controller's database. They can add an access token
  for themselves and read every value over the API, which decrypts it. They can also
  turn the encryption off. Guard a login that can write to this database like the
  cluster key.
* Root on a host. The key is on each host, and an app gets its env in clear text.
* Whoever has the cluster key, or may read the env of an app over the API.

A new cluster is encrypted from the start. A cluster that is updated stays as it
was until you run `flynn-host secrets:enable`, because you have to save the key
first.

**What is encrypted:** the env of the releases, add-ons and builds, the keys of
certificates (also those of Let's Encrypt and of a domain migration), the Let's
Encrypt account key, the secrets of the GitHub App, the settings of log sinks
(their URLs can have a token), and the events that carry one of these. Each value
is AES-256-GCM with a nonce of its own, and is bound to its table, column and
row. A value that cannot be decrypted is an error, never an empty env. Sign-in
codes, sessions, refresh tokens and access tokens are only stored as hashes.

**What stays in clear text:**

* The env of a single process type (`processes.<type>.env` of a release). Put
  secrets into the env of the app.
* The output of jobs and of releases that the controller keeps, and the arguments
  of a job, with its events. Do not pass a password as an argument.
* A password inside the URL of a provider or of an image.
* The databases of the plugins on the platform Postgres, for example the mail
  password and the sign-in settings of the enterprise plugin. In a backup they are
  encrypted, because the whole file is.
* The job state on each host, which only root can read. A host needs it to start
  its jobs after a boot.
* Everything that was written before the encryption was turned on: old backups,
  old copies of the database, and for a time the WAL and dead rows of Postgres. If
  such a copy may be in the wrong hands, replace the secrets in it.

### The secrets key

The key is in `/etc/flynn/secrets-key` on every host (mode 0600, root). The
bootstrap makes it. Hosts send it to each other and to a host that joins, over
the host API with `FLYNN_HOST_AUTH_KEY`: who has that key, or can read the
traffic between the hosts, can get the secrets key too, as is the case for the
other keys of the cluster. The host API takes a key and never returns one.
`flynn-host` gives the key to the jobs of the controller as a file in memory
(`/run/flynn-secrets/keys`). It is not in their env, and no other job gets it,
also not an app of a user with the name `controller`.

Save the key away from the cluster, on the first day:

```text
sudo flynn-host secrets:export-key --file=/root/flynn-secrets-key
# copy the file to a safe place, for example a password manager, and delete it here
sudo flynn-host secrets:key-saved
```

Until `secrets:key-saved` is done, `flynn-host production:check`,
`flynn-host secrets:status` and `flynn-host backup` warn. Do not keep the key in
the same place as the backups.

Turn the encryption on for a cluster from an older version, after every host is
updated:

```text
sudo flynn-host secrets:enable              # makes the key, encrypts nothing yet
sudo flynn-host secrets:export-key --file=/root/flynn-secrets-key
sudo flynn-host secrets:enable --key-saved  # encrypts, and waits until all is done
sudo flynn-host secrets:status
```

An encrypted value cannot be compressed, so the tables with secrets can become about
three times as large. Most of that is the table of the events, which has the env of
an app again for each of its releases. Before it starts, `secrets:enable` says how
much the tables hold: look first if the volume of the platform's Postgres has the
room. Events are deleted after 90 days, or after the time that you set with
[`flynn-host event-retention`](production.html.md#old-events), and a shorter time
makes the table smaller before you start.

Nothing restarts, and the cluster works while the values are rewritten. The
command is refused while a controller of an older version is still connected to the
database, or when a running controller does not have the key. Once it is on, the
older version cannot be used on this database: its controller does not start and
says why, and it cannot write a secret in clear text. A worker of the older version
that is started alone does start, but every job of it that needs an env fails.
`flynn-host secrets:disable` writes clear text again. Run it before you go back to
an older version of Flynn, or restore a backup with one.

`flynn-host secrets:rotate` changes the key, for example when somebody who had it
leaves. It encrypts only the data keys again, which are a few rows. When a copy of
the database and the key may both be known, use `--data`: it makes a new data key
and rewrites every value. Then save the new key. A backup from before needs the
old key: keep each key as long as its backups.

A rotation deletes the old key from the hosts. When nobody has confirmed that it
is saved, the command stops before it changes anything and names the key. After a
restore of an older backup the hosts have two keys, that of the backup and their
newer one, and the backups made with the newer one need it. Save both
(`flynn-host secrets:export-key` writes all keys of the host), then run
`flynn-host secrets:rotate --key-saved`.

Run these commands on one host at a time. When two of them make a key at the same
time, both stop, and no value is encrypted with either key. Run the command again on
one host: its key counts, unless the database needs the key of another host, which
the error then names. A host that had a key of another cluster gets the key of this
one and keeps the other in `/etc/flynn/secrets-key.old-<key ID>`. Delete that file
when nothing needs it.

### A damaged value

A value that was changed or cut off in the database does not decrypt. Only the app
that it belongs to has a problem:

* The scheduler, the router, the firewall of the hosts and the Let's Encrypt
  service get everything else as before. They keep what they had of the damaged
  row: its jobs run on with their env, its route is served with its certificate,
  and its log sink gets the logs. They never use it without the secret. When the
  scheduler or a router starts new, it has nothing from before: it then starts no
  job of that release, or does not serve that route.
* Every request that asks for the app itself fails, and so does one for a whole list
  from somebody else, for example `flynn-host log-sink:list`. The log of the
  controller names the row.
* `flynn-host production:check` fails and names the table, the row and the app.

To repair it, write the encrypted value of the same row from an older copy of the
database back with `flynn-host pg:psql`, for example from a `flynn-host pg:dump`.
It opens as long as the data keys were not changed since
(`flynn-host secrets:rotate --data`), and only in its own row. The scheduler sees it
within a minute, and a router with its next start.

### When the key is lost

One host that works is enough: `flynn-host secrets:export-key` on it writes the
key. A host that was replaced gets it from the others within a minute.

When every host is gone and there is no copy of the key, a backup cannot be
opened. When the database is still there and the key is not, the controller does
not start. Then the env of the apps, the certificates and the keys of the
GitHub App and of Let's Encrypt are lost. There is no other way in.

## App catalog

`GET /apps` is scoped to the caller:

* **Cluster key / `cluster:admin`.** Default response omits platform
  and system (`flynn-system-app`) apps and keeps installed plugins
  (`flynn-plugin=true`). Pass `?all=true` (CLI: `flynn apps --all`) for
  the operator catalog, including bootstrap apps. `flynn-host`, plugin
  install, backup, and the updater use that full list. Treat the cluster
  key as superuser: it can still `GET /apps/:id` for system apps by name.
* **User token** (`UserID` set). Returns only apps the user owns or
  collaborates on. `?all=true` does not reveal other tenants' apps or
  platform apps.
* **App-scoped token** (dashboard grant, build token). `GET /apps` is
  `403`. The token may only `GET /apps/:id` for apps it was granted.

Grants are keyed by app id, never by name. A request that names the app in
the URL is resolved to its id before the grant check, and a lookup that
matches both an id and a name returns the id match. App names that look like
an app id are rejected, so an app cannot take another app's grants by
being named after its UUID.

Hosted and self-hosted clusters use the same list. `tenancy_mode` does
not change it. Omit `count` and the response is still one JSON array of
every app that caller can see. Pass `count` (at most 1000), `before`, and
`before_id` to opt into a page. Visibility is applied before the limit, so
a page shorter than `count` is the end. The next page uses the last row's
`created_at` and `id`. `?context=` is a hint and is not a filter. The CLI,
dashboard, backup, and updater walk pages. An old client that omits
`count` still receives one array.

`flynn cluster:add` after bootstrap does not store the cluster key. `flynn login`
creates a user session. A cluster-admin user listing `GET /apps` used to print
`gitreceive`, `router`, `blobstore`, `postgres`, and `controller`. That was
superuser listing, not a public catalog.

## Route and active job lists

`GET /routes` and `GET /active-jobs` are the same on a hosted cluster and a
self-hosted one. `tenancy_mode` does not change them.

Omit `count` and the response is one JSON array. Pass `count` (at most
1000), `before`, and `before_id` to opt into a page. A page shorter than
`count` is the end. There is no `next` link.

`GET /routes` for a user token includes only routes of apps that user owns
or collaborates on, and hides catalog-internal apps. The `acme:issue`
service token drops the owner filter and keeps the catalog filter. That filter runs
before the limit, and in the database: for a tenant's `GET /routes` and
`GET /apps`, paged or not, the database looks at the apps and routes of the
cluster and gives the controller only those that the tenant may see. The cluster
key, a nil internal caller, and a
cluster-admin token see every route, including system apps. That is
different from `GET /apps`, which hides bootstrap apps unless `?all=true`.
The router and the host firewall need those routes. Private keys are still
removed unless the caller may export them. The route cursor is
`created_at` plus `type/id` (`http/<uuid>` or `tcp/<uuid>`), newest first.
`GET /apps/:id/routes` stays one array.

`GET /active-jobs` stays cluster-admin only. It does not gain an app-owner
filter. The paged order is `created_at` then job `uuid`, not `updated_at`.
`updated_at` changes every time a job is stored, so a cursor on it would
skip jobs that are still up. An unpaged list stays ordered by
`updated_at`. For every token except the cluster key, `slugrunner` jobs
are omitted before the limit. `slugbuilder` and `dockerbuilder` stay.
A cluster-admin user token still hides `slugrunner`. The cluster key sees
them.

An old client that omits `count` still receives one array. A new client
that sees a first body longer than `count` treats it as the whole list.
A later page that repeats an id or ignores the cursor is an error. A
failed later page is an error and is not a partial list. The router, the
scheduler, and the host firewall depend on that: a partial read must not
delete routes, mark jobs down, or drop firewall exposes.

## Hosted custom domains

In `hosted` mode a route hostname outside the cluster domain needs a
verified domain for the app's owner account, either the exact name or a
parent. `self_hosted` does not check this. The rule covers the route
`domain` and a `managed_certificate_domain` that differs from it, on create
and on `PUT /apps/:id/routes/:type/:id` whenever the update changes either
value. An update keeps the route on the app in the URL: `parent_ref` in the
body is ignored. The flow is two API calls
(`flynn domain:claim` and `flynn domain:check` in the CLI):

1. `POST /domains/verify {"hostname":"example.com","owner_account":"user:<id>"}`
   returns a token and `txt_name` (`_flynn-verify.example.com`). The caller
   must be an admin of that account.
2. Publish the token as a TXT record at `txt_name`, then
   `POST /domains/verify/example.com/check`. The controller looks the record
   up itself, with a 5 second timeout, and marks the domain verified only
   when one TXT value equals the token.

A claim holds its hostname for 7 days from when that account first claimed
it. During that time a claim for the same name by another account (the
cluster key included) is `409` and the stored owner and token do not change.
After 7 days another account may replace a claim that is still unverified. A
verified claim is never replaced; it stays with its account until it is
deleted. The owner may claim an unverified name again at any time to get a new
token; that does not restart the 7 days. A claim of a verified name by its owner
changes nothing and answers with the token it has. With `"rotate": true`
(`flynn domain:claim --rotate`) it gets a new token and is unverified until that
one is checked. Before controller
migration 99 any account could overwrite an unverified claim and its token,
so it could keep the real owner from verifying. Migration 99 adds
`claimed_at`, set to the upgrade time for existing claims.

Keep the TXT record published after the check. The controller stores when
it last found the record (`checked_at`) and trusts a verification for 24
hours after that. A route create or hostname update that needs a verified
name whose last check is older looks the record up again: if the token is
still there `checked_at` moves and the route is allowed; if the lookup
answers without it (no record, NXDOMAIN, another value) the claim is
unverified, a `domain.unverify` audit row is written, and the route is
refused until the record is published and `flynn domain:check` runs again.
A lookup that fails (timeout, server error) refuses the route and leaves the
claim verified. A claim by another account on a verified name whose last
check is older than 24 hours looks the record up the same way first, so a
domain that expired or changed hands does not stay with the old account;
once it is unverified the 7-day hold above applies. Routes already added
under a name stay when it is unverified. Before controller migration 100 a
verification never lapsed; migration 100 adds `checked_at` and sets it to
`verified_at` for verified rows.

`GET /domains?owner_account=<account>` lists that account's claims
(hostname, owner, token, `txt_name`, `verified_at`, `claimed_at`,
`checked_at`) for an
admin of the account (`flynn domain:list`). Without `owner_account` only the
cluster key or a cluster admin may list, and gets every claim
(`flynn domain:list --all`). `DELETE /domains/<hostname>` removes a claim,
verified or not, for an admin of the owning account or the cluster key
(`flynn domain:remove`). Routes already added under a deleted name stay; new
routes under it need the name claimed and verified again. Claims and deletes
are written to the audit log (`domain.claim`, `domain.delete`, and
`domain.unverify` when a re-check no longer finds the record).

The claim is refused when the name is a single label, an IP address, a
wildcard, not a valid DNS name, a special-use name (`localhost`, `.local`,
`.internal`, `.test`, `.example`, `.invalid`, `.onion`, `.alt`, `.arpa`), or
itself a public suffix on the [Public Suffix List](https://publicsuffix.org/)
(`com`, `co.uk`, and private suffixes such as `github.io`). It is also
refused when the name is the cluster domain (`DEFAULT_ROUTE_DOMAIN` or the
`app_domain` override), a name under it, or a parent of it. `check` applies
the same rule again.

A `records` array in the `check` body is accepted from the cluster key only,
for operators and tests. Any other caller that sends `records` gets a
validation error and the domain stays unverified. Before controller
migration 93 the controller trusted those records from any caller, so a
tenant could "verify" `com` and route every `*.com` name not already taken.
Migration 93 clears `verified_at` on every stored domain, keeping the claim
and token, so each owner must publish the TXT record and run `check` again
before adding new routes under it. Existing routes are not removed. Route
checks also ignore any stored verified row that fails the claim rule above.

An app can pass an ACME HTTP-01 check, and so get a certificate of its own, for the hosts
of its own routes: the router sends `/.well-known/acme-challenge/` to the app when the
cluster's responder has no such token. The app serves those hosts anyway. A tenant cannot
get that path of another app's host, since only a cluster administrator can create a route
with a path. Certificates for hosts under the cluster's domain count toward the CA's limit
for that domain, whoever asks for them. Such a certificate stays valid until it expires (90
days at most from Let's Encrypt), also when the app is deleted and another account takes its
name. Only somebody who can redirect the traffic of that host can use it.

## Applications

Applications run in their own network namespace on the overlay. User jobs
cannot open connections to other user jobs or to internal Flynn services
(`controller`, `blobstore`, `postgres-api`, …). They may open only the
datastores that are attached to **their app**, by name and by IP address (see
[Attached datastores](#attached-datastores)), and only
on the database protocol ports (Postgres
5432, MariaDB 3306, MongoDB 27017, Redis 16379, Kafka 9092, ClickHouse
9440/8443, and Redis 6379 and ClickHouse 8123/9000 of an instance that still takes
connections without TLS). Every instance needs TLS for a connection from its next
maintenance on. Appliance admin HTTP on those same IPs (Postgres
5433, MariaDB 3307, MongoDB 27018, Redis 6380, Kafka 9095, ClickHouse
9090) is blocked from user jobs. Those admin APIs (`/backup`, `/stop`,
Kafka topic/group management, ClickHouse database management) require
the cluster controller key (HTTP basic or `Authorization: Bearer`).
`GET /.well-known/status` stays unauthenticated for health checks.
Each Postgres role can CONNECT only to its own database
(`PUBLIC` CONNECT is revoked), so a user job cannot open the controller,
router, or blobstore databases. Cross-app HTTP still works through routes you
add (the router). System jobs still reach other overlay addresses.
Data-plane engines (the database process, not the plugin `web` API) are not
host-trusted: they do not receive `FLYNN_HOST_AUTH_KEY`. They run code a
tenant can influence (SQL functions, ClickHouse `url()` and table engines,
Redis modules), so new connections from their overlay IPs are limited to
what replication and service discovery need:

- discoverd (`:1111`) on every cluster node and DNS (`:53`) on their own host;
- any port on another engine of the **same** datastore app (Postgres and
  MariaDB replication and sirenia status, MongoDB replica sets, ClickHouse
  interserver `:9010` and Keeper `:9281`/`:9234`, which have TLS and no login, and Kafka
  inter-broker `:9096` and KRaft `:9097`, which have TLS and a login. Older
  images have ClickHouse `:9009`/`:9181`/`:9234` and Kafka `:9093`/`:9094` without TLS);
- the authenticated data and admin ports of any engine (Postgres 5432/5433,
  MariaDB 3306/3307, Redis 6379/6380/16379, MongoDB 27017/27018, ClickHouse
  8443/9440/9090 and 8123/9000 as above, Kafka 9092/9095): a plugin follower is its own
  app and replicates from its primary's app. Each of these needs a password,
  a client certificate or a key. An engine that Flynn does not know is open to
  other engines on its client port (`flynn-net-data-port`, see below) and on no
  other port. The platform Postgres (the controller,
  router and blobstore databases) is the exception: only its own peers may
  open it.

Everything else is dropped (except that a plugin CLI job with a job token
may open the controller, see [Plugin CLI jobs](#plugin-cli-jobs)): the
controller, blobstore, gitreceive,
tarreceive, logaggregator, status, plugin APIs and every other system job,
user jobs, overlay IPs in no set, and on the node underlay the router API
(`:5000`), the router listeners (`:80`/`:443`), SSH, the host API and
flannel. The internet stays open. The overlay is IPv4 only: flynn-host drops every IPv6 packet from
a job to other jobs and to the host (`ip6tables -S`), because the kernel gives each job a
link-local address. One-off jobs in a datastore app (the
cluster backup's `pg_dumpall`, plugin `maintenance` and backup tasks) are
system class on the network because they call the controller and
blobstore; like the engines, they are not host-trusted and keep only the
user-job capabilities. `/data` stays mounted.

Discoverd DNS answers a user job only for `leader.<service>.discoverd` names
of datastores attached to its app, and a plugin CLI job with a job token also
for `controller.discoverd`. The list comes from the controller's
resource records (`addons:create`, `addons:attach`), which only a
provider or the cluster key can write, and the controller and scheduler
stamp it on each job as the reserved `flynn-controller.discoverd_allow`
metadata. Release env, `flynn env:set` and `flynn run -e` values are not
read, so setting `X=leader.redis-other.discoverd` does not let a job resolve
another app's datastore. The engine of a plugin that Flynn does not know has no
name form that Flynn could check. The controller stamps such a name only as
`flynn-controller.discoverd_engines`, and only if the app of this name has
`flynn-system-app` and `flynn-datastore`, which only the cluster key can set.
Discoverd answers it only if the leader's address is that of an engine in
`flynn-net-data` other than the platform Postgres. The name of a platform service
in a provision response is dropped; `postgres` is kept only for the platform's own
provider and for a provider with the name `postgres`. A formation job keeps the list that it
got at its start. `flynn addons:attach` and `addons:detach` change the env and so deploy new
jobs. After an attach or a detach over the API alone, a job that starts later, also one
that restarts after a crash, gets the new list within about a minute. The jobs that run
keep the old one: deploy or restart them after a detach. One-off jobs read the current
list. A job that starts without the stamp opens and resolves no datastore. A job that ran
through an update from a version without the stamp (v20261114.0 and older) keeps the list
read from its env until it restarts. When such a job crashes while the update still runs,
it can come back without its datastore: deploy its app after the update.

Discoverd DNS does not treat an unknown overlay address as a system job. A
query from an overlay IP that is in none of the `flynn-net-*` sets below gets
the answer for a user job with no attached datastores (`NXDOMAIN` for every
`*.discoverd` name), with two exceptions. If the IP belongs to the host that
runs this discoverd, discoverd asks that flynn-host which job has the IP
(`GET /host/netpolicy/ips/:ip`, host-key authenticated) and answers as it would
once the job's registration arrives: a user job gets its own allowlist, and a
system, datastore or build job gets full answers. A job registers before it
starts, but the local discoverd can apply the registration a few milliseconds
after the job's first query, and a failed registration is retried only every
15 seconds; the host lookup covers both. The host's own bridge address, which
host-network jobs query from, and any address outside the overlay are system
clients. If flynn-host does not answer within a second, the query fails
closed. While flynn-host is stopped (its port refuses connections), nothing can start a job
on the host. A job then gets the answers for the newest registration of its address, or for
what flynn-host said last about the address if that is newer. discoverd remembers a
registration that expired, not one that flynn-host ended.

### Attached datastores

The firewall holds user jobs to the same list as discoverd DNS. Each flynn-host keeps the
ipset `flynn-net-user-data` with pairs of addresses: a user job of this host, and an engine
that is attached to its app. A new connection to any other engine is dropped, also when the
job knows the address, and also to the platform Postgres.

- An add-on opens every node of its instance on its client ports: the drivers of Kafka,
  ClickHouse and MongoDB find the members by address. A follower is an instance of its own
  and must be attached to be open.
- `flynn run`, release commands, scheduled tasks and plugin commands such as `flynn pg:psql`
  are user jobs of the app and have the same list. A build has no list, and the firewall
  opens no datastore to it.
  Backups, metrics, the plugin APIs and the controller are system jobs, which this does not
  limit. A job with host networking is always a system job.
- After a failover, a scale or a restart of an engine, the pairs change as soon as
  flynn-host learns the new address from discoverd, at the latest after 15 seconds. The new
  primary is open under the name of the old one.
- An attached add-on is open to the jobs that start after that, and a detached one is closed
  to them. `flynn addons:attach` and `addons:detach` deploy such jobs. After a change over the
  API alone, the jobs that run keep what they had at their start: deploy or restart the app.
- The firewall looks at new connections. One that is open stays until one side closes it,
  or the job ends.
- `flynn addons:expose` opens a datastore to everybody on one port of the router, see
  [Databases](databases.html.md#external-tls-access). Every user and build job can open that
  port too, on every node, about 15 seconds after the command. The address of the engine
  stays closed. Engines cannot open it.

flynn-host publishes the services that an engine serves with its registration, signed with the
host API key: the name of its app, the instance in its env, and the name that it took over in
a failover (`*_SERVICE_ALIAS`). No engine can add itself to another app, or open the engine of
another one. A registration without them, or with a wrong signature, counts as one from a
flynn-host before them, and its engine is open as described below. An engine can write such a
registration over that of another one. A host that has seen the right one keeps to it. One that
has just started has not, until the flynn-host of the engine has written it again, within 15
seconds.

Each host checks its own user jobs, and lets the user jobs of other hosts through to its
engines on the client ports. So during a rolling `flynn-host update`:

- the jobs on a host that is not updated yet can open every engine, as before;
- an engine on a host that is not updated yet is open to every user job;
- jobs that run on are not cut off. The old rules go only when flynn-host has filled the new
  set. A job from a controller before the stamp keeps the list that is read from its env.

When every host is updated, a user job can connect only to what is attached to its app. While flynn-host is stopped the
kernel keeps the set. When discoverd does not answer, flynn-host keeps the engines that it knew.

The controller refuses to delete an app while another app still points at
it (a consumer's `REDIS_URL`, a follower's `FLYNN_REDIS_LEADER`). Release env
is tenant input, so only an app of the same owner account, or one attached
to a resource whose env names the datastore, can hold back that delete. A
datastore that a plugin created has no owner: then the accounts of its add-ons
and of the apps attached to them count. After a failover, an app that has the
name of the first primary counts for the primary that now serves that name.
Another tenant setting `X=redis-harbor-48291` in its own env does not block
your `addons:destroy` or `flynn delete`. The check reads every app's owner,
current release env and attachments in one database query.

These rules match ipsets that hold the overlay IPs of each job class
(`flynn-net-user`, `flynn-net-build`, `flynn-net-data`, `flynn-net-sys`), the
cluster node IPs (`flynn-net-nodes`), the ports of the live TCP routes
(`flynn-net-route-port`), which user and build jobs can open on the nodes, two per-service
sets that flynn-host fills from discoverd: `flynn-net-build-svc` (the controller, blobstore and
tarreceive instances) and `flynn-net-logagg` (the logaggregator instances),
and four datastore sets: `flynn-net-user-data` ([above](#attached-datastores)),
`flynn-net-data-peer`, a `hash:net,net` set of
(source, destination) pairs of datastore engines of the same app,
`flynn-net-data-sys`, the platform Postgres engines, and `flynn-net-data-port`, a
`hash:ip,port` set of the client ports of engines that Flynn does not know. The user
jobs of an app with the add-on and other engines can open a port in this set. It has only the TCP ports that an engine
registers for the service with the name of its app, so an admin port under
another service name stays closed. The six engines are never in it.

When an engine ends, its flynn-host signs that in the registration before it removes it,
and the other hosts take the address out of these sets at once. A registration that ends
without that says nothing about the engine: while the flynn-host of a node is stopped,
starts again or hangs, its engines run on, no follower is promoted for that, and their
registrations end after 5 to 11 seconds, before or after the one of flynn-host itself. So the
other hosts keep these engines in `flynn-net-data`, `flynn-net-data-peer` and
`flynn-net-data-port`, and the jobs of attached apps on other nodes can still open connections to these
databases. An engine leaves the sets when its flynn-host has been registered for 30 seconds
without it, or a minute after flannel gives the network of the node back, which it does
about 40 seconds after the whole node is gone. The first rule is also for an engine whose
signed end did not arrive: its flynn-host is from before that or did not reach discoverd, or
the other host was just connecting to discoverd again. Its address then stays in the sets for
up to a minute. A new job gets the address of an ended one after two minutes, or earlier when
the node has no other address left. A flynn-host that itself starts while the other one is
away does not know its engines, and drops new connections to them until the other one is
back. Only the newest registration of an address with a valid signature is kept, so a cluster
without a host API key keeps none.

A user, build or engine job whose IP cannot be added to its set does not start. A job
that ran on while flynn-host was away is tried again for a minute and then stopped; if
that fails, both are tried again until the job is isolated or gone. The platform Postgres
is only logged.

Every engine has the discoverd key and can write any registration, also with the
address of another job or over the registration of another engine. So flynn-host
signs what it registers for an engine (address, app, whether it is the platform
Postgres, client ports, and since when it has the address) with the host API key,
which no engine has. The other hosts believe the newest signed registration that
they see for an address before any other. They ignore client ports without a valid
signature. The services that the engine serves have a signature of their own. An
app without one still counts while no signed registration has the address, because a
flynn-host from before the signature does not sign; flynn-host logs each such
registration once (`is not signed by a flynn-host`). During a rolling
`flynn-host update` this is normal. After it, an engine that is still in the log
wrote over its registration, or its host has another host API key. Until a later
release requires the signature, such an engine is still paired with the engines of
the app that it names. A signature does not expire: discoverd has one registration for
an address and port, so an engine that kept an old signed one can write it over the
live one. The flynn-host of the engine sees that and writes its registration again within 15
seconds. An end that is older than the engine does not count. flynn-host also keeps an address outside the overlay out of `flynn-net-data`, so an engine cannot
open a node. If a job of another class has an address in `flynn-net-data`, user jobs
and engines cannot connect to it, and a user job still gets only client ports.

- After a change of the host API key, the hosts sign again within 15 seconds. Until
  then other hosts keep the client ports in `flynn-net-data-port` closed.
- During a rolling update, the client port of an engine on an old host is closed on
  the hosts that are updated already, until its own host is updated too.
- Who knows a signed registration can try host API keys against it offline. The key
  that Flynn generates is random. If you choose your own, make it long and random.

flynn-host publishes each engine's app id (and whether it is the platform Postgres) and
client ports and services in its `flynn-net-data` registration and rebuilds the four sets on
every change of that service and every 15 seconds; a failed lookup
keeps the previous contents. A registration from a flynn-host that predates
the app id (during a rolling `flynn-host update`) is paired with every
engine until its host re-registers it. flynn-host adds a job's IP when it
starts the job and learns other hosts' jobs from discoverd. A finished job's IP
is not given to another job until its veth is off the bridge and two minutes
have passed, so traffic still addressed to the old job is not matched to a
new job's set (see [architecture](architecture.html.md#flannel)). A user or build
job does not start when its IP cannot be added to its set, because a job
outside the set would match no isolation rule. A failed discoverd
registration is retried every 15 seconds. The 15-second resync rebuilds each
set without emptying it: `ipset restore` fills a temporary set and swaps it
with the live set in one kernel operation, so a packet sees either the old or
the new contents and isolation never switches off during a resync.

User, build and datastore jobs cannot open connections to `169.254.0.0/16`,
the link-local range that holds the cloud instance metadata service and the
node's instance credentials. Operators can deny more ranges with
`FLYNN_JOB_EGRESS_DENY`. Datastore engines are covered because a tenant can
make an engine dial an address (ClickHouse `URL`, `S3` and `MySQL` table
engines, database extensions); engines need nothing outside the cluster, and
backups and dumps run as system-class jobs and in the blobstore, which the
list does not cover. For engines the deny rule skips cluster node IPs, which
the datastore rules above already limit to discoverd, so an operator range that
holds the nodes does not cut engines off from discoverd. See
[Production — Job egress deny list](production.html.md#job-egress-deny-list).

Submodules of a `git push` are fetched by the gitreceive pre-receive hook,
which runs as root in the system gitreceive job, not in the build job. The
URL comes from the pushed `.gitmodules`, so the hook treats it as tenant
input: only `https` to hosts whose every address is public (git is pinned to
the checked addresses and does not follow redirects), and `ssh` only for apps
in `SSH_CLIENT_KEY_APPS`. Local paths, `file://`, `*.discoverd`, other
schemes, option-looking URLs and private, overlay and loopback addresses are
refused before anything is contacted. Each fetch is depth 1, time limited and
file size limited. gitreceive drops the cluster SSH client key from its
environment when `SSH_CLIENT_KEY_APPS` is unset. For an opted-in app's
submodule it writes the key to a mode 0600 file in a private tmpfs directory
for that fetch only, removes it afterwards, and passes it to ssh with
`IdentitiesOnly`, `BatchMode` and strict host key checking against
`SSH_CLIENT_HOSTS` (no accept-new). A missing ssh client, key or host key
fails the push with a message naming what is missing, before ssh runs. See [Apps — Git submodules](apps.md#git-submodules).

Build jobs (slugbuilder / dockerbuilder) are a separate overlay class. They
run tenant code (`bin/compile`, custom buildpacks, Dockerfile `RUN`), so on
the overlay they may open only the services a build needs: the controller,
blobstore and tarreceive (`flynn-net-build-svc`). Every other overlay address
is dropped for new connections from a build job: logaggregator, the system
Postgres, every tenant datastore (data and admin ports), other system jobs,
user jobs, and overlay IPs not yet in any set. Build jobs also cannot reach the
host control plane or the node underlay (which holds the router API), except for the ports of
TCP routes. The
internet stays open for buildpack downloads. A set rebuilds on every
instance change of its services and every 15 seconds; a failed discoverd
lookup keeps the previous contents. `flynn-host overlay:set` moves the build
and datastore drops to the new overlay with the user drop.

These rules go by the source address of a packet, and BuildKit needs network capabilities
(`CAP_NET_RAW`, `CAP_NET_ADMIN`) in a build job. So flynn-host ties the network interface of
every job to the MAC and IPv4 address that the job got, before anything of the job runs: the
kernel drops IPv4 and ARP packets of a job with another sender, and everything that is
neither (IPv6, frames with a VLAN tag). The filters are on the host side of the interface
(`tc filter show dev <veth> ingress`), where a job cannot change them, and need the kernel
modules `sch_ingress`, `cls_u32` and `act_gact`. Without them a build job does not start.
Behind that, a new connection from the jobs of a host whose source is in none of the class
sets is dropped. A host that starts with `--enable-dhcp` has virtual machines in its system
jobs and does neither for these jobs.

A host with an older flynn-host has no such filters. Until every host is updated, a build on
an old one can still send with the address of another job.

The logaggregator API (`/log/:app`, `/snapshot`, `/cursors`) serves every
app's buffered logs, and the router API (`/events`, `/metrics`, `/debug`)
lists every route and backend address. Both require the cluster key
(`CONTROLLER_KEY` or an `AUTH_KEY` entry, as HTTP Basic password or Bearer);
only `/.well-known/status` is public, and a release with no key refuses every
other request. The controller, the scheduler and logaggregator itself send the
key from their env; flynn-host sends the key of a controller or logaggregator
job on the host, or one it looks up from the cluster. The logaggregator syslog
port has no authentication, so it is reachable only from hosts and platform
jobs (gitreceive ships push progress there): user and build jobs are covered
by their overlay drops, and so are datastore engines. A malformed frame on
that port (a zero, negative or oversized MSG-LEN) closes only the sending connection, and a truncated
RFC5424 header is a parse error, not a crash. Blobstore HTTP
requires the cluster `AUTH_KEY` / `CONTROLLER_KEY` (Basic or Bearer) for
object GET/PUT/DELETE. `/.well-known/status` and `HEAD /` stay
unauthenticated so bootstrap and health checks work. Per-app
build cache URLs carry query tokens that the blobstore verifies server-side.
Each token is an HMAC-SHA256 over `appID|object|operation|exp`, keyed by a
subkey derived from the cluster key with HKDF, and it stops working at `exp`
(two hours after the build starts). `BUILD_CACHE_URL` can only read
(`GET`/`HEAD`) and `BUILD_CACHE_PUT_URL` can only write (`PUT`); each is valid
only for that app's `-cache.tgz` or `-docker-cache.tgz` object, as named in the
token. The slugbuilder script does the cache download and upload as root and
unsets both URLs before any buildpack runs, so buildpack code never sees them. The
app's `.slugignore` is applied by the unprivileged build user, never as root,
and only to paths inside the build directory (`..` patterns and symlink escapes
are skipped). Image layers are unpacked confined to their directory
(EDGE-106) by tarreceive (as root, one directory per upload). The CLI for
`flynn docker:push` and dockerbuilder unpack no layer: they apply the same
rules to a list of the names in memory (EDGE-107). Each path in a layer is
resolved inside that directory the way the kernel resolves it in the
container: an absolute symlink target starts again
at the image root and `..` stops there (`openat2` with `RESOLVE_IN_ROOT` on
Linux 5.6 and later, an `O_NOFOLLOW` walk one directory at a time
elsewhere). So a layer cannot create, write, hardlink, chmod, chown or
mknod anything outside the directory, for example in another upload's
directory on tarreceive. Symlinks themselves are
kept, since images rely on them; an entry replaces an existing symlink
rather than writing through it. A scoped
`build:artifacts` token (the same one create-artifact uses for the
controller) may GET/HEAD/PUT only its own app's objects:
`/slugs/apps/<app-id>/layers/`, `/slugs/apps/<app-id>/images/`, and
`/tarreceive/apps/<app-id>/images/`. Another app's prefix and the older
shared `/slugs/layers/`, `/slugs/images/`, and `/tarreceive/` directories
are cluster-key only, so a compile for one app cannot read or replace
another app's slug. The scheduler sets `FLYNN_APP_ID` on the compile so the
builders know which prefix to use. Layer and image objects are named by the
hash of their content, so a scoped token cannot PUT over one that already
exists: the blobstore answers `409` without writing, and the builders treat
that as already uploaded. tarreceive likewise keeps a layer whose config is
already stored instead of rebuilding it. When a build token registers an
artifact (`POST /artifacts`), the controller checks every URL a host would
fetch for it (the manifest URI, the layer URL template, each layer's URL,
and any `layer_url.*` override). Each must be a plain
`http://blobstore.discoverd` URL in the app's own prefix or the shared
tarreceive layer store, because hosts fetch layers with the cluster key.
A host adds that key only to requests for `blobstore.discoverd`, and not to
one it reaches by following a redirect from another host, so an artifact URL
elsewhere that redirects to the blobstore gets `401`; a redirect out of the
blobstore (to a signed S3 or GCS URL) does not carry the key either.
The cluster key is not limited. Neither a cache
token nor a build token may send `Blobstore-Copy-From` (the copy source is not
authorized separately, so it would read any object); such a PUT is `403`. Only
the cluster key or a cluster-admin token may copy.

The controller mints a scoped `build:artifacts` token when a compile is
about to start, and the scheduler mounts it at `/run/secrets/controller_token`.
The token is not stored on the job row and is not minted when the pending
row is created, so time spent waiting for a host does not consume its
lifetime. The lifetime is the build timeout, at most 30 minutes. The
token's user id is `build:<owner>`, a rate-limit identity only, so builds
for one owner share one controller budget. An app with no owner uses
`created_by`. Neither compile credential (`build:artifacts`,
`gitreceive:build`) is the owner: the controller does not expand it into
the owner's other apps or `cluster:admin`, and it cannot call user-session
routes such as `POST /tokens` (personal access tokens), `GET /whoami`, or
collaborator and transfer routes. It keeps the one `app:write` grant it was
minted with. Gitreceive
and taffy do not put `CONTROLLER_KEY` in slugbuilder or dockerbuilder
environment (that key would otherwise remain in the container config and
`/proc` environ). A controller without `ACCESS_TOKEN_SIGNING_KEY` rejects
the build before a job is inserted.
`build.sh` still relocates a leftover `CONTROLLER_KEY` to
`/run/secrets/controller_key` and unsets the env if one is present.

The dashboard reads controller events with scope `events:read`, not the
cluster key, when it has `ACCESS_TOKEN_PRIVATE_KEY`. The token grants
`events:read` on one app. It is not `cluster:admin`, it does not set the
cluster-key flag, and it does not expand to `app:env:read`, so release,
`app_release`, `resource`, `resource_deletion`, and `resource_app_deletion` (an
add-on that is detached from the app) events for that app arrive
with release, per-process, and resource env stripped. An `app_deletion` event
says how many routes, releases and resources were deleted, and their ids, without
their env and keys. `GET /events` and
`GET /events/:id` without a granted `app_id` are denied. A token whose
user id is an account must match the app owner, and ends with that user: it is
refused, and its open streams end, when the user is deleted, disabled or
suspended or changes the password. A watcher id `events:<app id>` is bound only
by the grant. The dashboard opens at most
one stream per subscribed app and does not open an unfiltered stream.
When the signing key is unset, the dashboard still uses the cluster key
so local Compose keeps working. A controller that has not learned
`events:read` still accepts the cluster key on those routes. Rotate the
dashboard signing key on the dashboard release; do not paste
`CONTROLLER_KEY` into a tenant app to refresh this token. The dashboard
process still holds `CONTROLLER_KEY` for metrics, user admin, and plugin
UI. That key is not the events credential.

`gitreceive` still starts with `CONTROLLER_KEY` and looks up the app with
that client before it checks the push. The hook then receives
`FLYNN_RECEIVE_TOKEN`, a `gitreceive:build` token whose grant is
`app:write` plus `events:read` on that app only (the receiver waits on that
app's deployment and job events) and which may also read `GET /cluster/policy`
for the buildpack allowlist. The controller does not widen it to the owner's
other apps. `flynn-receiver` uses it for controller,
pipeline, and GitHub calls. The `flynn-app.json` applier is the exception: it
opens with `GET /plugin-catalog` and reads `GET /acme/config`, both
user-session routes that a `gitreceive:build` token never reaches, so the
applier uses the `CONTROLLER_KEY` gitreceive already holds. Without that, a
push of a repo with `flynn-app.json` was refused with `403` before the build
started. If the token is absent (no signing key, or a
hook from the previous release), those calls still use `CONTROLLER_KEY`.
The token is removed from the new release env and from the build job env.
The build job keeps its separate `build:artifacts` secret mount.
`CONTROLLER_KEY` stays in the gitreceive and router releases so route sync
and the cache HMAC keep working. It is not copied into a tenant release.
A token for one app cannot read another app's env, delete that app, or
change cluster settings. `POST /apps/:id/builds` accepts the cluster key
or this token for that app, and rejects a `cluster:admin` JWT. Rotate it
by restarting the gitreceive release after `ACCESS_TOKEN_SIGNING_KEY`
changes. Do not paste `CONTROLLER_KEY` into the app being built.

A tenant's `flynn login` token names the user and carries no app grants;
the controller works them out on each request from the apps the user's
account can reach. gitreceive cannot do that itself, so for a user token
that is not `cluster:admin` it sends the caller's own `Authorization`
header (nothing else) to `GET /whoami/grants` and checks the push or fetch
against the returned grants. Those grants are keyed by app id only, and the
check matches the app's id, so an app named after another app's id does not
pick up that grant. A tenant can push (`app:deploy`) and clone (`app:read`)
its own apps and collaborator apps, and gets `403` on another tenant's app.
A suspended account gets `403`. A personal access token is resolved the same
way, so `git push` works with `flynn cluster:add --token`. The cluster key,
a `cluster:admin` token, and app-scoped tokens (dashboard grants, the
receiver's `gitreceive:build` token) are decided from the token alone. If the
controller cannot be reached, a user token keeps only the grants it carries,
which for a tenant is none. `GET /whoami/grants` is a user-session route:
compile and service tokens are denied. `GET /users/:id/grants` gives a cluster admin
the same answer for another user; a plugin asks it for the user who started one
of its jobs.

`GET /resources` is open to user sessions. A non-admin user sees only the
resources whose owner account it administers (its own account, an
organization it owns or admins, or an account that made it an `admin`
collaborator); unowned platform resources, suspended accounts and other
tenants' resources are left out. `GET /providers/:id/resources` applies the
same filter. App-scoped and compile tokens are denied and use
`GET /apps/:id/resources`. A cluster admin still sees every resource.
The controller works out the administered accounts once per request and
filters by owner in SQL, so a tenant list runs a fixed number of queries
however many resources and accounts the cluster holds.

`GET /plugin-catalog` is open to user sessions. It is the plugin commands
and add-on types the flynn CLI offers (`flynn help`, `addons:types`,
`addons:create`, `addons:attach`, `flynn redis` and the other plugin
commands). The body is the CLI and add-on specs from each installed
plugin's manifest and the plugin app names, with no app ids, meta, env, or
provider URLs. A tenant's `GET /apps` lists only its own apps, never plugin
apps, so the CLI cannot build this list itself. In `hosted` mode a
non-operator does not see a provider without `tenant_safe` (or its add-on
type and plugin command), the same providers `addons:create` refuses. If an
app of the caller has an add-on of such a provider, the names of that add-on's
variables are in `attached_env`, and nothing else about it: the CLI needs them
to detach another add-on without taking a CA that both share.
App-scoped and compile tokens are denied.

Billing quota writes and suspension use scope `account:quota` in
`QUOTA_TOKEN`. The token lasts up to 180 days. It is not `cluster:admin`.
It may list tenant apps (`GET /apps`) and list each app's formations
(`GET /apps/:id/formations`) so metering still works. It may not read a
single formation (`?expand=true` embeds the release), read release env, or
change a formation. Its `UserId` is only a
caller label, so it is never treated as a user session: `POST /users`,
`POST /apps`, `/tokens`, `/whoami`, collaborators, transfer, and resource
provision or delete are denied for it (and for `acme:issue`). Install mints it from the
controller signing key and then deletes `CONTROLLER_KEY`, `AUTH_KEY`, and
the signing keys from the billing release. The billing API still accepts
the cluster key from `flynn-host` because the release stores
`BILLING_AUTH_HASH` (sha256 of that key), not the key. A cluster without
the billing plugin boots and accepts git pushes. Rotate with
`flynn-host token:rotate billing-plugin QUOTA_TOKEN account:quota`.
`plugin:update` re-mints `QUOTA_TOKEN` (and `ACME_TOKEN`) when the stored
token is expired, unparseable, carries a different scope, or expires within
30 days. A healthy token is kept. It also recomputes `BILLING_AUTH_HASH` from
the current cluster key on every update. `flynn-host production:check` warns
(`service-token`) before a token reaches that window.
Until that release is deployed, a billing process that still has
`CONTROLLER_KEY` is accepted.

Router route sync stays on the cluster key in the router release. Certificate
issuance runs in the letsencrypt plugin. Scope `acme:issue` (`ACME_TOKEN`)
reaches six routes and nothing else: `GET /managed-certificates` (list and
stream), `PUT /managed-certificates/:id`, `GET /acme/config`, `GET /apps`,
`GET /routes`, and `PUT /apps/:app/routes/:type/:id`. That route `PUT` only
turns HTTPS on or off: the controller keeps every field of the stored route
except `managed_certificate_domain`, and the static certificate it clears
when HTTPS goes on. The token cannot create, delete or read single routes,
and it does not get the read-only cluster catalogs (hosts, providers,
runtimes) other credentials see. `GET /routes` (paged or not) gives
it the routes of every app its `GET /apps` returns, whatever the owner, and
hides bootstrap system apps. A system app's routes stay closed to it by id
too. It may not read release env, change a formation, or `PUT /acme/config`. Install strips `CONTROLLER_KEY` and the
signing keys from that release. `ACME_TOKEN` wins over `CONTROLLER_KEY` when
both are set. An empty token keeps the cluster key so HTTP-01 renewal still
works during a rolling update. There is no DNS-01 issuer in this tree.
Rotate with `flynn-host token:rotate letsencrypt-plugin ACME_TOKEN acme:issue`.
`flynn letsencrypt:list`, `:enable`, `:disable`, and `:status` run in the
CLI with the caller's own token, so the controller checks the caller's
route permissions. They never borrow `ACME_TOKEN`. A tenant can run them:
the CLI finds the plugin in `GET /plugin-catalog` (a tenant's `GET /apps`
never lists `letsencrypt-plugin`), and `GET /acme/config` answers a user who
is not an operator with only `{"enabled": ...}`; the contact email,
directory and account state stay with operators and the ACME worker.

`flynn-host update` copies missing cluster secrets onto system-app
releases (blobstore `AUTH_KEY` / `ACCESS_TOKEN_KEY`, taffy
`ACCESS_TOKEN_KEY` / `ACCESS_TOKEN_SIGNING_KEY`, postgres
`CONTROLLER_KEY`, `DISCOVERD_AUTH_KEY` on jobs that talk to discoverd,
and the same controller key onto router and acme).
`flynn-host plugin:update` / `plugin:install` do the same for plugin
apps. A plugin counts as official only when its source is the catalog
repo (`owner/repo` exactly) on `github.com`; official plugins print that they
receive cluster secrets and continue. Everything else is third-party: the
same name served from another git host (for example GitHub Enterprise), a
different owner or repo, or a source with no repo identity such as a bare
local directory. Third-party plugins prompt on a TTY (cluster-admin
equivalent); pass `--yes` for non-interactive installs. You do not need to `env:set`
those keys by hand after an upgrade.
Rotating a key is still a separate operator step; see
[Production — Controller Keys](production.html.md#controller-keys).

New isolated Redis, MySQL, MongoDB, Kafka, and ClickHouse instances do
not receive `CONTROLLER_KEY`, `AUTH_KEY`, or access-token signing keys.
Each new database gets its own `APPLIANCE_KEY` for appliance admin HTTP
(backup, restore, status, scale). The plugin API job still holds the
cluster controller key and reads `APPLIANCE_KEY` from the instance
release when it calls that admin API. The controller's sirenia deploy
(rolling upgrades and any deploy of an instance app) also sends the
release's `APPLIANCE_KEY` (the new release's, then the old one's) and never
the cluster key to an app whose release has one. Members refuse the
cluster key and requests without a key. Replicas of a new database share
that appliance key. An instance created before this change still has
`CONTROLLER_KEY` in its release. Adding a follower to that database does
not copy the cluster key onto the new process, so peer admin calls
between them fail until an operator rotates the set onto `APPLIANCE_KEY`.
Plugin API jobs are unchanged and still receive the cluster key through
`inject_env`. Postgres isolated instances already omitted the controller
key; they stay that way.

User and build jobs cannot open the host control plane: SSH (`:22`),
host HTTP (`:80`/`:443`), the host API, or discoverd (`:1111`).
DNS to the overlay gateway (`:53`) is allowed. flynn-host registers user
HTTP backends with discoverd; the job never receives a `DISCOVERD` URL.
`DISCOVERD_AUTH_KEY` is not written into user or build `/.containerconfig`
or the workload environment, including when a release env contains it.
System and datastore jobs still receive the key so they can register
with discoverd.

`flynn-host pg:psql` opens the platform database and requires the cluster
controller key on the host. Dashboard tokens scoped to user apps cannot open
that console. Tenant consoles are `flynn pg psql` from the postgres plugin
(a one-off on the **user** app that speaks the native protocol). Flynn CLI
cannot `flynn run` / attach a shell on a database app (postgres, mysql,
mongodb, redis, kafka, clickhouse — plugin apps, isolated instances, and
platform postgres). That one-off path is flynn-host only
(`X-Flynn-Host-Auth`). Treat the host cluster key as root; it is not a laptop login.

`git push` to gitreceive requires the cluster controller key, `cluster:admin`,
or `app:deploy` on that app (or a coarser grant that expands to it, such as
`app:write` / `app:admin`). A valid token for one app cannot push to another
app by name. View-only (`app:read`) tokens cannot push. GitHub webhooks at
`POST /github/webhook` are authenticated with the webhook HMAC, not git
credentials.

One-off jobs (`flynn run`, `POST /apps/:id/jobs`) cannot set process type
`slugbuilder` or `dockerbuilder`. Host classification treats those types as
build jobs (no user namespace, extra capabilities for nested BuildKit).
That rule applies to every caller, including `cluster:admin`, the cluster
key, and system apps. Compiles are `POST /apps/:id/builds`, and only the
cluster key can call it. The scheduler places the job. It is not pinned to
the gitreceive host.

`slugbuilder` and `dockerbuilder` jobs stay visible on the app, including
while they are pending. `slugrunner` stays hidden. Setting builder process
limits requires the cluster controller key (`flynn limit:set` or
flynn-host). Path-based
HTTP routes (`example.com/api`) can only be created with
`flynn-host route:add`. App-scoped tokens with `app:routes:write` can only
point a route at a discoverd service this app owns (`$APP-web` /
`$APP-$TYPE`, or a `service` declared on the current release). Routing to
system services (`controller`, `blobstore`, `postgres-api`, dashboard, www,
discovery) requires the cluster controller key.

A route can lead to a service that nobody has yet. When an app of another account gets
the name (create, rename or transfer), the route would show that app. Flynn refuses the
route instead: its service becomes `refused.<start of the route id>.<old service>`, and the
router answers `503`. Nothing can register such a name. The app that has the route can
delete it, or lead it to a service of its own with `flynn route:update`. Routes of apps of
the same account and of system apps stay. A route whose app is gone, or that names none,
is refused too; `flynn-host route:orphans` lists such routes for a cluster admin (`GET
/cluster/orphan-routes`), and `flynn-host route:remove <id>` removes one (`DELETE
/routes/<type>/<id>`). This also hits a route that a cluster admin made before the app
existed: make it again when the app is there. Routes that led to another account's app before this
rule stay, and so do those that a cluster admin makes; `flynn-host tenancy:check` lists
them. It also lists apps whose creator does not administer their account: older
controllers let a tenant create an app in any account. Transfer such an app to its right
owner. A transfer to the account that has it confirms that account.

A release for a user app may only declare discoverd service names the app
owns: the app name itself or `$APP-*`, in a port's `service.name` and in the
process type's `service`. Platform names are refused even when the app name
is a prefix (`controller`, `controller-scheduler`, `blobstore`,
`acme-challenge`, `postgres`, `postgres-api`, `router-api`, `status-web`,
`flynn-host`, `flynn-net-*`, isolated datastore and appliance names), and so
is a name a more specific existing app owns (`shop` may not declare
`shop-admin-web` while an app `shop-admin` exists). The other way round, nobody, not
even with the cluster key, can create an app with the name of a service of another
account's app, rename one to it, or transfer one so that two accounts share it: while
`shop` declares `shop-admin-web` in a release, another account gets neither `shop-admin`
nor `shop-admin-web`, and never `shop-web`, which is where the route leads that `shop`
gets by itself. The error says only that the name is in use. The apps of one account are
not checked, and an app without an owner counts as one of another account. So two apps
that share a name cannot go to another account one after the other:
`flynn apps:transfer shop ada --with shop-web` transfers both or none, and needs the
rights for each. The same goes for apps that share an add-on. A release that is not
current counts too: delete the releases that declare the name first. Pairs from before
this rule stay; `flynn-host tenancy:check` lists them. A system
app, such as the instance of an add-on, cannot be created with a name, or get one,
that a user app already uses for a service, or that starts one: while `frobdb-harbor`
declares `frobdb-harbor-48291`, or has a route to it, no engine gets this name. If
both requests run at the same time, one of them is refused. Who asked for the add-on
can ask again: the next instance has another name. An operator finds the route in
`GET /routes` with the cluster key. Routes from before this rule stay, because Flynn
cannot tell them from the ones that `flynn addons:expose` made for an admin. One that
already leads to an instance goes on leading there until it is deleted. An upgrade or a
switchover gives the name of an instance to another one, and back when it fails. A system
app therefore keeps the names it had until it is deleted: a tenant's service or route cannot
have one of them in between, and an exposed route goes on leading to the database. An app
of a tenant cannot get one either. These checks run
one after the other in the whole cluster, so what one release can ask for has limits: 500
services, 63 characters after `$APP-` in a service name, and 16 MiB in all. They are for
new releases. One that exists can still be scaled, deployed and rolled back to. System
apps have only the limit of 16 MiB. A service of an installed
plugin (`pipeline`, `scheduler`) is refused too, except to a cluster admin. So is the
name that a database serves for another one after a failover or a promote, which its
clients still use when the old instance is deleted: a tenant cannot give it to an app, a
service or a route. The controller checks this
on `POST /releases`, gRPC `CreateRelease`, and `PUT /apps/:id/release`, for
every caller including the cluster key. flynn-host enforces the same prefix
rule when it accepts a user job and again before it registers the job's
ports, because it registers them with its own discoverd credentials. System
and plugin apps keep their names. Without this check a tenant job could
register as `controller` or `blobstore` and receive requests that carry the
cluster key, or as `acme-challenge` and answer HTTP-01 challenges for any
host name. The router also skips any `acme-challenge` instance whose IP is a
user or build job IP (`flynn-net-user`, `flynn-net-build`). `GET` route and route list
responses include the public certificate and omit `certificate.key` and
`tls_key` unless the caller is the cluster key or has `cluster:admin`.
The same omission applies to route events. `POST` and `PUT` still accept
a private key from `app:routes:write`. An update that repeats the stored
certificate and leaves the key empty keeps the stored key, so reading a
route and writing it back does not remove TLS. The router keeps using
the stored key to terminate HTTPS.

Applications run in a user namespace: container UID 0 is an unprivileged
host UID (≥ 1_000_000). Overlay squashfs layers stay owned by host 0/5000
on disk; idmapped mounts make them appear as 0/5000 inside the job, so
`/.containerconfig` (0600) and image files stay readable. The overlay
root is chowned to the mapped UID so jobs can create directories at `/`.
Default `HOME` for those jobs is `/tmp`. System and
build jobs are not remapped (nested runc / host volumes). Isolation also
includes `no_new_privs`, seccomp, AppArmor `flynn-default`, dropped
capabilities, a private cgroup namespace, and the overlay/host firewall
above. User jobs cannot request host network/PID, writable cgroups,
device profiles (`zfs`/`kvm`/`loop`), extra capabilities, or host bind
mounts (including runtime sockets). One-off jobs (`POST /apps/:id/jobs`,
`jobs:run`) also cannot become system-class: app-scoped callers have
reserved metadata (`flynn-system-app`, `flynn-controller.*`,
`flynn-datastore`, `flynn-plugin`) stripped, `partition=system` forced
to `user`, and non-empty device profiles rejected. System apps and
cluster-admin credentials still run on the system partition with
existing profiles. Non-admin callers also cannot set or change those
reserved keys on an app (`POST /apps`, `PATCH /apps/:id` meta), so a
tenant cannot mark its app as a plugin or system app to take a reserved
name.

Host trust is decided in one place, `netpolicy.Classify`
(`pkg/netpolicy/trust.go`). The host's `AddJob` gate, container setup,
log mux and the controller's one-off memory quota all ask it. A unit test
fails if a second copy of the rule appears anywhere else in the repo.
The first matching row wins:

| Job | Network class | Host-trusted | Build runtime |
| --- | --- | --- | --- |
| `slugbuilder` or `dockerbuilder` job type, whatever else it carries | build | no | yes |
| no system marker (any tenant job, whatever its app name, `flynn-plugin` meta included) | user | no | no |
| system marker, app `builder` with `flynn-system-app=true` (the image builder) | system | yes | yes |
| system marker, datastore engine | datastore | no | no |
| system marker, one-off job in a datastore app | system | no | no |
| system marker, anything else (platform apps, plugin web APIs) | system | yes | no |

The system marker is `flynn-system-app=true` or the `system` partition, and
it must match exactly (`TRUE` or `System` is not a marker). Host-trusted
jobs receive `FLYNN_HOST_AUTH_KEY` and may keep host network, host PID,
writable cgroups, device profiles and host binds. The build runtime is
seccomp unconfined, the build AppArmor profile, a writable private cgroup,
the 12 GiB build memory cap and the build capabilities, and a one-off is
counted at 12 GiB against the account quota only when it gets that cap.
The app name `builder` alone is never trusted and is not a build.

The controller strips privileged process fields
from user-app releases at create and again before `PUT /apps/:id/release`
attaches a release; a cluster-admin or controller key can still create
privileged releases for system apps. `POST /releases` requires `app_id`
for every caller, the cluster key included: without it the controller answers
400 `validation_error` on `app_id` (gRPC `CreateRelease`: `InvalidArgument`),
because a live release must belong to an app. Minting a release needs `app:env:write` (the
Manage and Admin roles include it). `app:scale:write` alone cannot mint
a release. `GET /apps/:id/release` and release lists stay available to any
grant on the app, but `env` and per-process `env` are omitted unless the
caller has `app:env:read` (View, Deploy, Manage, and Admin include it;
`app:logs:read` and `app:scale:read` alone do not). The same omission
applies to expanded formations and release, `app_release`, `resource`,
`resource_deletion`, and `resource_app_deletion` events. The cluster key and
cluster-admin tokens still receive env. `GET /apps/:id/log` stays
available with `app:logs:read`, as do `GET /apps/:id/jobs/:id/output` and
`GET /apps/:id/releases/:id/output`. `PUT /apps/:id/releases/:id/output`
requires `app:write`. `PUT` and `PATCH /apps/:id/jobs/:id` (the scheduler's job-state upsert) are
cluster-key only; `app:jobs:run` allows `POST /apps/:id/jobs` (and `POST /apps/:id/keyed-jobs`, the same request with an idempotency key) but cannot write job
rows. The job UUID in the body must match the URL, and the upsert never
rewrites a job that belongs to another app. The controller redacts current
release env values and per-process env values that appear in those log
lines, including the stored copies, when the caller does not have `app:env:read`. Values shorter than
8 characters are left as-is. Callers with `app:env:read` (including
View, Deploy, Manage, and Admin), cluster-admin tokens, and the cluster
key receive the log text unchanged. A release minted for one app cannot be attached to
another. `POST /apps/:id/deploy` refuses a release minted for another app
for every caller, with the same `could not find release` error as an
unknown id. `PUT /apps/:id/formations/:release`, `PUT
/apps/:id/scale/:release`, `DELETE /apps/:id/formations/:release`, and
`DELETE /apps/:id/releases/:release` answer 404 for another app's release
unless the caller is cluster-admin (operators may still place a formation
across apps). The app's current release is always accepted, so a
cross-app formation or current release made by an older controller stays
until it is cleared; `flynn-host cross-app:check` (`GET
/cluster/cross-app-releases`) lists them (see [Production — Cross-app
releases](production.html.md#cross-app-releases-left-by-older-controllers)). One-off jobs (`POST /apps/:id/jobs`) may still *run* another
app's release when the caller is cluster-admin, or when that release is
the image of a resource attached to this app (`flynn redis:cli` and the
other plugin consoles).

Resource routes check the owner and the provider. `GET
/providers/:p/resources/:id` returns the resource env (database URLs and
passwords), so it needs admin on the resource's `owner_account`, or the
cluster key or a cluster admin. A resource with no owner (a platform
database such as the controller's own) is cluster-admin only for read,
delete, and attach; attaching an unowned resource to a tenant app no longer
makes it that tenant's. `PUT /providers/:p/resources/:id` (create or rewrite
a resource row, including `external_id`, env and owner) is the cluster key
only; bootstrap, migration, and the database plugins use it. All
`/providers/:p/resources/:id` routes answer 404 when the resource belongs to
a different provider than the one in the URL. Provision, attach, and
detach (`flynn resource:add`, `addons:attach`, `resource:remove`) are
unchanged for the owner. `POST /providers/:p/resources` checks every app in
`apps`, not just the first: the caller needs write or admin on each one, and
each must have the same `owner_account` as the first (the rule attach
already applies), so a provision cannot attach a resource to another
tenant's app. That owner rule holds for the cluster key too. The platform
Postgres appliance accepts the request only when every listed app is a
system or plugin app.

`POST /users` creates an account that is already email-verified, so it is
cluster-admin only (the cluster key or a cluster admin). A logged-in tenant
cannot create accounts, which stops it squatting an address such as
`alice@corp.com` and receiving the grants made when Alice is later invited.
Self-signup goes through the dashboard, which calls the controller with the
cluster key. Do not run untrusted code in Flynn.

`DELETE /users/:id` (cluster-admin only) removes the user with their tokens,
OAuth sessions, collaborator rows, memberships, and handle in one
transaction. While the user still owns a live app (one in their personal
account, or one with no owner account that they created) it answers `409`
and deletes nothing; transfer or delete those apps first. An app that is being
created for the user or transferred to them at that moment counts too, and once
the delete has begun the create or transfer is refused: `400`, or `401` to the
user themself. A transfer to a user id that does not exist is always refused.
Only the cluster key and a cluster admin may name such an id as the owner of a
new app, for example of an app from another cluster. Deleted apps keep
their row, so the delete clears `created_by` on every app the user created,
and an app they created in another account stays with that account. Any
other row that still references the user is also a `409` naming the table,
not a `500`.
HostNetwork remains restricted to system/builder jobs.

There may be other unknown security flaws in Flynn. For the time being we do not
recommend running Flynn in environments where there is access to sensitive data
or services.

## Controller audit log

The controller records privileged actions in its `core_audit` table: who
(`cluster-key`, `user:<id>`, or the token's user), what (for example
`app.create`, `app.delete`, `release.create`, `app.release.set`,
`deployment.create`, `formation.set`, `scale.request`, `job.run`,
`job.kill`, `plugin.command`, `route.create`, `resource.create`, `token.create`,
`cluster.runtime_settings.set`, `policy.set`, `collaborator.add`,
`tenancy.update`, `tenancy.force_self_hosted`, `tenancy.force_hosted`), the
app it touched, and when. Only successful requests are recorded, from
both the HTTP API and the gRPC API, and every plugin command that was sent.
Request bodies are not stored, so env values and keys never land in the
log; entries keep the method, path, and status. A `plugin.command` row has
`plugin`, `command` (the subcommand, such as `create`, or `(unknown)` when the
plugin has none of that name) and `result`: `ok`, `failed` (the command ran and
reported an error), `refused` (the plugin did not take it) or `no answer` (it may
have run). It never has the arguments. Every row also passes
through one redaction step before it is written: a field whose name looks
like a password, key, token, secret, or credential is stored as
`[redacted]` at any depth (booleans such as `password_changed` are kept),
and inside an `env` map names such as `DATABASE_URL` are redacted too.
`user.update` records which user fields a `PATCH /users/:id` set and
`password_changed: true` when it set a password, never the password.

Before migration 94, `user.update` rows held the new password in clear
text. Migration 94 removes it from existing rows, but cluster backups taken
before the upgrade, and what the enterprise plugin already sent to its
audit webhook or exported as CSV, still hold it. The enterprise plugin
rewrites the copies in its own store on its first sync after its upgrade,
and redacts every controller entry it stores, shows or sends; backups of
its database from before that upgrade keep the old rows. Rotate the passwords of users changed
through `PATCH /users/:id` (dashboard password changes and resets synced
to the controller, and `flynn-host user:bootstrap-admin --password` on an
existing user) on a cluster that ran an older controller, and treat older backups as holding
those passwords.

### Request log (`AUDIT_LOG=true`)

Setting `AUDIT_LOG=true` on the controller logs every request with its
JSON body. Only bodies that describe app configuration are logged in full:
app create and meta updates, releases, jobs, deploys, formations, scale,
routes, collaborators, transfers, quotas, and the `/cluster/*` settings,
runtimes, and hosts. Those bodies get the same redaction as `core_audit`,
whatever the route type. Any other body (users, tokens, providers and
resources, sinks (also those of an app), GitHub, ACME, managed certificates, `PUT /domain`,
regions, tenant backups, plugin add-ons, and any route added later) is
logged as its field names only, for example
`[body not logged; fields: email,password]`.

`tenancy.force_self_hosted` is written before a cluster-key
`PUT /tenancy` with `"force": true` switches a hosted cluster to
`self_hosted` while a non-system app still has an `owner_account`. Its data
holds the previous mode, the number of owned apps, and what the switch
leaves in place; see
[Production — Tenancy mode](production.html.md#tenancy-mode). Only the
cluster key can send `force`.

`tenancy.force_hosted` is written before a cluster-key `PUT /tenancy` with
`"force": true` switches a `self_hosted` cluster to `hosted` although the
controller's `production:check` rows fail or cannot run. Its data holds the
previous mode, the failing rows, the check's error, and what forcing
leaves in place.

Cluster-key or cluster-admin credentials can read it with
`GET /cluster/audit?after=<id>&limit=<n>` (oldest first, at most 1000
rows) and prune it with `DELETE /cluster/audit?before=<RFC3339>&max_id=<id>`,
which is itself recorded as `audit.prune`. The controller never prunes on
its own. The enterprise plugin copies these entries into its audit log and
applies its retention setting to both copies; see
[Plugins](plugins.md).

## Reporting Issues

This fork does not operate the historical `security@flynn.io` mailbox. If you
discover a security flaw that is not already described here:

1. Open a **private** [GitHub security
   advisory](https://github.com/randy-girard/flynn/security/advisories/new) if
   you can, or
2. Contact maintainers on [Discord](https://discord.gg/VU2ZqrPUay) without
   posting exploit details in a public channel.

Please include the affected component and enough information to reproduce. We
will acknowledge reports as quickly as we can.

If you believe an [existing
issue](https://github.com/randy-girard/flynn/issues) is security-related, do
not add exploit details in public comments; use an advisory or a private
message instead.

The PGP key previously published for `security@flynn.io` expired in 2018 and
should not be used.

## Disclosure Process

This fork uses coordinated disclosure:

1. A report is confirmed and affected components and versions are identified.
1. A fix is prepared privately when that is practical.
1. A GitHub Release is published with the fix and a description of the issue,
   affected versions, and how to update.
1. Advance notice may be skipped if the issue is already public, is being
   exploited, or is in an upstream dependency with no embargo.

_This policy is based on the [Go security disclosure policy](https://golang.org/security)._

## Security Announcements

Watch [GitHub Releases](https://github.com/randy-girard/flynn/releases) and the
repository. Discussion is on [Discord](https://discord.gg/VU2ZqrPUay).
