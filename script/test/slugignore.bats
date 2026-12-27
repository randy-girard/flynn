#!/usr/bin/env bats

# EDGE-23: .slugignore is tenant input. Pruning must stay inside the build
# directory whatever the patterns say, and must still honour normal patterns.

load "helper"

setup() {
  source "${ROOT}/slugbuilder/builder/slugignore.sh"
  work="$(mktemp -d)"
  build_dir="${work}/build/app"
  outside="${work}/build/outside"
  mkdir -p "${build_dir}" "${outside}" "${work}/abs/path"
  echo keep > "${outside}/x"
  echo keep > "${work}/build/sibling"
  echo keep > "${work}/abs/path/file"
  echo keep > "${build_dir}/keep.txt"
}

teardown() {
  rm -rf "${work}"
}

slugignore() {
  printf '%s\n' "$@" > "${build_dir}/.slugignore"
}

@test "normal patterns, comments and blank lines still work" {
  mkdir -p "${build_dir}/docs/sub" "${build_dir}/lib" "${build_dir}/foo"
  echo a > "${build_dir}/README.md"
  echo a > "${build_dir}/CHANGES.md"
  echo a > "${build_dir}/docs/sub/a"
  echo a > "${build_dir}/lib/notes.md"
  echo a > "${build_dir}/lib/code.rb"
  echo a > "${build_dir}/foo/file"
  echo a > "${build_dir}/bar"
  slugignore '# comment asdf' '*.md' '  docs/  ' '' '     ' '/foo' 'lib/*.md' $'bar\r'
  run slugignore_prune "${build_dir}"
  assert_success
  [[ "${output}" == *"Deleting 6 files matching .slugignore patterns."* ]]
  [[ ! -e "${build_dir}/README.md" && ! -e "${build_dir}/CHANGES.md" ]]
  [[ ! -e "${build_dir}/docs" && ! -e "${build_dir}/foo" && ! -e "${build_dir}/bar" ]]
  [[ ! -e "${build_dir}/lib/notes.md" ]]
  [[ -f "${build_dir}/lib/code.rb" && -f "${build_dir}/keep.txt" && -f "${build_dir}/.slugignore" ]]
}

# EDGE-57: as in a .gitignore, and on Heroku. A pattern without a slash is a name.
@test "gitignore-style patterns match at any depth" {
  mkdir -p "${build_dir}"/{docs/deep,lib/docs,lib/.cache/docs,test/fixtures,a/b/fixtures,vendor/lib,"my dir/x"}
  local f
  for f in root.md notes.md lib/notes.md lib/root.md lib/.hidden.md docs/deep/a lib/docs/a lib/.cache/docs/a \
    lib/.cache/keep a/docs test/fixtures/a a/b/fixtures/a a/keep vendor/lib/x lib/code.rb "my dir/x/a b.log" a/b/only.txt b.txt; do
    echo a > "${build_dir}/${f}"
  done
  slugignore 'notes.md' '.hid*.md' '/root.md' '**/fixtures' 'docs/' '/vendor/lib' 'a b.log' 'a/**/only.txt'
  run slugignore_prune "${build_dir}"
  assert_success
  # a name goes everywhere, also a hidden one
  [[ ! -e "${build_dir}/notes.md" && ! -e "${build_dir}/lib/notes.md" && ! -e "${build_dir}/lib/.hidden.md" ]]
  [[ ! -e "${build_dir}/my dir/x/a b.log" ]]
  # with a slash in front only the one at the root
  [[ ! -e "${build_dir}/root.md" && -f "${build_dir}/lib/root.md" ]]
  # with a slash in it, it is a path from the root
  [[ ! -e "${build_dir}/vendor/lib" && -f "${build_dir}/lib/code.rb" ]]
  [[ ! -e "${build_dir}/a/b/only.txt" ]]
  [[ ! -e "${build_dir}/test/fixtures" && ! -e "${build_dir}/a/b/fixtures" ]]
  # with a slash at the end only directories
  [[ ! -e "${build_dir}/docs" && ! -e "${build_dir}/lib/docs" && ! -e "${build_dir}/lib/.cache/docs" ]]
  [[ -f "${build_dir}/a/docs" ]]
  [[ -f "${build_dir}/lib/.cache/keep" && -f "${build_dir}/a/keep" && -f "${build_dir}/b.txt" && -f "${build_dir}/keep.txt" ]]
}

