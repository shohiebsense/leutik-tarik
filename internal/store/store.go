// Package store persists normalized spans and answers operation queries.
package store

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/shohiebsense/leutik-tarik/internal/model"
)

// Store persists records and answers operation queries. Memory is for tests and
// demos; ClickHouse is the production implementation.
type Store interface {
	Insert(ctx context.Context, records []model.Record) error
	// ListOperations returns root spans (an operation == the root of a trace),
	// newest first, filtered by q.
	ListOperations(ctx context.Context, q Query) ([]model.Span, error)
	// GroupOperations collapses the same filtered window into one row per
	// request identity (service + method + route), newest group first.
	GroupOperations(ctx context.Context, q Query) ([]RequestGroup, error)
	// GetTrace returns every span of one trace ordered by start time.
	GetTrace(ctx context.Context, traceID string) ([]model.Span, error)

	// InsertLogs stores a captured log snapshot. Called only when a trigger
	// fires — never for a routine log line.
	InsertLogs(ctx context.Context, events []model.LogEvent) error
	// GetLogs returns the snapshot captured for one trace, oldest first.
	GetLogs(ctx context.Context, traceID string) ([]model.LogEvent, error)
}

// Query is the searchable operation identity. Time is always expressible: it is
// the primary axis of every observability question (review M8).
type Query struct {
	Service string
	// Route matches anywhere in the route, not the whole string: nobody
	// remembers whether it was /jam/customers/:customerId/period-pass/active or
	// .../period-pass/list, and the stored form carries otelgin's ":param".
	Route   string
	Method  string
	Outcome string

	From time.Time
	To   time.Time
	// Cursor returns operations starting strictly before it (keyset paging;
	// stable while new spans arrive).
	Cursor time.Time

	// IncludeBackground also lists root spans that are not request entry points
	// (cron jobs, workers). Off by default: instrumented workers produce a root
	// span every tick, and a list of those buries the requests it exists to show.
	IncludeBackground bool

	// Text is one free-text term matched anywhere in the record: media token,
	// customer id, trace id, route, error message. People arrive holding one of
	// those, and picking the matching field out of a form is the hard part.
	Text string

	Limit int

	// CacheTTL is how long the UI's cached read path may answer this query from
	// a previous identical one. Zero reads through — the machine API and frozen
	// windows set nothing, because only the caller knows whether its view is
	// live or pinned.
	CacheTTL time.Duration
}

// MaxLimit caps every result set.
const MaxLimit = 1000

func (q Query) limit() int {
	if q.Limit <= 0 || q.Limit > MaxLimit {
		return 100
	}
	return q.Limit
}

// Memory is an in-memory Store for tests and demos.
type Memory struct {
	mu      sync.RWMutex
	records []model.Record
	logs    []model.LogEvent
}

// NewMemory returns an empty in-memory store.
func NewMemory() *Memory { return &Memory{} }

func (m *Memory) Insert(_ context.Context, records []model.Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.records = append(m.records, records...)
	return nil
}

func (m *Memory) ListOperations(_ context.Context, q Query) ([]model.Span, error) {
	spans, err := m.listOperationsSpans(q)
	if err != nil {
		return nil, err
	}
	if n := q.limit(); len(spans) > n {
		spans = spans[:n]
	}
	return spans, nil
}

