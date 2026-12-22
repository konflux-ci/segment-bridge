# segment-bridge
<!-- markdownlint-disable-next-line MD013 -->
![GitHub commit check runs](https://img.shields.io/github/check-runs/konflux-ci/segment-bridge/main?nameFilter=Konflux%20kflux-prd-rh02%20%2F%20segment-bridge-on-push&label=Build) ![GitHub commit check runs](https://img.shields.io/github/check-runs/konflux-ci/segment-bridge/main?nameFilter=Red%20Hat%20Konflux%20%2F%20segment-bridge-enterprise-contract%20%2F%20segment-bridge&label=EC)

Bridge anonymous [Tekton](https://tekton.dev/) PipelineRun telemetry from Konflux
clusters into [Segment][1] (and downstream analytics such as Amplitude).

```mermaid
flowchart TB
    subgraph A["Konflux cluster"]
        A1["Tekton Results API"]
        A2["Kubernetes API"]
    end

    subgraph B["segment-bridge container"]
        B1["fetch-tekton-records.sh"]
        B1b["fetch-konflux-op-records.sh"]
        B1c["fetch-namespace-records.sh"]
        B1d["fetch-component-records.sh"]
        B1e["fetch-application-records.sh"]
        B1f["fetch-release-records.sh"]
        B2["get-konflux-public-info.sh"]
        B3["tekton-to-segment.sh"]
        subgraph B4["segment-mass-uploader.sh"]
            B4C([split])
            B4A([segment-uploader.sh])
            B4B([mk-segment-batch-payload.sh])
            B4C--"Segment events (~490KB batches)"-->B4A
            B4A--"events"-->B4B--"batch payload"-->B4A
        end
        B1 --> B2
        B1b --> B2
        B1c --> B2
        B1d --> B2
        B1e --> B2
        B1f --> B2
        B2 --> B3
        B3 --> B4
    end

    A1 --> B1
    A2 --> B1b
    A2 --> B1c
    A2 --> B1d
    A2 --> B1e
    A2 --> B1f

    G([Segment])
    H[(Amplitude)]
    B4 --> G --> H
```

**Note:** If you cannot see the drawing above in GitHub, make sure you are not
blocking JavaScript from *viewscreen.githubusercontent.com*.

The container entrypoint [`tekton-main-job.sh`](scripts/tekton-main-job.sh)
orchestrates: fetch PipelineRun records and related cluster context, enrich with
public Konflux metadata, map to Segment batch events, then upload in chunks.

## Quick Start

```bash
make setup   # install toolchain (mise), pre-commit hooks
make test    # run all Go tests
make lint    # golangci-lint
```

See [CONTRIBUTING.md](CONTRIBUTING.md) for the full development guide.

## Installation

**Prerequisites:**

- [mise](https://mise.jdx.dev/) (installs Go, kubectl, oc, Python automatically)
- [Podman](https://podman.io/) (for building/running the container image)
- curl, jq (typically pre-installed on Linux/macOS)

**Setup from a fresh clone:**

```bash
git clone https://github.com/konflux-ci/segment-bridge.git
cd segment-bridge
make setup
```

`make setup` installs all pinned tool versions via mise and configures
pre-commit hooks. Run `make help` to see all available targets.

## Usage

**Build and run the container image locally:**

```bash
# Prepare the OpenShift client tarball (one-time)
./scripts/prepare-oc-client-for-build.sh

# Build the image
podman build -v "$(pwd)/deps:/cachi2/output/deps:Z" -t segment-bridge .

# Run (adjust env vars for your cluster)
podman run --rm \
  -e TEKTON_RESULTS_API_ADDR=https://tekton-results-api-service:8443 \
  -e TEKTON_NAMESPACE=default \
  -e TEKTON_RESULTS_TOKEN="$(kubectl create token default -n default)" \
  -e SEGMENT_WRITE_KEY=your-write-key \
  segment-bridge

# With a custom CA for the Results API, mount the PEM bundle and set TEKTON_RESULTS_CA_PATH:
podman run --rm \
  -v /path/to/results-ca.pem:/etc/ssl/certs/results-ca.pem:ro \
  -e TEKTON_RESULTS_CA_PATH=/etc/ssl/certs/results-ca.pem \
  ... \
  segment-bridge
```

Fetch uses the Tekton Results HTTP REST API (not the `tkn-results` gRPC
CLI). If you previously set `TEKTON_RESULTS_API_ADDR` to a gRPC endpoint
(`*:50051`), update it to the HTTPS REST endpoint (typically `:8443`).

See the [`Dockerfile`](Dockerfile) header for additional usage examples.

### Sumo CLI login counts

The optional Sumo collector sends a cluster's CLI OAuth token issuance count for
its last four hours to Segment. It counts successful browser-based OpenShift CLI
token issuances with a loopback callback, deduplicated by audit ID. It does not
count all logins or unique users. Fetching, validation, transformation, and
upload retries all run in Segment Bridge.

Supply `SUMO_ACCESS_ID`, `SUMO_ACCESS_KEY`, and Segment credentials
(`SEGMENT_WRITE_KEY` or a mounted `CURL_NETRC`), then select your audit index:

```bash
export SUMO_AUDIT_INDEX=example_audit_index
# Optional: choose an approved Sumo Logic regional HTTPS API endpoint.
export SUMO_API_BASE=https://api.sumologic.com/api
scripts/sumo-main-job.sh
```

The jobs share a metadata helper but use different identity lookup orders:

- Tekton: explicit `CLUSTER_ID`, then `konflux-public-info` `clusterId`, then
  the `kube-system` namespace UID. This preserves existing Tekton event hashes.
- Sumo: explicit `CLUSTER_ID`, then OpenShift `ClusterVersion.spec.clusterID`,
  then `konflux-public-info` `clusterId`. It never uses the namespace UID as a
  fallback: its UUID must match the audit log's `openshift.cluster_id`.

The jobs' `clusterIdHash` values match only when they resolve the same raw ID.
Without public-info, Tekton uses the namespace UID while Sumo uses the OpenShift
audit UUID. To align them, explicitly configure Tekton with the audit UUID;
changing an existing Tekton identity also changes its event hashes. Set Sumo's
`CLUSTER_ID` explicitly when collecting outside the target cluster. That same
raw ID scopes the Sumo query and produces its anonymous Segment hash; it is never
sent to Segment. Invalid configuration fails before the Sumo API is called;
results for other clusters or duplicate aggregates are rejected. No matches
produce no event.

The optional [`config/sumo/`](config/sumo/) Kustomize overlay deploys the
existing hourly job and a separate Sumo job every four hours UTC. Provision
these Secrets in `segment-bridge` before using it:

- `segment-bridge-config`: `SEGMENT_WRITE_KEY` and optionally `SEGMENT_BATCH_API`.
- `segment-bridge-sumo-config`: `SUMO_ACCESS_ID`, `SUMO_ACCESS_KEY`,
  `SUMO_AUDIT_INDEX`, and optionally `SUMO_API_BASE` and `CLUSTER_ID`.

The Sumo container imports only the two Segment keys from `segment-bridge-config`;
Tekton settings such as `CLUSTER_ID` are not inherited from that Secret. All keys
in `segment-bridge-sumo-config` are specific to the Sumo container.
`SUMO_API_BASE` accepts only the documented Sumo Logic API endpoints with `/api`
at `api.sumologic.com` or `api.<region>.sumologic.com`, where `<region>` is `au`,
`ca`, `ch`, `de`, `esc`, `eu`, `fed`, `jp`, `kr`, or `us2`. Trailing slashes are
accepted; custom hosts, ports, and paths are rejected before credentials are sent.
See [Sumo Logic's endpoint list](https://www.sumologic.com/help/docs/api/about-apis/getting-started/).

Secrets may be provisioned directly or by your secret management integration.
Environment variables and Secret references use standard Kubernetes mechanisms;
patch the container for custom CA mounts or other deployment settings. Sumo uses
the dedicated `segment-bridge-sumo` ServiceAccount. Its default grant allows only
`get` on the `version` ClusterVersion; the optional grant below enables access
to `konflux-info/konflux-public-info`. It has no Tekton resource or namespace
permissions. Deployments that supply Sumo's `CLUSTER_ID` explicitly can patch its
Pod spec with
`automountServiceAccountToken: false` to disable Kubernetes API credentials.
No operator implementation is needed to run the collector:

```bash
kubectl apply -k config/sumo
```

If `konflux-info` exists and ConfigMap fallback is needed, apply the optional
namespaced grant before enabling the collector:

```bash
kubectl apply -f config/sumo/public-info-rbac.yaml
```

This Role permits only `get` on `konflux-info/konflux-public-info`, with no access
to ConfigMaps in other namespaces. The default overlay omits it so OpenShift
installations without the Konflux operator do not require or create `konflux-info`.

Integrations embedding Sumo directly must include both `config/sumo/rbac.yaml`
and `config/sumo/cronjob.yaml`; the CronJob requires the dedicated ServiceAccount
even when `CLUSTER_ID` is explicit and token mounting is disabled. Create or reuse
the `segment-bridge` namespace. To deploy only Sumo using the upstream resources:

```bash
kubectl apply -f config/base/namespace.yaml \
  -f config/sumo/rbac.yaml \
  -f config/sumo/cronjob.yaml
```

When migrating from `config/sumo-cronjob.yaml`, update the embedded resource list
to include the new RBAC manifest as well as the CronJob. Include
`config/sumo/public-info-rbac.yaml` only when the optional fallback is needed.

A Konflux operator can embed these upstream manifests, pin the published image,
and expose job enablement, suspension, resources, and environment overrides.
Cluster discovery and Sumo validation belong to this repository. Disabling Sumo
through a deployment leaves the hourly collector available.

Each Sumo run uses a trailing four-hour window ending at startup. Overlapping
runs must not be summed as independent intervals. Validate against a test Segment
source, and suspend or drain any previous collector before enabling a replacement.

## Environment variables

| Variable | Default | Used by | Description |
|----------|---------|---------|-------------|
| `TEKTON_RESULTS_API_ADDR` | `https://localhost:8443` | `fetch-tekton-records.sh` | Tekton Results HTTP REST API base URL (include `http://` or `https://`) |
| `TEKTON_RESULTS_TOKEN` | *(empty)* | `fetch-tekton-records.sh` | Bearer token for the Results API; when unset, read from `SA_TOKEN_PATH` |
| `TEKTON_RESULTS_CA_PATH` | *(empty)* | `fetch-tekton-records.sh` | Optional PEM CA bundle for only the Tekton Results HTTPS request; empty uses the image trust store |
| `TEKTON_RESULTS_INSECURE` | `false` | `fetch-tekton-records.sh` | When `true` (lowercase only), disables Results certificate verification and logs a warning; emergency compatibility use only |
| `SA_TOKEN_PATH` | `/var/run/secrets/kubernetes.io/serviceaccount/token` | `fetch-tekton-records.sh` | Service account token file used when `TEKTON_RESULTS_TOKEN` is unset |
| `TEKTON_NAMESPACE` | `-` (all namespaces) | `fetch-tekton-records.sh` | Namespace passed to the Results API parent path |
| `TEKTON_LIMIT` | `100` | `fetch-tekton-records.sh` | Maximum PipelineRun records fetched per API page |
| `TEKTON_MAX_PAGES` | `100` | `fetch-tekton-records.sh` | Maximum pages before pagination stops |
| `TEKTON_CURSOR` | *(none)* | `fetch-tekton-records.sh` | Override create_time cursor (RFC3339); skips ConfigMap read when set |
| `TEKTON_CURSOR_CONFIGMAP` | `segment-bridge-cursor` | `fetch-tekton-records.sh` | ConfigMap name for cursor persistence between runs |
| `TEKTON_CURSOR_NAMESPACE` | `segment-bridge` | `fetch-tekton-records.sh` | Namespace of the cursor ConfigMap |
| `KUBECTL` | auto (`kubectl`, then `oc`) | fetch/get scripts | Kubernetes CLI; set to empty string to disable auto-detection in `fetch-tekton-records.sh` |
| `NAMESPACE_RECENT_HOURS` | `4` | `fetch-namespace-records.sh` | Only emit tenant namespaces created or updated within this many hours |
| `COMPONENT_RECENT_HOURS` | `4` | `fetch-component-records.sh` | Only emit AppStudio Components created within this many hours |
| `APPLICATION_RECENT_HOURS` | `4` | `fetch-application-records.sh` | Only emit AppStudio Applications created or updated within this many hours |
| `RELEASE_RECENT_HOURS` | `4` | `fetch-release-records.sh` | Only emit AppStudio Releases created within this many hours |
| `CLUSTER_ID` | discovered for both jobs | Shared metadata helper, Tekton and Sumo transforms | Explicit override for cluster identity; Sumo requires the OpenShift audit UUID. Never sent raw. |
| `SUMO_AUDIT_INDEX` | *(required)* | `sumo-main-job.sh` and Sumo fetcher | Your Sumo audit index. No default. |
| `SUMO_API_BASE` | `https://api.sumologic.com/api` | Sumo fetcher | Approved Sumo Logic regional HTTPS API endpoint with `/api`; no custom host, port, or path. |
| `KONFLUX_VERSION` | *(auto)* | `tekton-to-segment.sh` | Optional Konflux version property on Segment events |
| `KUBERNETES_VERSION` | *(auto)* | `tekton-to-segment.sh` | Optional Kubernetes version property on Segment events |
| `SEGMENT_WRITE_KEY` | *(none)* | both job entrypoints | Segment write key; when set, a temporary `.netrc` is generated for upload |
| `SEGMENT_BATCH_API` | `https://api.segment.io/v1/batch` | `segment-uploader.sh`, both job entrypoints | Segment batch API URL (direct or proxy) |
| `CURL_NETRC` | *(unset; standalone uploader defaults to `$HOME/.netrc`)* | `segment-uploader.sh`, `segment-sink.sh` (both job entrypoints) | Netrc file for HTTP Basic auth. Job entrypoints use a supplied file unless `SEGMENT_WRITE_KEY` is set, in which case the shared sink creates a private temporary netrc. |
| `SUMO_ACCESS_ID` | *(required)* | `sumo-main-job.sh` / standalone Sumo fetcher | Dedicated Sumo access ID supplied by the deployment |
| `SUMO_ACCESS_KEY` | *(required)* | `sumo-main-job.sh` / standalone Sumo fetcher | Dedicated Sumo access key supplied by the deployment |
| `SUMO_AUTH_CONFIG_FILE` | *(empty)* | Sumo fetcher | Private curl auth file supplied by `sumo-main-job.sh` instead of raw credentials; the caller owns cleanup |
| `SUMO_CA_CERT_PATH` | *(empty)* | standalone Sumo fetcher | Optional CA bundle for the Sumo HTTPS endpoint |
| `SUMO_SEARCH_TIMEOUT_SECONDS` | `3600` | standalone Sumo fetcher | Overall search timeout in seconds (maximum `86400`) |
| `SUMO_RECORDS_PAGE_SIZE` | `10000` | standalone Sumo fetcher | Aggregate records per page (maximum `10000`) |
| `SEGMENT_RETRIES` | `3` | `segment-uploader.sh` | Number of upload retries on failure |
| `SEGMENT_BATCH_DATA_SIZE` | `501760` (490 KiB) | `segment-mass-uploader.sh` | Maximum bytes per upload batch |
| `HEARTBEAT_TIMESTAMP` | current UTC time | `tekton-to-segment.sh` | RFC3339 timestamp for the heartbeat event |
| `FETCH_PIPELINERUNS` | `true` | `tekton-main-job.sh` | Set to `false` to skip PipelineRun fetch |
| `FETCH_OPERATOR` | `true` | `tekton-main-job.sh` | Set to `false` to skip operator CR fetch |
| `FETCH_NAMESPACES` | `true` | `tekton-main-job.sh` | Set to `false` to skip namespace fetch |
| `FETCH_COMPONENTS` | `true` | `tekton-main-job.sh` | Set to `false` to skip component fetch |
| `FETCH_APPLICATIONS` | `true` | `tekton-main-job.sh` | Set to `false` to skip application fetch |
| `FETCH_RELEASES` | `true` | `tekton-main-job.sh` | Set to `false` to skip release fetch |
| `EMIT_HEARTBEAT` | `true` | `tekton-to-segment.sh` | Set to `false` to skip the Segment Bridge Heartbeat |

**Note:** `TEKTON_RESULTS_INSECURE=true` takes precedence over
`TEKTON_RESULTS_CA_PATH` — the CA file is ignored when insecure mode is
enabled.

Integration test variables (`SEGMENT_BRIDGE_TEST_IMAGE`,
`SEGMENT_BRIDGE_TEST_CONTAINER_RUNTIME`) are documented in
[CONTRIBUTING.md](CONTRIBUTING.md). Test time overrides `NAMESPACE_NOW_ISO`,
`COMPONENT_NOW_ISO`, `APPLICATION_NOW_ISO` and `RELEASE_NOW_ISO` are documented
in script headers for `fetch-namespace-records.sh`, `fetch-component-records.sh`,
`fetch-application-records.sh` and `fetch-release-records.sh`.

## Deployment

- Kubernetes manifests: [`config/`](config/) (Kustomize base)
- The CronJob runs the published image entrypoint automatically
- Requires a `segment-bridge-config` Secret with `SEGMENT_WRITE_KEY`
  (Secret is `optional: true` — pod starts without it, but uploads are skipped).
  Optional per-source toggles (`FETCH_*`, `EMIT_HEARTBEAT`) live in the same
  Secret; only the literal value `false` (case-insensitive) disables a source.
- Segment [deduplicates events][ES1] via `messageId`, so resending is safe
- The uploader splits into ~500 KB [batch calls][ES3] and retries failures

Create the Secret:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: segment-bridge-config
  namespace: segment-bridge
stringData:
  SEGMENT_WRITE_KEY: "<your-segment-write-key>"
  # Optional. Only the literal value "false" (any case) disables a source.
  # FETCH_PIPELINERUNS: "true"
  # FETCH_OPERATOR: "true"
  # FETCH_NAMESPACES: "true"
  # FETCH_COMPONENTS: "true"
  # FETCH_APPLICATIONS: "true"
  # FETCH_RELEASES: "true"
  # EMIT_HEARTBEAT: "true"
```

[1]: https://app.segment.com
[ES1]: https://segment.com/blog/exactly-once-delivery/
[ES3]: https://segment.com/docs/connections/sources/catalog/libraries/server/http-api/#batch

## Contributing

Please refer to the [contribution guide](./CONTRIBUTING.md).
