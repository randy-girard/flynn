#!/bin/bash
# NEW-154: chaos compares the add-ons with the ones from before. A failover of
# redis, postgres or mysql moves an add-on to another app, which is no fault.
# Reads the function out of guest/check-health.sh; does not boot a VM.
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/../../.." && pwd)"
python3 - "${ROOT}/script/vagrant/guest/check-health.sh" <<'PY'
import re, sys

src = re.search(r"^CLUSTER = .*?(?=^nodes = )", open(sys.argv[1]).read(), re.S | re.M)
env = {}
code = src.group(0)
exec("\n".join(l for l in code.splitlines() if l.startswith("CLUSTER = ")) + "\n"
     + re.search(r"^def changed_resources.*?(?=^\S)", code, re.S | re.M).group(0), env)
changed = env["changed_resources"]
expect = ["r1:redis-a-1:1", "c1:clickhouse-b-2:3"]
base = {"r1": ("redis", "redis-a-1", 1), "c1": ("clickhouse", "clickhouse-b-2", 3)}
for name, found, want in [
    ("nothing changed", {}, []),
    ("a failover moved the add-on", {"r1": ("redis", "redis-c-3", 1)}, []),
    ("it moved to an app that does not run", {"r1": ("redis", "redis-c-3", 0)}, ["resource r1 (redis-a-1, now redis-c-3) has 0 nodes, expected 1"]),
    ("a node is missing", {"c1": ("clickhouse", "clickhouse-b-2", 2)}, ["resource c1 (clickhouse-b-2) has 2 nodes, expected 3"]),
    ("a cluster never moves", {"c1": ("clickhouse", "clickhouse-d-4", 3)}, ["resource c1 (clickhouse-b-2) is now clickhouse-d-4"]),
    ("the add-on is gone", {"r1": None}, ["resource r1 (redis-a-1) is missing"]),
]:
    now = {k: v for k, v in {**base, **found}.items() if v}
    got = changed(expect, now)
    if got != want:
        raise SystemExit("chaos-resources: %s: got %r, want %r" % (name, got, want))
print("chaos-resources ok")
PY
