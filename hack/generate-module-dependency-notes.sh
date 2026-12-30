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

# Merges nested Go module changes into the release notes' dependency lists.
# The upstream release-notes tool (via go-modiff) only diffs the root module, so
# changes in nested modules such as health-probe-proxy are otherwise missed.
#
# Usage: generate-module-dependency-notes.sh <notes-file> <from-rev> <to-rev> [module-dir...]
# Env:
#   GITHUB_TOKEN        token used to read go.mod files from GitHub (required
#                       unless GO_MOD_SOURCE_DIR is set).
#   RELEASE_NOTE_ORG    GitHub org, default kubernetes-sigs.
#   RELEASE_NOTE_REPO   GitHub repo, default cloud-provider-azure.
#   GO_MOD_SOURCE_DIR   read go.mod files from this local git repo instead of
#                       GitHub (revisions must exist locally).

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

ORG=${RELEASE_NOTE_ORG:-kubernetes-sigs}
REPO=${RELEASE_NOTE_REPO:-cloud-provider-azure}

for cmd in go jq; do
  if ! command -v "${cmd}" >/dev/null; then
    echo "ERROR: ${cmd} is required" >&2
    exit 1
  fi
done
if [[ -z "${GO_MOD_SOURCE_DIR:-}" ]] && ! command -v curl >/dev/null; then
  echo "ERROR: curl is required when reading revisions from GitHub" >&2
  exit 1
fi
if [[ -n "${GO_MOD_SOURCE_DIR:-}" ]] && ! command -v git >/dev/null; then
  echo "ERROR: git is required when GO_MOD_SOURCE_DIR is set" >&2
  exit 1
fi

WORKDIR=$(mktemp -d)
trap 'rm -rf "${WORKDIR}"' EXIT

# validate_revision <rev>: fails unless rev resolves to a commit in the repository.
validate_revision() {
  local rev=$1 code encoded_rev
  if [[ -n "${GO_MOD_SOURCE_DIR:-}" ]]; then
    if ! git -C "${GO_MOD_SOURCE_DIR}" rev-parse --verify --quiet --end-of-options "${rev}^{commit}" >/dev/null; then
      echo "ERROR: revision ${rev} does not resolve to a commit in ${GO_MOD_SOURCE_DIR}" >&2
      return 1
    fi
    return 0
  fi

  encoded_rev=$(jq -rn --arg rev "${rev}" '$rev | @uri')
  code=$(curl -sS -o /dev/null -w '%{http_code}' \
    -H "Authorization: Bearer ${GITHUB_TOKEN:-}" \
    -H "Accept: application/vnd.github+json" \
    "https://api.github.com/repos/${ORG}/${REPO}/commits/${encoded_rev}")
  if [[ "${code}" != "200" ]]; then
    echo "ERROR: revision ${rev} could not be resolved in ${ORG}/${REPO} (HTTP ${code})" >&2
    return 1
  fi
}

# fetch_go_mod <rev> <path> <output>: writes the file to output, returns 1 if it does not exist.
fetch_go_mod() {
  local rev=$1 path=$2 out=$3
  if [[ -n "${GO_MOD_SOURCE_DIR:-}" ]]; then
    git -C "${GO_MOD_SOURCE_DIR}" show "${rev}:${path}" >"${out}" 2>/dev/null
    return
  fi
  if [[ -z "${GITHUB_TOKEN:-}" ]]; then
    echo "ERROR: GITHUB_TOKEN is required" >&2
    exit 1
  fi
  local code
  code=$(curl -sS -o "${out}" -w '%{http_code}' \
    -H "Authorization: Bearer ${GITHUB_TOKEN}" \
    -H "Accept: application/vnd.github.raw+json" \
    "https://api.github.com/repos/${ORG}/${REPO}/contents/${path}?ref=${rev}")
  case "${code}" in
    200) return 0 ;;
    404) return 1 ;;
    *)
      echo "ERROR: fetching ${path}@${rev} failed with HTTP ${code}" >&2
      exit 1
      ;;
  esac
}

# module_versions <go.mod>: prints a JSON object {module path: effective version}.
module_versions() {
  local file=$1
  if [[ ! -s "${file}" ]]; then
    echo '{}'
    return
  fi
  go mod edit -json "${file}" | jq '
    (.Replace // []) as $replacements
    | reduce (.Require // [])[] as $module ({};
        ([$replacements[] | select(.Old.Path == $module.Path and .Old.Version == $module.Version)] | first) as $versioned
        | ([$replacements[] | select(.Old.Path == $module.Path and (.Old.Version // "") == "")] | first) as $unversioned
        | ($versioned // $unversioned) as $replacement
        | .[$module.Path] = (if $replacement and ($replacement.New.Version // "") != "" then $replacement.New.Version else $module.Version end))'
}

render_module() {
  local dir=$1 path before after before_versions after_versions
  path="${dir}/go.mod"
  before="${WORKDIR}/before.mod"
  after="${WORKDIR}/after.mod"
  : >"${before}"
  : >"${after}"
  fetch_go_mod "${FROM_REV}" "${path}" "${before}" || : >"${before}"
  if ! fetch_go_mod "${TO_REV}" "${path}" "${after}"; then
    : >"${after}"
  fi
  if [[ ! -s "${before}" && ! -s "${after}" ]]; then
    return 0
  fi

  before_versions=$(module_versions "${before}")
  after_versions=$(module_versions "${after}")
  jq -rn \
    --arg dir "${dir}" --arg path "${path}" \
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
validate_revision "${FROM_REV}"
validate_revision "${TO_REV}"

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