@test "a name is not looked for behind a symlink" {
  mkdir -p "${build_dir}/sub"
  ln -s "${outside}" "${build_dir}/link"
  ln -s "${outside}" "${build_dir}/sub/link"
  ln -s "${build_dir}/sub" "${build_dir}/sub/loop"
  slugignore 'x' '**/x' 'sub/**/x' '**/sibling' 'sub/link/**'
  run slugignore_prune "${build_dir}"
  assert_success
  [[ -f "${outside}/x" && -f "${work}/build/sibling" ]]
  [[ -L "${build_dir}/link" && -d "${build_dir}/sub" ]]
}

@test "parent-directory patterns leave files outside the build directory alone" {
  slugignore '../outside' '../outside/x' '../../build' '../sibling' './../sibling' \
    'docs/../../sibling' '..' '../*' '*/../../sibling' '.*' '.*/sibling' '.' './' '*/..'
  # bash before 5.2 lets '.*' match '.' and '..'; behave like that here too
  shopt -u globskipdots 2>/dev/null || true
  run slugignore_prune "${build_dir}"
  assert_success
  [[ -f "${outside}/x" && -f "${work}/build/sibling" ]]
  [[ -d "${build_dir}" && -f "${build_dir}/keep.txt" ]]
}

@test "absolute paths are relative to the build directory" {
  mkdir -p "${build_dir}/tmp"
  echo a > "${build_dir}/tmp/junk"
  slugignore "${work}/abs/path/file" "${outside}/x" '/tmp/junk' '//tmp'
  run slugignore_prune "${build_dir}"
  assert_success
  [[ -f "${work}/abs/path/file" && -f "${outside}/x" ]]
  [[ ! -e "${build_dir}/tmp" ]]
}

@test "symlinks cannot carry a pattern out of the build directory" {
  ln -s "${outside}" "${build_dir}/link"
  ln -s "${outside}/x" "${build_dir}/filelink"
  ln -s "${work}/build" "${build_dir}/up"
  ln -s "${outside}/missing" "${build_dir}/dangling"
  slugignore 'link/*' 'link/' 'link/x' 'up/sibling' 'up/outside/*' 'filelink' 'dangling'
  run slugignore_prune "${build_dir}"
  assert_success
  [[ -f "${outside}/x" && -f "${work}/build/sibling" ]]
  # a matched symlink itself is removed, not what it points at
  [[ ! -L "${build_dir}/filelink" && ! -L "${build_dir}/dangling" ]]
}

@test "a .slugignore symlink is not followed" {
  echo 'x' > "${outside}/x.list"
  echo a > "${build_dir}/x"
  ln -s "${outside}/x.list" "${build_dir}/.slugignore"
  run slugignore_prune "${build_dir}"
  assert_success
  [[ -f "${build_dir}/x" && -f "${outside}/x.list" ]]
}

@test "spaces, quotes, command substitution and leading dashes are literal" {
  echo a > "${build_dir}/my file.txt"
  echo a > "${build_dir}/my"
  echo a > "${build_dir}/file.txt"
  echo a > "${build_dir}/-rf"
  echo a > "${build_dir}/-e"
  echo a > "${build_dir}/\"quoted\""
  echo a > "${build_dir}/quoted"
  slugignore 'my file.txt' '-rf' '-e' '"quoted"' "\$(touch ${work}/pwned)" "\`touch ${work}/pwned2\`" \
    '--no-preserve-root' '-- *' '; rm -rf ..' '$HOME' '${build_dir}'
  run slugignore_prune "${build_dir}"
  assert_success
  [[ ! -e "${build_dir}/my file.txt" && ! -e "${build_dir}/-rf" && ! -e "${build_dir}/-e" ]]
  [[ ! -e "${build_dir}/\"quoted\"" ]]
  [[ -f "${build_dir}/my" && -f "${build_dir}/file.txt" && -f "${build_dir}/quoted" ]]
  [[ -f "${build_dir}/keep.txt" && -f "${outside}/x" ]]
  [[ ! -e "${work}/pwned" && ! -e "${work}/pwned2" ]]
}

