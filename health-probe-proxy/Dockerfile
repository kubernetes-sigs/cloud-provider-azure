# Copyright 2023 The Kubernetes Authors.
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

# syntax=docker/dockerfile:1

FROM --platform=linux/amd64 mcr.microsoft.com/oss/go/microsoft/golang:1.27.4-1-bookworm@sha256:b77a6f88a35209bc77f807c963242b8b49cef2403dfb3a29ced302f1fadb1fd7 AS builder

ARG MS_GO_NOSYSTEMCRYPTO
ARG ARCH=amd64
ENV MS_GO_NOSYSTEMCRYPTO=${MS_GO_NOSYSTEMCRYPTO}

WORKDIR /go/src/health-probe-proxy
COPY . .

# Cache the go build into the Go compiler cache folder so we benefit from compiler caching across docker build calls.
# Drop any host-built bin/ copied in by COPY . . so the binary is always built here.
RUN --mount=type=cache,target=/root/.cache/go-build \
    rm -rf bin && make bin/health-probe-proxy ARCH=${ARCH}

FROM gcr.io/distroless/base:latest@sha256:9ef50bca108839d5986e4d84b7f7b2d79024c9293b7c35b162c6c55485bd5868
COPY --from=builder /go/src/health-probe-proxy/bin/health-probe-proxy /usr/local/bin/health-probe-proxy
ENTRYPOINT [ "/usr/local/bin/health-probe-proxy" ]
