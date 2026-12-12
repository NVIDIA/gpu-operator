# Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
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

FROM golang:1.27.5@sha256:136941523eae697a27517a6ecc060bdb3638096779dc6159a0760eb4f784a0cd AS builder

ARG GOPROXY="https://proxy.golang.org,direct"
ENV GOPROXY=$GOPROXY

WORKDIR /workspace
# Copy the Go Modules manifests
COPY go.mod go.mod
COPY go.sum go.sum
COPY vendor vendor

# Copy the go source
COPY cmd/must-gather/ cmd/must-gather/
COPY internal/ internal/

# Copy Makefile
COPY Makefile Makefile
COPY *.mk .

# Build
ARG VERSION="unknown"
ARG GIT_COMMIT="unknown"
RUN make cmd-must-gather

# `oc adm must-gather` starts the containers of a plugin image with /bin/bash
# and copies the collected artifacts out with tar, so the plugin needs a base
# image with a shell and coreutils rather than the distroless base of the
# gpu-operator image.
FROM registry.access.redhat.com/ubi9/ubi-minimal:latest@sha256:969c614c9128a36df6652a1b2a4e8cd20f3bb8ee0e95b4a2942389d374e82d74

ARG VERSION="unknown"
ARG GIT_COMMIT="unknown"
ARG GIT_COMMIT_SHA_FULL="unknown"
ARG BUILD_TIMESTAMP

LABEL io.k8s.display-name="NVIDIA GPU Operator must-gather"
LABEL name="NVIDIA GPU Operator must-gather"
LABEL vendor="NVIDIA"
LABEL version="${VERSION}"
LABEL release="N/A"
LABEL summary="Collect NVIDIA GPU Operator diagnostics with oc adm must-gather."
LABEL description="See summary"
LABEL vsc-ref=${GIT_COMMIT}
LABEL org.opencontainers.image.base.name="registry.access.redhat.com/ubi9/ubi-minimal"
LABEL org.opencontainers.image.created="${BUILD_TIMESTAMP}"
LABEL org.opencontainers.image.documentation="https://docs.nvidia.com/datacenter/cloud-native/gpu-operator"
LABEL org.opencontainers.image.revision="${GIT_COMMIT_SHA_FULL}"
LABEL org.opencontainers.image.source="https://github.com/NVIDIA/gpu-operator.git"
LABEL org.opencontainers.image.title="NVIDIA GPU Operator must-gather"
LABEL org.opencontainers.image.vendor="NVIDIA"
LABEL org.opencontainers.image.version="${VERSION}"

RUN microdnf install -y tar && microdnf clean all

COPY --from=builder /workspace/must-gather /usr/bin/gather

USER 1000:1000

COPY LICENSE /licenses/

ENTRYPOINT ["/usr/bin/gather"]
