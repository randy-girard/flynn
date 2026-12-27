#!/bin/bash
# Removes files matched by the app's .slugignore (EDGE-23).
#
# .slugignore is tenant input, so build.sh runs this as the unprivileged build
# user (run_unprivileged), and the matching itself never leaves BUILD_DIR:
#   - each line is one glob as in a .gitignore (EDGE-57), without `!`: with a slash
#     in front or in the middle it is a path from BUILD_DIR, without one it is a name
#     in any directory; `**` is any number of directories, and a slash at the end
#     matches no files; spaces, quotes, `$()` and leading dashes are literal characters
#   - patterns with a `..` component are skipped and reported
#   - a match is removed only if its parent directory resolves (symlinks
#     followed) to BUILD_DIR or below; a matched symlink is removed itself,
#     never what it points at
#   - a .slugignore that is itself a symlink is ignored
#
# Usage: slugignore.sh BUILD_DIR   (or source it and call slugignore_prune)

slugignore_say() {
  echo $'\e[1G----->' "$*"
}

# slugignore_trim prints $1 without leading and trailing whitespace.
slugignore_trim() {
  local var="$1"
  var="${var#"${var%%[![:space:]]*}"}"
  var="${var%"${var##*[![:space:]]}"}"
  printf '%s' "${var}"
}

# slugignore_enter changes to directory $2 and succeeds if that resolves (symlinks
# followed) to $1, a resolved directory, or below.
slugignore_enter() {
  cd -P -- "$2" 2>/dev/null && [[ "${PWD}" == "$1" || "${PWD}" == "$1/"* ]]
}

# slugignore_prune is a subshell, so its options and directory stay in it. It starts a few
# processes for each pattern and none for a match: a pattern can have thousands of them.
slugignore_prune() (
  build_dir="$1"
  file="${build_dir}/.slugignore"
  if [[ -L "${file}" ]]; then
    slugignore_say "Ignoring .slugignore: it is a symlink."
    return 0
  fi
  if [[ ! -f "${file}" ]]; then
    return 0
  fi

  root="$(cd -P -- "${build_dir}" && pwd)" || return 1

  # `**` does not follow symlinks (bash 4.3)
  shopt -s nullglob dotglob globstar

  deleted=0
  IFS=$'\n'
  mapfile -t lines < "${file}"
  for line in "${lines[@]}"; do
    glob="$(slugignore_trim "${line}")"
    if [[ -z "${glob}" || "${glob:0:1}" == "#" ]]; then
      continue
    fi
    anywhere=1
    if [[ "${glob%"${glob##*[!/]}"}" == */* ]]; then
      anywhere=
    fi
    # remove leading slash(es): patterns are relative to the build directory
    glob="${glob#"${glob%%[!/]*}"}"
    if [[ -z "${glob}" ]]; then
      continue
    fi
    if [[ "/${glob}/" == */../* ]]; then
      slugignore_say "Skipping .slugignore pattern '${glob}': it leaves the build directory."
      continue
    fi
    if [[ -n "${anywhere}" ]]; then
      glob="**/${glob}"
    fi

    matches=() last= remove=
    unset gone
    declare -A gone
    # IFS is a newline (never in a line), so this expands the glob without
    # splitting it on spaces; the build directory part is quoted.
    for match in "${root}"/${glob}; do
      # "link/" is the symlink, not its target
      while [[ "${match}" == */ ]]; do
        match="${match%/}"
      done
      if [[ "${match##*/}" == "." || "${match##*/}" == ".." ]]; then
        continue
      fi
      parent="${match%/*}"
      # The matches are sorted, so those of one directory are mostly together, and a
      # directory comes before what is in it.
      if [[ "${parent}" != "${last}" ]]; then
        last="${parent}" remove=
        if slugignore_enter "${root}" "${parent}"; then
          remove=1
          while [[ "${parent}" == "${root}/"* ]]; do
            if [[ -n "${gone["${parent}"]}" ]]; then
              remove= # with that directory
              break
            fi
            parent="${parent%/*}"
          done
        fi
      fi
      if [[ -n "${remove}" && ( -e "${match}" || -L "${match}" ) ]]; then
        matches+=("${match}")
        gone["${match}"]=1
      fi
    done
    if [[ "${#matches[@]}" -gt 0 ]]; then
      cd -- "${root}" || return 1
      printf '%s\0' "${matches[@]}" | xargs -0 rm -rf -- || return 1
      deleted=$((deleted + ${#matches[@]}))
    fi
  done

  slugignore_say "Deleting ${deleted} files matching .slugignore patterns."
)

if [[ "${BASH_SOURCE[0]}" == "${0}" ]]; then
  set -eo pipefail
  slugignore_prune "$1"
fi