// GroupOperations filters exactly like ListOperations, then aggregates the
// survivors by request identity so the two views can never disagree about
// what an operation is.
func (m *Memory) GroupOperations(_ context.Context, q Query) ([]RequestGroup, error) {
	spans, err := m.listOperationsSpans(q)
	if err != nil {
		return nil, err
	}
	if n := q.limit() * 4; len(spans) > n { // a group needs >= 1 span; a cap keeps pathological inputs bounded
		spans = spans[:n]
	}
	type key struct{ s, m, r string }
	by := map[key]*RequestGroup{}
	durs := map[key][]time.Duration{}
	for _, s := range spans {
		k := key{s.ServiceName, s.HTTPMethod, s.HTTPRoute}
		g, ok := by[k]
		if !ok {
			g = &RequestGroup{Service: k.s, Method: k.m, Route: k.r}
			by[k] = g
		}
		g.Count++
		durs[k] = append(durs[k], s.Duration)
		if s.Outcome == model.OutcomeError || s.Outcome == model.OutcomeServerError {
			g.Errors++
		}
		if s.StartTime.After(g.LastSeen) {
			g.LastSeen = s.StartTime
		}
	}
	all := make([]RequestGroup, 0, len(by))
	for k, g := range by {
		ds := durs[k]
		sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
		// Linear interpolation between ranks, the same semantics as CH's
		// quantile(), so the memory store cannot quietly disagree with prod.
		quantile := func(q float64) time.Duration {
			idx := q * float64(len(ds)-1)
			lo := int(idx)
			hi := lo + 1
			if hi >= len(ds) {
				hi = lo
			}
			frac := idx - float64(lo)
			return time.Duration(float64(ds[lo])*(1-frac) + float64(ds[hi])*frac)
		}
		g.P50 = quantile(0.5)
		g.P95 = quantile(0.95)
		all = append(all, *g)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].LastSeen.After(all[j].LastSeen) })
	if n := q.limit(); len(all) > n {
		all = all[:n]
	}
	return all, nil
}

func (m *Memory) listOperationsSpans(q Query) ([]model.Span, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var out []model.Span
	for _, r := range m.records {
		s := r.Span
		if s.ParentSpanID != "" {
			continue
		}
		// Same rule as the ClickHouse query: a client span without a parent is a
		// background dependency call, not an operation.
		if s.Kind == "client" || s.Kind == "producer" {
			continue
		}
		// Entry points only, unless background jobs were asked for.
		if !q.IncludeBackground && s.Kind != "server" && s.HTTPRoute == "" {
			continue
		}
		if q.Service != "" && s.ServiceName != q.Service {
			continue
		}
		if q.Route != "" && !strings.Contains(strings.ToLower(s.HTTPRoute), strings.ToLower(q.Route)) {
			continue
		}
		if q.Method != "" && s.HTTPMethod != q.Method {
			continue
		}
		if q.Outcome != "" && s.Outcome != q.Outcome {
			continue
		}
		if q.Text != "" && !matchesText(s, q.Text) {
			continue
		}
		if !q.From.IsZero() && s.StartTime.Before(q.From) {
			continue
		}
		if !q.To.IsZero() && s.StartTime.After(q.To) {
			continue
		}
		if !q.Cursor.IsZero() && !s.StartTime.Before(q.Cursor) {
			continue
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartTime.After(out[j].StartTime) })
	return out, nil
}

func (m *Memory) InsertLogs(_ context.Context, events []model.LogEvent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.logs = append(m.logs, events...)
	return nil
}

func (m *Memory) GetLogs(_ context.Context, traceID string) ([]model.LogEvent, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []model.LogEvent
	for _, e := range m.logs {
		if e.TraceID == traceID {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	return out, nil
}

func (m *Memory) GetTrace(_ context.Context, traceID string) ([]model.Span, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	seen := make(map[string]struct{})
	var out []model.Span
	for _, r := range m.records {
		if r.Span.TraceID != traceID {
			continue
		}
		// Mirror the ClickHouse dedup: one row per (trace_id, span_id).
		if _, dup := seen[r.Span.SpanID]; dup {
			continue
		}
		seen[r.Span.SpanID] = struct{}{}
		out = append(out, r.Span)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartTime.Before(out[j].StartTime) })
	return out, nil
}

// matchesText mirrors the ClickHouse free-text filter: one term, matched against
// the fields a person actually pastes (id, route, name, message) and against
// every captured attribute value.
func matchesText(s model.Span, text string) bool {
	for _, field := range []string{s.TraceID, s.ServiceName, s.HTTPRoute, s.Name, s.StatusMessage} {
		if strings.Contains(field, text) {
			return true
		}
	}
	for k, v := range s.Attributes {
		if strings.Contains(k, text) || strings.Contains(v, text) {
			return true
		}
	}
	return false
}