# EDGE-57: 10,000 matches took 25 s in each build, for a process or two for each of them.
@test "many matches are removed with a few processes" {
  local i
  for i in {1..150}; do
    mkdir -p "${build_dir}/pkg ${i}/node_modules/a/node_modules"
    echo a > "${build_dir}/pkg ${i}/one.md"
    echo a > "${build_dir}/pkg ${i}/two.md"
    echo a > "${build_dir}/pkg ${i}/node_modules/a/node_modules/in.md"
    echo a > "${build_dir}/pkg ${i}/code.rb"
  done
  mkdir "${work}/bin"
  printf '#!/bin/bash\necho run >> "%s"\nexec %s "$@"\n' "${work}/runs" "$(command -v rm)" > "${work}/bin/rm"
  chmod +x "${work}/bin/rm"
  slugignore 'node_modules' '*.md'
  PATH="${work}/bin:${PATH}" run slugignore_prune "${build_dir}"
  assert_success
  # what is in a directory that goes is not counted
  [[ "${output}" == *"Deleting 450 files matching .slugignore patterns."* ]]
  [[ "$(find "${build_dir}" -name '*.md' -o -name node_modules | wc -l)" -eq 0 ]]
  [[ "$(find "${build_dir}" -name code.rb | wc -l)" -eq 150 ]]
  [[ "$(wc -l < "${work}/runs")" -le 4 ]]
}

@test "matches with any name are removed whole, and only those" {
  local name names=($'new\nline.log' '-rf.log' '--help.log' ' lead and trail .log' "quote'\".log" '$(touch pwned).log' 'back\slash.log' '*.log' '@.log')
  mkdir -p "${build_dir}/-dir" "${build_dir}/"$'d\n' "${build_dir}/"'$(touch pwned)]"/x.log/in'
  for name in "${names[@]}"; do
    echo a > "${build_dir}/${name}"
    echo a > "${build_dir}/-dir/${name}"
    echo a > "${build_dir}/"$'d\n'"/${name}"
  done
  echo a > "${build_dir}/line"
  echo a > "${build_dir}/new"
  slugignore '*.log'
  run slugignore_prune "${build_dir}"
  assert_success
  [[ "${output}" == *"Deleting 28 files matching .slugignore patterns."* ]]
  [[ -z "$(find "${build_dir}" -name '*.log')" ]]
  [[ -d "${build_dir}/"'$(touch pwned)]"' && -d "${build_dir}/-dir" && -d "${build_dir}/"$'d\n' && -f "${build_dir}/line" && -f "${build_dir}/new" ]]
  [[ -f "${build_dir}/keep.txt" && ! -e pwned && ! -e "${build_dir}/pwned" ]]
}

@test "a file that cannot be removed fails the build" {
  [[ "$(id -u)" -ne 0 ]] || skip "root removes everything"
  mkdir "${build_dir}/locked"
  echo a > "${build_dir}/locked/a.md"
  chmod 555 "${build_dir}/locked"
  slugignore '*.md'
  run bash "${ROOT}/slugbuilder/builder/slugignore.sh" "${build_dir}"
  chmod 755 "${build_dir}/locked"
  [[ "${status}" -ne 0 ]]
}

@test "unsafe patterns are reported in the build output" {
  slugignore '../outside'
  run slugignore_prune "${build_dir}"
  assert_success
  [[ "${output}" == *"Skipping .slugignore pattern '../outside'"* ]]
  [[ "${output}" == *"Deleting 0 files"* ]]
}

@test "no .slugignore is a no-op" {
  run slugignore_prune "${build_dir}"
  assert_success
  [[ -f "${build_dir}/keep.txt" ]]
}

@test "runs as a script with the build directory argument" {
  echo a > "${build_dir}/gone.md"
  slugignore '*.md'
  run bash "${ROOT}/slugbuilder/builder/slugignore.sh" "${build_dir}"
  assert_success
  [[ ! -e "${build_dir}/gone.md" && -f "${build_dir}/keep.txt" ]]
}
