package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/shohiebsense/leutik-tarik/internal/model"
)

// ClickHouse talks to ClickHouse over its HTTP interface. The native driver is
// deliberately not used: inserts and reads here are plain SQL, and one fewer
// dependency is one fewer thing to keep compatible (build prompt §4).
type ClickHouse struct {
	base   string
	client *http.Client
	// migrateTable is the bookkeeping table for migrations; empty means the
	// default. Overridable so integration tests do not share real history.
	migrateTable string
}

// NewClickHouse returns a store writing to the ClickHouse HTTP endpoint, e.g.
// http://127.0.0.1:8123.
func NewClickHouse(baseURL string) (*ClickHouse, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("clickhouse url: %w", err)
	}
	if u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("clickhouse url needs scheme and host, got %q", baseURL)
	}
	return &ClickHouse{
		base: strings.TrimSuffix(baseURL, "/"),
		client: &http.Client{
			// Inserts on a large batch can be slow; reads are bounded by the
			// query itself. One timeout for both, generous but finite.
			Timeout: 60 * time.Second,
		},
	}, nil
}

// Ping verifies the endpoint answers. It deliberately does not go through
// query(): the reply to `SELECT 1` is not a row set we want to decode.
func (c *ClickHouse) Ping(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/ping", nil)
	if err != nil {
		return err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("ping: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("ping: http %d", resp.StatusCode)
	}
	return nil
}

func (c *ClickHouse) Insert(ctx context.Context, records []model.Record) error {
	if len(records) == 0 {
		return nil
	}
	var body bytes.Buffer
	enc := json.NewEncoder(&body)
	for _, r := range records {
		if err := enc.Encode(toRow(r)); err != nil {
			return fmt.Errorf("encode row: %w", err)
		}
	}

	// Retry idempotency: the token is derived from the payload, so a repeated
	// delivery of the same batch is dropped by ClickHouse instead of doubling
	// the rows. Requires non_replicated_deduplication_window (migration 002).
	sum := sha256.Sum256(body.Bytes())
	token := hex.EncodeToString(sum[:16])

	insertURL := fmt.Sprintf("%s/?query=%s&insert_deduplication_token=%s",
		c.base,
		url.QueryEscape("INSERT INTO spans FORMAT JSONEachRow"),
		url.QueryEscape(token))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, insertURL, bytes.NewReader(body.Bytes()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("insert: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return fmt.Errorf("insert: http %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

func (c *ClickHouse) ListOperations(ctx context.Context, q Query) ([]model.Span, error) {
	where, args := operationsWhere(q)

	// ReplacingMergeTree can hold duplicate rows until a merge, so collapse
	// them here. LIMIT 1 BY is cheaper than FINAL (measured 1 vs seconds at
	// scale) and needs no extra pass.
	sql := fmt.Sprintf(`SELECT %s FROM spans WHERE %s ORDER BY start_time DESC LIMIT 1 BY trace_id, span_id LIMIT %d`,
		rowColumns, where, q.limit())

	return c.query(ctx, sql, args)
}

// operationsWhere builds the shared filter for both operations reads (the flat
// trace list and the grouped directory). One source so a filter change cannot
// half-apply to one view and not the other.
func operationsWhere(q Query) (string, []any) {
	var where []string
	var args []any
	// An operation is something that received work. A client span with no
	// parent (a background Redis call, a scheduled DB job) is a dependency that
	// happens to be a root - listing it as an operation buries the real one.
	where = append(where, "parent_span_id = ''", "kind != 'client'", "kind != 'producer'")
	if !q.IncludeBackground {
		// Entry points only: an instrumented worker emits a root span every tick,
		// and those bury the requests this list exists to show.
		where = append(where, "(kind = 'server' OR http_route != '')")
	}
	if q.Service != "" {
		where = append(where, "service_name = ?")
		args = append(args, q.Service)
	}
	if q.Route != "" {
		// Contains, case-insensitively: matching the whole route meant recalling
		// otelgin's exact form (/jam/customers/:customerId/period-pass/active)
		// before the filter would return anything.
		where = append(where, "positionCaseInsensitive(http_route, ?) > 0")
		args = append(args, q.Route)
	}
	if q.Method != "" {
		where = append(where, "http_method = ?")
		args = append(args, q.Method)
	}
	if q.Outcome != "" {
		where = append(where, "outcome = ?")
		args = append(args, q.Outcome)
	}
	if q.Text != "" {
		// One box, because the viewer arrives holding a token, a trace id or a
		// customer id and should not have to say which one it is. attributes
		// carries the captured body and route params, which is where a media
		// token and a customer id actually live.
		where = append(where, `(position(trace_id, ?) > 0
			OR position(service_name, ?) > 0
			OR position(http_route, ?) > 0
			OR position(name, ?) > 0
			OR position(status_message, ?) > 0
			OR position(toString(attributes), ?) > 0)`)
		for range 6 {
			args = append(args, q.Text)
		}
	}
	if !q.From.IsZero() {
		where = append(where, "start_time >= ?")
		args = append(args, chTime(q.From))
	}
	if !q.To.IsZero() {
		where = append(where, "start_time <= ?")
		args = append(args, chTime(q.To))
	}
	if !q.Cursor.IsZero() {
		where = append(where, "start_time < ?")
		args = append(args, chTime(q.Cursor))
	}
	return strings.Join(where, " AND "), args
}

// GroupOperations collapses the window's operations into one row per request
// identity (service + method + route). The directory view's query: same filters
// as ListOperations, aggregated, so the page shows categories instead of a
// trace repeating the same endpoint.
func (c *ClickHouse) GroupOperations(ctx context.Context, q Query) ([]RequestGroup, error) {
	where, args := operationsWhere(q)
	sql := fmt.Sprintf(`SELECT service_name, http_method, http_route,
			count() AS n,
			countIf(outcome IN ('error', 'server_error')) AS errors,
			quantile(0.5)(duration_ms) AS p50_ms,
			quantile(0.95)(duration_ms) AS p95_ms,
			max(start_time) AS last_seen
		FROM (SELECT trace_id, span_id, service_name, http_method, http_route, outcome, duration_ms, start_time
			FROM spans WHERE %s LIMIT 1 BY trace_id, span_id)
		GROUP BY service_name, http_method, http_route
		ORDER BY last_seen DESC
		LIMIT %d`, where, q.limit())

	rows, err := c.queryAggregate(ctx, sql, args)
	if err != nil {
		return nil, err
	}
	ms := func(v float64) time.Duration { return time.Duration(v * float64(time.Millisecond)) }
	var out []RequestGroup
	for _, raw := range rows {
		var r struct {
			Service  string  `json:"service_name"`
			Method   string  `json:"http_method"`
			Route    string  `json:"http_route"`
			N        int64   `json:"n"`
			Errors   int64   `json:"errors"`
			P50      float64 `json:"p50_ms"`
			P95      float64 `json:"p95_ms"`
			LastSeen string  `json:"last_seen"`
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, err
		}
		out = append(out, RequestGroup{
			Service: r.Service, Method: r.Method, Route: r.Route,
			Count: r.N, Errors: r.Errors,
			P50: ms(r.P50), P95: ms(r.P95), LastSeen: parseCHTime(r.LastSeen),
		})
	}
	return out, nil
}

func (c *ClickHouse) GetTrace(ctx context.Context, traceID string) ([]model.Span, error) {
	// Not FINAL: it is not narrow at all. Measured on 16.5M spans, this read
	// returned 9 rows but FINAL read 2.86M rows / 131 MB and took 1.7s, because
	// FINAL merges every part before the trace_id predicate applies. LIMIT 1 BY
	// on the same key the list read uses takes 0.11s and returns the same rows
	// (a redelivered span carries identical values for span_id and start_time).
	sql := fmt.Sprintf(`SELECT %s FROM spans WHERE trace_id = ? ORDER BY start_time LIMIT 1 BY trace_id, span_id LIMIT %d`,
		rowColumns, MaxLimit)
	return c.query(ctx, sql, []any{traceID})
}

// rowColumns is the projection both reads use; kept in one place so a schema
// change cannot half-apply.
const rowColumns = `trace_id, span_id, parent_span_id,
	service_name, service_version, environment,
	name, kind, operation_type,
	http_method, http_route, status_code,
	rpc_system, rpc_service, rpc_method, grpc_status_code,
	db_system, db_operation, db_query_summary,
	messaging_system, messaging_destination, messaging_operation,
	host_name, pod_name, namespace, container_name, peer_service,
	start_time, end_time, duration_ms,
	error_type, outcome, status_message,
	policy_id, policy_version, sampled, source, completeness, redactions, ingested_at,
	retention_seconds, attributes`

// query runs a SELECT with positional parameters and decodes JSONEachRow. The
// FORMAT clause is added here so no caller can forget it and get TSV back.
func (c *ClickHouse) query(ctx context.Context, sql string, args []any) ([]model.Span, error) {
	if !strings.Contains(sql, "FORMAT ") {
		sql += " FORMAT JSONEachRow"
	}
	params := url.Values{}
	params.Set("query", sql)
	for i, a := range args {
		params.Set(fmt.Sprintf("param_%s", paramName(i+1)), fmt.Sprint(a))
	}
	// Placeholders in the SQL are named (param_x), which ClickHouse requires for
	// HTTP parameter binding.
	sql = bindNamed(sql, len(args))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/?"+params.Encode(),
		strings.NewReader(""))
	if err != nil {
		return nil, err
	}
	params.Set("query", sql)
	req.URL.RawQuery = params.Encode()

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return nil, fmt.Errorf("query: http %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return decodeRows(resp.Body)
}

func paramName(i int) string { return "p" + strconv.Itoa(i) }

// bindNamed rewrites `?` placeholders into ClickHouse named parameters, in
// order of appearance.
func bindNamed(sql string, n int) string {
	if n == 0 {
		return sql
	}
	var b strings.Builder
	b.Grow(len(sql) + n*8)
	i := 0
	for _, r := range sql {
		if r == '?' && i < n {
			i++
			b.WriteString("{")
			b.WriteString(paramName(i))
			b.WriteString(":String}")
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func chTime(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05.000000000")
}

// jsonRow mirrors the SELECT list, with ClickHouse's JSONEachRow type mapping.
type jsonRow struct {
	TraceID      string `json:"trace_id"`
	SpanID       string `json:"span_id"`
	ParentSpanID string `json:"parent_span_id"`

	ServiceName    string `json:"service_name"`
	ServiceVersion string `json:"service_version"`
	Environment    string `json:"environment"`

	Name          string `json:"name"`
	Kind          string `json:"kind"`
	OperationType string `json:"operation_type"`

	HTTPMethod string `json:"http_method"`
	HTTPRoute  string `json:"http_route"`
	StatusCode int32  `json:"status_code"`

	RPCSystem      string `json:"rpc_system"`
	RPCService     string `json:"rpc_service"`
	RPCMethod      string `json:"rpc_method"`
	GRPCStatusCode int32  `json:"grpc_status_code"`

	DBSystem       string `json:"db_system"`
	DBOperation    string `json:"db_operation"`
	DBQuerySummary string `json:"db_query_summary"`

	MessagingSystem      string `json:"messaging_system"`
	MessagingDestination string `json:"messaging_destination"`
	MessagingOperation   string `json:"messaging_operation"`

	HostName      string `json:"host_name"`
	PodName       string `json:"pod_name"`
	Namespace     string `json:"namespace"`
	ContainerName string `json:"container_name"`
	PeerService   string `json:"peer_service"`

	StartTime  string  `json:"start_time"`
	EndTime    string  `json:"end_time"`
	DurationMS float64 `json:"duration_ms"`

	ErrorType     string `json:"error_type"`
	Outcome       string `json:"outcome"`
	StatusMessage string `json:"status_message"`

	PolicyID      string `json:"policy_id"`
	PolicyVersion uint32 `json:"policy_version"`
	Sampled       uint8  `json:"sampled"`
	Source        string `json:"source"`
	Completeness  string `json:"completeness"`
	Redactions    uint32 `json:"redactions"`
	IngestedAt    string `json:"ingested_at"`

	RetentionSeconds uint32            `json:"retention_seconds"`
	Attributes       map[string]string `json:"attributes"`
}

// decodeRows streams JSONEachRow into spans.
func decodeRows(body io.Reader) ([]model.Span, error) {
	dec := json.NewDecoder(body)
	var out []model.Span
	for {
		var row jsonRow
		if err := dec.Decode(&row); err != nil {
			if err == io.EOF {
				return out, nil
			}
			return nil, fmt.Errorf("decode row: %w", err)
		}
		out = append(out, row.span())
	}
}

func (r jsonRow) span() model.Span {
	return model.Span{
		TraceID:              r.TraceID,
		SpanID:               r.SpanID,
		ParentSpanID:         r.ParentSpanID,
		ServiceName:          r.ServiceName,
		ServiceVersion:       r.ServiceVersion,
		Environment:          r.Environment,
		Name:                 r.Name,
		Kind:                 r.Kind,
		OperationType:        r.OperationType,
		HTTPMethod:           r.HTTPMethod,
		HTTPRoute:            r.HTTPRoute,
		StatusCode:           int(r.StatusCode),
		RPCSystem:            r.RPCSystem,
		RPCService:           r.RPCService,
		RPCMethod:            r.RPCMethod,
		GRPCStatusCode:       int(r.GRPCStatusCode),
		DBSystem:             r.DBSystem,
		DBOperation:          r.DBOperation,
		DBQuerySummary:       r.DBQuerySummary,
		MessagingSystem:      r.MessagingSystem,
		MessagingDestination: r.MessagingDestination,
		MessagingOperation:   r.MessagingOperation,
		HostName:             r.HostName,
		PodName:              r.PodName,
		Namespace:            r.Namespace,
		ContainerName:        r.ContainerName,
		PeerService:          r.PeerService,
		StartTime:            parseCHTime(r.StartTime),
		EndTime:              parseCHTime(r.EndTime),
		Duration:             time.Duration(r.DurationMS * float64(time.Millisecond)),
		ErrorType:            r.ErrorType,
		Outcome:              r.Outcome,
		StatusMessage:        r.StatusMessage,
		Attributes:           r.Attributes,
	}
}

func parseCHTime(s string) time.Time {
	for _, layout := range []string{
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// insertRow is the JSONEachRow shape written to ClickHouse.
type insertRow struct {
	TraceID      string `json:"trace_id"`
	SpanID       string `json:"span_id"`
	ParentSpanID string `json:"parent_span_id"`

	ServiceName    string `json:"service_name"`
	ServiceVersion string `json:"service_version"`
	Environment    string `json:"environment"`

	Name          string `json:"name"`
	Kind          string `json:"kind"`
	OperationType string `json:"operation_type"`

	HTTPMethod string `json:"http_method"`
	HTTPRoute  string `json:"http_route"`
	StatusCode int32  `json:"status_code"`

	RPCSystem      string `json:"rpc_system"`
	RPCService     string `json:"rpc_service"`
	RPCMethod      string `json:"rpc_method"`
	GRPCStatusCode int32  `json:"grpc_status_code"`

	DBSystem       string `json:"db_system"`
	DBOperation    string `json:"db_operation"`
	DBQuerySummary string `json:"db_query_summary"`

	MessagingSystem      string `json:"messaging_system"`
	MessagingDestination string `json:"messaging_destination"`
	MessagingOperation   string `json:"messaging_operation"`

	HostName      string `json:"host_name"`
	PodName       string `json:"pod_name"`
	Namespace     string `json:"namespace"`
	ContainerName string `json:"container_name"`
	PeerService   string `json:"peer_service"`

	StartTime  string  `json:"start_time"`
	EndTime    string  `json:"end_time"`
	DurationMS float64 `json:"duration_ms"`

	ErrorType     string `json:"error_type"`
	Outcome       string `json:"outcome"`
	StatusMessage string `json:"status_message"`

	PolicyID      string `json:"policy_id"`
	PolicyVersion uint32 `json:"policy_version"`
	Sampled       uint8  `json:"sampled"`
	Source        string `json:"source"`
	Completeness  string `json:"completeness"`
	Redactions    uint32 `json:"redactions"`
	IngestedAt    string `json:"ingested_at"`

	RetentionSeconds uint32            `json:"retention_seconds"`
	Attributes       map[string]string `json:"attributes"`
}

func toRow(r model.Record) insertRow {
	s := r.Span
	sampled := uint8(0)
	if r.Decision.Sampled {
		sampled = 1
	}
	retention := uint32(r.Decision.Retention / time.Second)
	if retention == 0 {
		retention = uint32(14 * 24 * time.Hour / time.Second)
	}
	attrs := s.Attributes
	if attrs == nil {
		attrs = map[string]string{}
	}
	return insertRow{
		TraceID:              s.TraceID,
		SpanID:               s.SpanID,
		ParentSpanID:         s.ParentSpanID,
		ServiceName:          s.ServiceName,
		ServiceVersion:       s.ServiceVersion,
		Environment:          s.Environment,
		Name:                 s.Name,
		Kind:                 s.Kind,
		OperationType:        s.OperationType,
		HTTPMethod:           s.HTTPMethod,
		HTTPRoute:            s.HTTPRoute,
		StatusCode:           int32(s.StatusCode),
		RPCSystem:            s.RPCSystem,
		RPCService:           s.RPCService,
		RPCMethod:            s.RPCMethod,
		GRPCStatusCode:       int32(s.GRPCStatusCode),
		DBSystem:             s.DBSystem,
		DBOperation:          s.DBOperation,
		DBQuerySummary:       s.DBQuerySummary,
		MessagingSystem:      s.MessagingSystem,
		MessagingDestination: s.MessagingDestination,
		MessagingOperation:   s.MessagingOperation,
		HostName:             s.HostName,
		PodName:              s.PodName,
		Namespace:            s.Namespace,
		ContainerName:        s.ContainerName,
		PeerService:          s.PeerService,
		StartTime:            chTime(s.StartTime),
		EndTime:              chTime(s.EndTime),
		DurationMS:           float64(s.Duration) / float64(time.Millisecond),
		ErrorType:            s.ErrorType,
		Outcome:              s.Outcome,
		StatusMessage:        s.StatusMessage,
		PolicyID:             r.Decision.PolicyID,
		PolicyVersion:        r.Decision.PolicyVersion,
		Sampled:              sampled,
		Source:               r.Source,
		Completeness:         r.Completeness,
		Redactions:           uint32(r.Decision.Redactions),
		IngestedAt:           chTime(r.IngestedAt),
		RetentionSeconds:     retention,
		Attributes:           attrs,
	}
}

// InsertLogs writes a captured snapshot.
func (c *ClickHouse) InsertLogs(ctx context.Context, events []model.LogEvent) error {
	if len(events) == 0 {
		return nil
	}
	var body bytes.Buffer
	enc := json.NewEncoder(&body)
	now := chTime(time.Now().UTC())
	for _, e := range events {
		retention := uint32(e.Retention / time.Second)
		if retention == 0 {
			retention = 7 * 24 * 3600
		}
		exact := uint8(0)
		if e.Exact {
			exact = 1
		}
		row := map[string]any{
			"trace_id":          e.TraceID,
			"span_id":           e.SpanID,
			"service_name":      e.Service,
			"severity":          e.Severity,
			"body":              e.Body,
			"ts":                chTime(e.Time.UTC()),
			"source":            e.Source,
			"exact":             exact,
			"ingested_at":       now,
			"retention_seconds": retention,
		}
		if err := enc.Encode(row); err != nil {
			return fmt.Errorf("encode log row: %w", err)
		}
	}
	return c.insertRows(ctx, "log_snapshots", body.Bytes())
}

// GetLogs returns the snapshot for one trace.
func (c *ClickHouse) GetLogs(ctx context.Context, traceID string) ([]model.LogEvent, error) {
	sql := `SELECT trace_id, span_id, service_name, severity, body, ts, source, exact
		FROM log_snapshots FINAL WHERE trace_id = ? ORDER BY ts LIMIT 1000`
	body, err := c.rawQueryParams(ctx, sql, []any{traceID})
	if err != nil {
		return nil, err
	}
	var out []model.LogEvent
	for _, line := range bytes.Split(bytes.TrimSpace(body), []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var row struct {
			TraceID  string `json:"trace_id"`
			SpanID   string `json:"span_id"`
			Service  string `json:"service_name"`
			Severity string `json:"severity"`
			Body     string `json:"body"`
			TS       string `json:"ts"`
			Source   string `json:"source"`
			Exact    uint8  `json:"exact"`
		}
		if err := json.Unmarshal(line, &row); err != nil {
			return nil, fmt.Errorf("decode log row: %w", err)
		}
		out = append(out, model.LogEvent{
			TraceID: row.TraceID, SpanID: row.SpanID, Service: row.Service,
			Severity: row.Severity, Body: row.Body, Time: parseCHTime(row.TS),
			Source: row.Source, Exact: row.Exact == 1,
		})
	}
	return out, nil
}

// insertRows posts JSONEachRow into a table with a payload-derived dedup token.
func (c *ClickHouse) insertRows(ctx context.Context, table string, body []byte) error {
	sum := sha256.Sum256(body)
	token := hex.EncodeToString(sum[:16])
	u := fmt.Sprintf("%s/?query=%s&insert_deduplication_token=%s", c.base,
		url.QueryEscape("INSERT INTO "+table+" FORMAT JSONEachRow"), url.QueryEscape(token))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("insert %s: http %d: %s", table, resp.StatusCode, readLimited(resp.Body))
	}
	return nil
}

// rawQueryParams runs a parameterised SELECT returning JSONEachRow.
func (c *ClickHouse) rawQueryParams(ctx context.Context, sql string, args []any) ([]byte, error) {
	params := url.Values{}
	params.Set("query", bindNamed(sql+" FORMAT JSONEachRow", len(args)))
	for i, a := range args {
		params.Set("param_"+paramName(i+1), fmt.Sprint(a))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/?"+params.Encode(), strings.NewReader(""))
	if err != nil {
		return nil, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("query: http %d: %s", resp.StatusCode, readLimited(resp.Body))
	}
	return readAllLimited(resp.Body)
}
