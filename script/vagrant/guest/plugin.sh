#!/bin/bash
# Run on a running cluster node as root. Installs a sibling plugin checkout
# (/opt/flynn-plugins/<checkout>), or updates it when the manifest's app is
# already installed. Both rebuild dist/ so local source changes ship.
set -euo pipefail

dir="${1:-}"
if [[ -z "${dir}" ]]; then
  echo "usage: plugin.sh /opt/flynn-plugins/<checkout>" >&2
  exit 1
fi
manifest="${dir}/flynn-plugin.json"
if [[ ! -f "${manifest}" ]]; then
  echo "${manifest} is not visible on this node." >&2
  echo "A checkout added after the VMs booted needs script/vagrant.sh reload to sync it." >&2
  exit 1
fi
app="$(jq -r '.app.name // empty' "${manifest}")"
if [[ -z "${app}" ]]; then
  echo "${manifest} has no app.name" >&2
  exit 1
fi

# The build takes the layers of its base image from this node's layer cache and checks them
# against images.json. After the VMs move to another checkout, build-dev there can be of
# another build than the installed one: the same layer id then has another size.
images="${FLYNN_IMAGES_JSON:-/root/go/src/github.com/flynn/flynn/build/images.json}"
cache="${FLYNN_LAYERS_DIR:-/var/lib/flynn/layer-cache}"
if [[ -f "${images}" ]]; then
  base="$(jq -r '.build.base.image // "ubuntu-noble"' "${manifest}")"
  layers="$(jq -r --arg base "${base}" '.[$base].manifest.rootfs[]?.layers[]? | select(.length) | "\(.id) \(.length)"' "${images}")"
  while read -r id want; do
    file="${cache}/${id}.squashfs"
    [[ -n "${id}" && -f "${file}" ]] || continue
    if [[ "$(wc -c <"${file}")" -ne "${want}" ]]; then
      echo "${images} (build-dev on the Mac) is not the build that this cluster runs: layer ${id} of ${base} has another size in ${cache}." >&2
      echo "Run script/vagrant.sh update from this checkout, or bring back the build-dev of the installed build, then retry." >&2
      exit 1
    fi
  done <<<"${layers}"
fi

yes=()
if [[ "${FLYNN_VAGRANT_YES:-0}" == "1" ]]; then
  yes=(--yes)
fi

installed="$(flynn-host plugin:list)"
if grep -Fxq "${app}" <<<"$(awk '$1 != "NAME" { print $1 }' <<<"${installed}")"; then
  echo "${app} is installed; updating from ${dir}"
  exec flynn-host plugin:update --rebuild ${yes[@]+"${yes[@]}"} "${dir}"
fi
echo "${app} is not installed; installing from ${dir}"
exec flynn-host plugin:install --rebuild ${yes[@]+"${yes[@]}"} "${dir}"
