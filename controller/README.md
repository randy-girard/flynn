# controller

This is the Flynn Controller. It is loosely inspired by the [Heroku Platform
API](https://devcenter.heroku.com/articles/platform-api-reference) and enables
management of applications running on Flynn via an HTTP API.

The controller depends on the **platform** PostgreSQL appliance (system app
`postgres`) and is typically booted by [bootstrap](../bootstrap). Tenant
databases are `flynn resource:add postgres` after
`flynn-host plugin:install postgres`; they do not live on this appliance.

The [CLI](../cli) is the primary API consumer. Command examples live in
[docs/content/cli.md](../docs/content/cli.md). Some HTTP examples are under
[docs/api-examples](../docs/api-examples).

The scheduler keeps pending, blocked, starting, running, and stopping jobs in
memory. Stopped jobs are dropped from that map once their down row is stored,
or on the next job sync when this process does not still need to write one.
That is the same on a hosted cluster and a self-hosted one. The controller
job list is the history; the in-memory map is not. A later start of a process
type that has already run is a scale. Stopping jobs stay in memory so a
volume and a CPU or memory reservation are not released while the job is
still on the host.

At start the scheduler registers in service discovery, then streams the
formation list from the controller before it leads. The controller keeps that
stream open with keepalives even when its database query is stuck, so the
scheduler drops a connection that has not delivered the current list within
90 seconds and reconnects with backoff. If no list arrives within 5 minutes
the scheduler exits, which deregisters it so another scheduler can lead, and
the host restarts the job.

`GET /routes` and `GET /active-jobs` page the same way on a hosted cluster
and a self-hosted one. Omit `count` and each response is still one JSON
array. Pass `count` to walk pages of at most 1000. Active-job pages use
`created_at` and the job uuid. The unpaged active-job list stays ordered
by `updated_at`. A failed or partial read is an error, so route sync does
not delete routes, job sync does not mark jobs down, and the host firewall
does not drop expose rules.

Authenticated requests are limited per controller `web` process. A user
JWT and a personal access token for that account share one budget of 600
requests per minute. Build tokens for that owner share a second budget of
the same size (`build:<owner>`). The cluster install key has its
own budget of 100,000 per minute, shared by the router, the scheduler,
gitreceive, and plugin API jobs. A 429 carries `Retry-After` and
`retry: false`. `GET /ping` is not limited. `GET /.well-known/status`
with the cluster key is not limited, so the status app still reports
health when the cluster budget is spent. The same path with a user
token counts. Scaling `web` multiplies both budgets. Set
`CONTROLLER_RATE_LIMIT_USER`, `CONTROLLER_RATE_LIMIT_CLUSTER`, or
`CONTROLLER_RATE_LIMIT_WINDOW` on the controller release to change them.
An empty or non-positive value keeps the default. The same limits apply
on a hosted cluster and a self-hosted one.

Personal access tokens (`POST /tokens`) always expire: 90 days when the
request has no `expires_at`, and an `expires_at` more than 365 days away
is a `400`. `PAT_DEFAULT_LIFETIME` and `PAT_MAX_LIFETIME` on the
controller release change them (`30d` or a Go duration; `0`/`none` turns
a limit off on a self_hosted cluster only). See
[security](../docs/content/security.md).

Password sign-in (`POST /oauth/token` `grant_type=password` and the `POST
/oauth/authorize` form) has its own throttle on failed attempts: per account
and address (a second, slower one while the address is not known), per account,
and per address, each a refilling bucket that
answers 429 with `Retry-After` (`login_limit.go`; numbers in
[security](../docs/content/security.md#sign-in-attempts-and-password-changes)).
`CONTROLLER_LOGIN_IP_BURST` raises the per-address burst for users behind
one NAT. A password change through `PATCH /users/:id` revokes the user's
refresh tokens, codes, `/oauth/authorize` sessions and personal access
tokens, and login tokens signed before `users.tokens_valid_after` are
refused. Expired `oauth_*` rows are purged hourly.

The leader loop owns that in-memory state. Listing jobs or volumes, checking
a host, and streaming a new host all happen off the loop; the loop only
applies the result. A slow host blocks work for that host. Placement of other
apps continues. The leader also refreshes each placeable host's CPU and
memory totals about every 10 seconds. That read stays off the loop, one
round at a time. A failed read keeps the last totals. A reserving job,
hosted or self-hosted, skips a host that has never reported them. The
refresh does not reopen the host's job or volume streams. Controller writes are queued separately and retried for one
minute. When that minute ends, the write is dropped. A failed down write
keeps the stopped job in memory. A failed up, pending, or scale write is
retried when the next sync or formation change asks for it again.
