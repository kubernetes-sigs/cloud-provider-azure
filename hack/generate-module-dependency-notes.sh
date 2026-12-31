#!/usr/bin/env bash
# Copyright 2026 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Merges changes to nested Go modules' declared dependencies into the release notes.
# The upstream release-notes tool (via go-modiff) only diffs the root module, so
# changes in nested modules such as health-probe-proxy are otherwise missed.
#
# Usage: generate-module-dependency-notes.sh <notes-file> <from-rev> <to-rev> [module-dir...]
# Env:
# By default, fetches the two tags from the upstream repository. Set
# GO_MOD_SOURCE_DIR to use revisions already present in a local repository.

set -o errexit
set -o nounset
set -o pipefail

if [[ $# -lt 3 || -z "$2" || -z "$3" ]]; then
  echo "Usage: $0 <notes-file> <from-rev> <to-rev> [module-dir...]" >&2
  exit 1
fi

NOTES_FILE=$1
FROM_REV=$2
TO_REV=$3
shift 3
MODULES=("$@")
if [[ ${#MODULES[@]} -eq 0 ]]; then
  MODULES=(health-probe-proxy)
fi

for cmd in git go jq tar; do
  if ! command -v "${cmd}" >/dev/null; then
    echo "ERROR: ${cmd} is required" >&2
    exit 1
  fi
done

if [[ -n "${GO_MOD_SOURCE_DIR:-}" ]]; then
  source_dir=${GO_MOD_SOURCE_DIR}
else
  source_dir=$(git -C "$(dirname "${BASH_SOURCE[0]}")" rev-parse --show-toplevel)
  from_ref="refs/tags/${FROM_REV}"
  to_ref="refs/tags/${TO_REV}"
  if ! git check-ref-format "${from_ref}" || ! git check-ref-format "${to_ref}"; then
    echo "ERROR: expected valid release tag names: ${FROM_REV}, ${TO_REV}" >&2
    exit 1
  fi
  git -C "${source_dir}" fetch --atomic --no-tags --no-write-fetch-head \
    https://github.com/kubernetes-sigs/cloud-provider-azure.git \
    "${from_ref}:${from_ref}" "${to_ref}:${to_ref}" >&2
  FROM_REV=${from_ref}
  TO_REV=${to_ref}
fi

WORKDIR=$(mktemp -d)
trap 'rm -rf "${WORKDIR}"' EXIT

resolve_revision() {
  local rev=$1
  if ! git -C "${source_dir}" rev-parse --verify --quiet --end-of-options "${rev}^{commit}"; then
    echo "ERROR: revision ${rev} does not resolve to a commit in ${source_dir}" >&2
    return 1
  fi
}

# Print selected versions for requirements declared in this module.
# Use the full snapshot so relative replace paths still resolve.
module_versions() {
  local directory=$1
  if [[ ! -e "${directory}/go.mod" ]]; then
    printf '{}\n'
    return 0
  fi
  (
    cd -- "${directory}" || return 1
    export GOWORK=off
    go mod edit -json > "${WORKDIR}/manifest.json" || return 1
    go list -mod=readonly -m -json all |
      jq -s --slurpfile manifest "${WORKDIR}/manifest.json" '
        ($manifest[0].Require // [] | map({key: .Path, value: true}) | from_entries) as $declared
        | map(select($declared[.Path]) | {key: .Path, value: (.Replace.Version // .Version)})
        | from_entries'
  )
}

render_module() {
  local dir=$1 before_versions after_versions
  if ! before_versions=$(module_versions "${WORKDIR}/before/${dir}"); then
    echo "ERROR: reading dependency versions for ${dir} at ${FROM_REV}" >&2
    return 1
  fi
  if ! after_versions=$(module_versions "${WORKDIR}/after/${dir}"); then
    echo "ERROR: reading dependency versions for ${dir} at ${TO_REV}" >&2
    return 1
  fi

  jq -rn \
    --arg dir "${dir}" --arg path "${dir}/go.mod" \
    --argjson before "${before_versions}" --argjson after "${after_versions}" '
    def group($category; $items):
      if $items == [] then empty else
        "\($category)\t- \($dir) (`\($path)`)",
        ($items[] | "\($category)\t  - \(.)")
      end;
    group("Added"; [$after | keys[] | select($before[.] == null) | "\(.): \($after[.])"]),
    group("Changed"; [$after | keys[] | select($before[.] != null and $before[.] != $after[.]) | "\(.): \($before[.]) → \($after[.])"]),
    group("Removed"; [$before | keys[] | select($after[.] == null) | "\(.): \($before[.])"])'
}

changes="${WORKDIR}/changes"
before_sha=$(resolve_revision "${FROM_REV}")
after_sha=$(resolve_revision "${TO_REV}")
mkdir -- "${WORKDIR}/before" "${WORKDIR}/after"
git -C "${source_dir}" archive "${before_sha}" | tar -xf - -C "${WORKDIR}/before"
git -C "${source_dir}" archive "${after_sha}" | tar -xf - -C "${WORKDIR}/after"

for module in "${MODULES[@]}"; do
  render_module "${module%/}"
done >"${changes}"

if [[ ! -s "${changes}" ]]; then
  cat -- "${NOTES_FILE}"
  exit
fi

# Only merge into the tool's Dependencies section, not similarly named changelog headings.
awk '
  NR == FNR {
    tab = index($0, "\t")
    category = substr($0, 1, tab - 1)
    entries[category] = entries[category] substr($0, tab + 1) "\n"
    next
  }
  /^# / || /^## / { dependencies = ($0 == "## Dependencies") }
  /^# / || /^## / || /^### / { filled = 0 }
  dependencies && /^### / {
    category = substr($0, 5)
    if (category in entries) {
      print
      printf "%s", entries[category]
      delete entries[category]
      filled = 1
      next
    }
  }
  filled && $0 == "_Nothing has changed._" { next }
  { print }
  END {
    for (category in entries) {
      printf "ERROR: missing dependency heading: %s\n", category > "/dev/stderr"
      missing = 1
    }
    if (missing) exit 1
  }
' "${changes}" "${NOTES_FILE}"
