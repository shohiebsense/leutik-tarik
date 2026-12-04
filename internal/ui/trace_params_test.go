package ui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shohiebsense/leutik-tarik/internal/model"
	"github.com/shohiebsense/leutik-tarik/internal/store"
)

// A trace whose request carried query params must show them, whether or not the
// request also had a body — the old page only mentioned the query string in the
// "no body" branch, so POSTs with URL data hid it.
func TestTraceShowsQueryParams(t *testing.T) {
	m := store.NewMemory()
	root := model.Span{
		TraceID: "tq", SpanID: "s1", Name: "Handler.Pay", Kind: "server",
		HTTPMethod: "POST", HTTPRoute: "/v1/payments", StatusCode: 200,
		StartTime: time.Now(), EndTime: time.Now().Add(time.Second),
		Attributes: map[string]string{
			"http.target":       "/v1/payments?channel=ovo&amount=25000",
			"http.request.body": `{"media":"x"}`,
		},
	}
	if err := m.Insert(context.Background(), []model.Record{{Span: root}}); err != nil {
		t.Fatal(err)
	}
	u := UI{Store: m}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /traces/{traceID}", u.Trace)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/traces/tq", nil))
	page := rec.Body.String()

	for _, want := range []string{"query params", "channel", "ovo", "amount", "25000", "?channel=ovo&amp;amount=25000"} {
		if !strings.Contains(page, want) {
			t.Errorf("trace page missing %q", want)
		}
	}
}

// A request with no query params at all must not render an empty block.
func TestTraceWithoutQueryParams(t *testing.T) {
	m := store.NewMemory()
	root := model.Span{
		TraceID: "tn", SpanID: "s1", Name: "Handler.List", Kind: "server",
		HTTPMethod: "GET", HTTPRoute: "/v1/x", StatusCode: 200,
		StartTime: time.Now(), EndTime: time.Now().Add(time.Second),
		Attributes: map[string]string{"http.target": "/v1/x"},
	}
	if err := m.Insert(context.Background(), []model.Record{{Span: root}}); err != nil {
		t.Fatal(err)
	}
	u := UI{Store: m}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /traces/{traceID}", u.Trace)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/traces/tn", nil))
	if strings.Contains(rec.Body.String(), "query params") {
		t.Error("empty query-params block rendered for a request without one")
	}
	if !strings.Contains(rec.Body.String(), "no url query") {
		t.Error("trace page missing the no-url-query note under the title")
	}
}

func TestParseQueryParams(t *testing.T) {
	got := parseQueryParams("b=2&a=1&a=3")
	if len(got) != 2 {
		t.Fatalf("got %d rows, want 2: %+v", len(got), got)
	}
	if got[0].Key != "a" || got[0].Value != "1, 3" {
		t.Errorf("a row = %+v", got[0])
	}
	if got[1].Key != "b" || got[1].Value != "2" {
		t.Errorf("b row = %+v", got[1])
	}
	if parseQueryParams("") != nil {
		t.Error("empty query string should give no rows")
	}
}
