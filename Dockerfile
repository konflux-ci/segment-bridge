# Dockerfile
#
# Container image for the Tekton Results to Segment bridge.
# Fetches PipelineRun metrics from Tekton Results API, transforms them to
# anonymous Segment events, and uploads to Segment (directly or via proxy).
#
# Build:
#   podman build -t segment-bridge .
#
# For local builds (without CI), run ./scripts/prepare-oc-client-for-build.sh then
# build with the deps dir mounted where Konflux mounts the prefetch output:
#   podman build -v "$(pwd)/deps:/cachi2/output/deps:Z" -t segment-bridge .
#
# Usage:
#   podman run --rm \
#     -e TEKTON_RESULTS_API_ADDR=https://tekton-results-api-service:8443 \
#     -e TEKTON_NAMESPACE=default \
#     -e TEKTON_RESULTS_TOKEN="$(kubectl create token default -n default)" \
#     -e SEGMENT_BATCH_API=https://api.segment.io/v1/batch \
#     -e SEGMENT_WRITE_KEY=your-write-key \
#     segment-bridge
#
# Tekton Results TLS (optional):
#   TEKTON_RESULTS_CA_PATH — PEM CA bundle for Results HTTPS only; empty uses image trust store.
#     Mount a custom CA and set the path, e.g.:
#     -v /path/to/results-ca.pem:/etc/ssl/certs/results-ca.pem:ro \
#     -e TEKTON_RESULTS_CA_PATH=/etc/ssl/certs/results-ca.pem
#   TEKTON_RESULTS_INSECURE — default false; true disables Results cert verification (warning logged).
#

# First stage: Extract OpenShift client (oc + kubectl) from prefetched tarball.
# Konflux mounts the Hermeto prefetch output at /cachi2; the tarball is not in the
# build context, so we must use RUN to read from the mounted path (not COPY).
# Only the extracted binaries are copied to the final image.
FROM registry.access.redhat.com/ubi9/ubi-minimal:1782797355 AS oc-client
ARG TARGETARCH
RUN microdnf install -y --nodocs tar gzip && microdnf clean all && rm -rf /var/cache/yum
RUN cp "/cachi2/output/deps/generic/openshift-client-linux-${TARGETARCH:-amd64}-rhel9.tar.gz" /tmp/oc.tar.gz && \
    tar -xzf /tmp/oc.tar.gz -C /tmp && \
    mv /tmp/oc /tmp/kubectl /usr/local/bin/ && \
    rm /tmp/oc.tar.gz

# Second stage: Create the final container image
FROM registry.access.redhat.com/ubi9/ubi-minimal:1782797355

LABEL \
    description="Tekton Results to Segment bridge for anonymous PipelineRun telemetry" \
    io.k8s.description="Tekton Results to Segment bridge for anonymous PipelineRun telemetry" \
    io.k8s.display-name="Segment Bridge" \
    io.openshift.tags="tekton,results,pipelinerun,metrics,konflux,segment,telemetry" \
    summary="This image contains tools and scripts for fetching anonymous \
PipelineRun execution metrics from Tekton Results API and sending them to Segment."

RUN microdnf install -y --nodocs \
        jq \
        bash \
        curl-minimal \
    && microdnf clean all \
    && rm -rf /var/cache/yum

# OpenShift client binaries (from prefetched tarball, extracted in oc-client stage)
COPY --from=oc-client /usr/local/bin/oc /usr/local/bin/kubectl /usr/local/bin/

COPY --chown=root:root --chmod=755 \
    scripts/fetch-tekton-records.sh \
    scripts/fetch-konflux-op-records.sh \
    scripts/fetch-namespace-records.sh \
    scripts/fetch-component-records.sh \
    scripts/fetch-application-records.sh \
    scripts/fetch-release-records.sh \
    scripts/fetch-sumo-cli-login-counts.sh \
    scripts/get-konflux-public-info.sh \
    scripts/tekton-to-segment.sh \
    scripts/sumo-to-segment.sh \
    scripts/segment-uploader.sh \
    scripts/segment-mass-uploader.sh \
    scripts/mk-segment-batch-payload.sh \
    scripts/tekton-main-job.sh \
    scripts/sumo-main-job.sh \
    /usr/local/bin/

COPY --chown=root:root --chmod=644 scripts/jq/ /usr/local/bin/jq/
COPY --chown=root:root --chmod=644 scripts/lib/konflux-public-info.sh /usr/local/bin/lib/konflux-public-info.sh
COPY --chown=root:root --chmod=644 scripts/lib/toggle.sh /usr/local/bin/lib/toggle.sh
COPY --chown=root:root --chmod=644 scripts/lib/segment-sink.sh /usr/local/bin/lib/segment-sink.sh
COPY --chown=root:root --chmod=644 scripts/lib/sumo-*.sh /usr/local/bin/lib/
COPY --chown=root:root --chmod=644 scripts/sumo-cli-login-counts.query /usr/local/bin/

COPY --chown=root:root --chmod=644 LICENSE /licenses/LICENSE

ENV TEKTON_RESULTS_API_ADDR="https://localhost:8443"
ENV TEKTON_NAMESPACE=""
ENV TEKTON_LIMIT="100"
# TEKTON_RESULTS_CA_PATH — optional PEM CA for Results HTTPS; empty uses image trust store.
# TEKTON_RESULTS_INSECURE — default false; true skips Results TLS verify (emergency only).

# CLUSTER_ID is not set in the image. The Tekton pipeline resolves it through
# get-konflux-public-info.sh (public-info clusterId, then kube-system UID).
# Sumo prefers ClusterVersion over public-info, unless CLUSTER_ID is explicit;
# it never falls back to the namespace UID. Its audit filter and event hash use
# that OpenShift UUID; hashes match Tekton only when both resolve the same ID.
# The deployment supplies SUMO_AUDIT_INDEX and credentials.

# Segment configuration
# URL can point to Segment directly or to a proxy endpoint
ENV SEGMENT_BATCH_API="https://api.segment.io/v1/batch"
ENV SEGMENT_RETRIES="3"
#
# Authentication: Always required via .netrc file (two deployment modes):
#   1. Direct to Segment: .netrc contains "machine api.segment.io"
#   2. Via proxy: .netrc contains "machine <proxy-host>"
#
# Two options to provide credentials:
#   Option 1: Set SEGMENT_WRITE_KEY - either job entrypoint generates a temp
#             .netrc file from it automatically.
# ENV SEGMENT_WRITE_KEY=""
#   Option 2: Mount a .netrc file and set CURL_NETRC path directly.
# ENV CURL_NETRC="/usr/local/etc/segment/netrc"

USER 1001

ENTRYPOINT ["/usr/local/bin/tekton-main-job.sh"]
