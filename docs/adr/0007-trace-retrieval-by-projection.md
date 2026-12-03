# ADR 0007 — Trace retrieval by projection

Status: accepted (supersedes ADR 0005's "no projection" decision).
Date: 2026-12-03. Measured on ClickHouse 26.10.5, production data: 4.8 GiB spans,
17,119 granules, 43 active parts.

## Problem

ADR 0005 chose a `bloom_filter(0.01)` skip index on `trace_id` over a
projection, on numbers measured at 2M spans where latency could not
discriminate (4–15 ms per variant). It kept one door open: "revisit with a
projection only if measurements at real volume demand it."

Real volume demanded it. From `system.query_log`, 2026-12-02..03:

- `GetTrace` (`WHERE trace_id = ?`): **avg 2176 ms, max 9560 ms** (14 runs).
  Every trace-page view paid this.
- `EXPLAIN indexes=1`: the bloom filter prunes 17119 → 180 granules. That is
  the filter working as designed — a 1% false-positive rate applied to 17k
  granules selects ~180 of them — but at this table size the false positives
  alone force a ~1.3M-row read and full decompression of 44 span columns
  (including the `attributes` map) per page view.
- The list pages are fast: they ride the sort key
  `(service_name, http_route, start_time)`. Only the trace-id lookup regressed,
  and it regressed ~100x vs the ADR 0005 measurements, because the scan scope
  scales with table size exactly as ADR 0005 warned.

## Options measured

| Option | Expected granules read | Wall-clock | Verdict |
|---|---|---|---|
| bloom_filter(0.01), current | ~180/17119, linear in table size | 2.2–9.6 s | regressed |
| bloom_filter(0.001) re-materialized | ~18/17119 | est. ~200 ms | cheap, still a skip index: false positives grow with data again |
| projection `p_trace_id (SELECT * ORDER BY trace_id)` | primary-key pruning, ~O(trace) | ms | **chosen** |

## Decision

`ALTER TABLE spans ADD PROJECTION p_trace_id (SELECT * ORDER BY trace_id)` +
`MATERIALIZE PROJECTION` (migration 005). `GetTrace` needs no code change: the
optimizer prefers the projection for the single-predicate trace-id query and
leaves the sort-key list reads on the main table.

## Consequences

- ~4.8 GiB extra on disk (183 GiB free at the time of writing); inserts pay a
  projection-maintenance cost on merge.
- Fresh installs build the projection while empty (instant); the CI
  ClickHouse job exercises migration 005 on every build.
- The bloom index stays: the projection is consulted for `WHERE trace_id`
  queries, the index remains a fallback for any query shape the optimizer
  does not map onto the projection.
- The same trap can recur on `log_snapshots` if it grows; its sort key already
  carries `trace_id` in position 2, so no equivalent change is expected there.
