-- leutik-tarik — trace retrieval by projection (migration 005).
--
-- Supersedes the bloom-filter-only decision in ADR 0005, under the exact
-- condition that ADR reserved for the revisit: measurements at real volume.
-- Measured 2026-12-03 (4.8 GiB spans, 17,119 granules, system.query_log):
--
-- * GetTrace (WHERE trace_id = ?): avg 2176 ms, max 9560 ms. The bloom filter
--   prunes 17119 -> 180 granules — its own 1% false-positive rate spread over
--   a table that grew ~8x since ADR 0005 was measured — forcing a ~1.3M-row
--   read and full decompression of every span column per trace-page view.
-- * GetLogs on log_snapshots: avg 20 ms. The list pages ride the sort key and
--   are fast. Only the trace-id lookup regressed.
--
-- A projection ordered by trace_id turns the lookup into primary-key pruning.
-- SELECT * so every column the trace page reads comes from the projection;
-- cost is a second on-disk copy (~4.8 GiB, 183 GiB free at write time).
--
-- ReplacingMergeTree refuses projections unless dedup merges declare what to
-- do with them (Code 344). 'rebuild' re-creates the projection when a merge
-- actually deduplicates rows — rare here, insert_deduplication_token drops
-- redeliveries at the insert — so projection coverage stays complete at a
-- small cost on those merges only. 'drop' would silently lose coverage for
-- the merged part and the optimizer would fall back to the slow main table.
ALTER TABLE spans MODIFY SETTING deduplicate_merge_projection_mode = 'rebuild';
ALTER TABLE spans ADD PROJECTION p_trace_id (SELECT * ORDER BY trace_id);

-- One mutation over the existing data. Blocks until the projection is built;
-- on an empty database (fresh install, CI) this is instant.
ALTER TABLE spans MATERIALIZE PROJECTION p_trace_id;
