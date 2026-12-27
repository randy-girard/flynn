#!/bin/bash
# Runs the blobstore tests against a real MinIO, the release that the smoke suite uses
# (start_minio_sidecar in script/vagrant/suite.sh), in the unit-test image.
# usage: blobstore/test-minio.sh [<test regex>]
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
git_dir="$(git -C "${root}" rev-parse --path-format=absolute --git-common-dir)"
docker run --rm --name "flynn-blobstore-minio-$$" -v "${root}:/src" -v "${git_dir}:${git_dir}:ro" \
  -v flynn-blobstore-minio:/cache --entrypoint bash "${UNIT_TEST_IMAGE:-flynn-unit-tests:24.04}" -ec '
    export PATH=/usr/local/go/bin:$PATH GOFLAGS="-mod=vendor -buildvcs=false" GOCACHE=/cache/go
    export PGHOST=/var/run/postgresql PGSSLMODE=disable BLOBSTORE_TEST_MINIO=/cache/minio
    ver=RELEASE.2025-09-07T16-13-09Z
    case "$(uname -m)" in
      x86_64) arch=amd64; sha=7c5bd8512c6e966455b1d198209358b2d191c77a83ab377c4073281065fb855f ;;
      aarch64) arch=arm64; sha=5c83cd2cf151717ba0243f73e1c7802ff36e272b67144bdd7f1f7d684fd6f03d ;;
    esac
    if ! sha256sum -c --status <<<"${sha}  /cache/minio"; then
      curl -fsSL --retry 5 -o /cache/minio "https://github.com/minio/minio/releases/download/${ver}/minio.linux-${arch}.${ver}"
      sha256sum -c <<<"${sha}  /cache/minio"
      chmod +x /cache/minio
    fi
    pg_ctlcluster "$(ls /usr/lib/postgresql | sort -V | tail -n1)" main start
    sudo -u postgres createuser -s root 2>/dev/null || true
    cd /src && go test ./blobstore -count=1 -run "${1:-MinIO}" -v
  ' bash "$@"
