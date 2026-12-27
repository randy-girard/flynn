#!/bin/bash
# Checks what an overwrite, a DELETE and `flynn-blobstore cleanup` leave in a real bucket
# (EDGE-52). Runs as root on the node that has the MinIO of the smoke suite; BUCKET_DIR is
# the folder of the bucket on its disk. A bucket that refuses deletes is in
# blobstore/minio_test.go.
set -euo pipefail

: "${BUCKET_DIR:?}"
export FLYNN_SKIP_UPDATE_CHECK=1
name=/smoke/minio-deletes.txt

fail() { echo "blobstore minio deletes: $*" >&2; exit 1; }

# the host does not resolve *.discoverd
addr="$(python3 - <<'PY'
import json, urllib.request
req = urllib.request.Request("http://127.0.0.1:1111/services/blobstore/instances")
try:
    with open("/etc/flynn/host.json") as f:
        req.add_header("Auth-Key", ((json.load(f) or {}).get("env") or {}).get("DISCOVERD_AUTH_KEY") or "")
except OSError:
    pass
print(json.load(urllib.request.urlopen(req, timeout=10))[0]["addr"])
PY
)"
key="$(flynn -a blobstore env:get AUTH_KEY </dev/null)"

request() { curl -fsS -m 60 -o /dev/null -u ":${key}" "$@" "http://${addr}${name}"; }
query() { flynn -a blobstore pg:psql -- -Atc "$1" </dev/null | tr -d '[:space:]'; }
# object prints the key in the bucket that the blobstore has for the name now
object() { query "SELECT external_id FROM files WHERE name = '${name}' AND backend = 'minio' AND deleted_at IS NULL"; }
cleanup() { flynn -a blobstore run /bin/flynn-blobstore cleanup </dev/null || fail "cleanup $1 failed"; }

request -X PUT --data-binary one
old="$(object)"
[[ -n "${old}" && -e "${BUCKET_DIR}/${old}" ]] || fail "the bucket does not have the object of a PUT (${old:-no key})"

request -X PUT --data-binary two
new="$(object)"
[[ -n "${new}" && "${new}" != "${old}" && -e "${BUCKET_DIR}/${new}" ]] || fail "the bucket does not have the object of an overwrite (${new:-no key})"
[[ ! -e "${BUCKET_DIR}/${old}" ]] || fail "the overwrite left the old object ${old}"

request -X DELETE
[[ -z "$(object)" ]] || fail "the DELETE left ${name}"
[[ ! -e "${BUCKET_DIR}/${new}" ]] || fail "the DELETE left the object ${new}"

# both objects are gone from the bucket already: that is no failure
cleanup 1
left="$(query "SELECT count(*) FROM files WHERE name = '${name}'")"
[[ "${left}" == 0 ]] || fail "cleanup left ${left} rows of ${name}"
cleanup 2
echo "blobstore minio deletes: ok"
