# One aggregate event per cluster and search window; retries of the same
# normalized record keep the same messageId for Segment deduplication.
{
  type: "track",
  anonymousId: "anonymous",
  event: "CLI Token Issuances",
  timestamp: .window_end,
  messageId: ("sumo-cli-token-issuances-" + $cluster_id_hash + "-" + .window_start + "-" + .window_end),
  context: {
    library: {name: "segment-bridge", version: "2.0.0"},
    device: {id: $cluster_id_hash}
  },
  properties: {
    clusterIdHash: $cluster_id_hash,
    windowStart: .window_start,
    windowEnd: .window_end,
    count: .count
  }
}
