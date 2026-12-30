#!/usr/bin/env bash
# Copyright 2022 The Kubernetes Authors.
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

RELEASE=$1
OUTPUT=${2:-release-notes.md}
UPDATE_SITE=${3:-false}

RELEASE_NOTES_VERSION=v0.21.1
SCRIPT_ROOT=$(dirname "${BASH_SOURCE[0]}")
# Nested Go modules included in the release notes' dependency lists.
EXTRA_MODULES=${RELEASE_NOTE_EXTRA_MODULES:-health-probe-proxy}

install_cli() {
  GOPATH_BIN="$(go env GOPATH)/bin"
  export PATH="${GOPATH_BIN}:${PATH}"
  if ! [[ -x "$(command -v release-notes)" ]] || \
     ! go version -m "$(command -v release-notes)" 2>/dev/null | \
       grep -qE "^[[:space:]]+mod[[:space:]]+k8s.io/release[[:space:]]+${RELEASE_NOTES_VERSION}([[:space:]]|$)"; then
    echo "CLI release-notes ${RELEASE_NOTES_VERSION} not found, installing..."
    if ! GOBIN="${GOPATH_BIN}" GO111MODULE=on go install "k8s.io/release/cmd/release-notes@${RELEASE_NOTES_VERSION}"; then
      echo "ERROR: failed to install release-notes ${RELEASE_NOTES_VERSION}" >&2
      exit 1
    fi
  else
    echo "CLI release-notes ${RELEASE_NOTES_VERSION} found, skip installing."
  fi
}

generate() {
  FROM_TAG=$1
  TO_TAG=$2
  BRANCH=$3
  echo "Generating release notes for ${FROM_TAG}..${TO_TAG} on branch ${BRANCH}"

  rm -f "${OUTPUT}"
  release-notes generate \
    --repo=cloud-provider-azure \
    --org=kubernetes-sigs \
    --branch="${BRANCH}" \
    --start-rev="${FROM_TAG}" \
    --end-rev="${TO_TAG}" \
    --markdown-links=true \
    --output="${OUTPUT}"

  if [[ ! -s "${OUTPUT}" ]]; then
    echo "ERROR: release-notes did not produce output at ${OUTPUT}" >&2
    echo "       verify GITHUB_TOKEN access and release/tag inputs." >&2
    exit 1
  fi

  local notes
  local -a modules
  read -r -a modules <<< "${EXTRA_MODULES}"
  if ! notes=$(bash "${SCRIPT_ROOT}/generate-module-dependency-notes.sh" "${OUTPUT}" "${FROM_TAG}" "${TO_TAG}" "${modules[@]}"); then
    echo "ERROR: failed to generate nested module dependency notes" >&2
    exit 1
  fi

  read -r -d '' HEAD <<EOF
Full Changelog: [${FROM_TAG}..${TO_TAG}](https://github.com/kubernetes-sigs/cloud-provider-azure/compare/${FROM_TAG}...${TO_TAG})
EOF

  printf '%s\n\n%s\n' "${HEAD}" "${notes}" > "${OUTPUT}" || return 1

  if [[ "${UPDATE_SITE}" = "true" ]]; then
    echo "Generating site content for ${TO_TAG}: content/en/blog/releases/${TO_TAG}.md"
    read -r -d '' SITE_HEAD <<EOF
---
title: ${TO_TAG}
linkTitle: ${TO_TAG}
date: $(date '+%Y-%m-%d')
description: Cloud Provider Azure ${TO_TAG}
---
EOF
    printf '%s\n\n%s\n\n%s\n' "${SITE_HEAD}" "${HEAD}" "${notes}" > "content/en/blog/releases/${TO_TAG}.md"
  fi
}

help() {
  echo "Usage: $0 <release> [output] [update_site]"
  echo "  release: release tag, e.g. v1.21.0."
  echo "  output: output file, default to release-notes.md."
  echo "  update_site: update site content, default to false."
  echo "  GITHUB_TOKEN: The GitHub token to use for API requests. (required environment variable)"
  echo "  RELEASE_NOTE_EXTRA_MODULES: Space-separated nested module dirs to diff, default to health-probe-proxy."
  echo "Example: $0 v1.21.0"
  echo "Example: $0 v1.21.0 release-notes.md true"
}

main() {
  if [[ -z "${RELEASE}" || -z "${GITHUB_TOKEN}" ]]; then
    help
    exit 1
  fi

  install_cli

  VERSION="${RELEASE#[vV]}"
  VERSION_MAJOR="${VERSION%%\.*}"
  VERSION_MINOR="${VERSION#*.}"
  VERSION_MINOR="${VERSION_MINOR%.*}"
  VERSION_PATCH="${VERSION##*.}"
  BRANCH=release-${VERSION_MAJOR}.${VERSION_MINOR}

  # when release a new minor version, generate release note from the last minor version
  # example:
  #   when release v1.21.0, generate release note from v1.20.0 (v1.20.0..v1.21.0)
  #   when release v1.21.3, generate release note from v1.21.2 (v1.21.2..v1.21.3)
  if [[ "${VERSION_PATCH}" = "0" ]]; then
    START_TAG=v${VERSION_MAJOR}.$((VERSION_MINOR-1)).0
  else
    START_TAG=v${VERSION_MAJOR}.${VERSION_MINOR}.$((VERSION_PATCH-1))
  fi
  END_TAG=${RELEASE}

  generate "${START_TAG}" "${END_TAG}" "${BRANCH}"
}

main
