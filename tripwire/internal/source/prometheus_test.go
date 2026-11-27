package source

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"tripwire/internal/config"
)

func TestFormatWindow(t *testing.T) {
	tests := []struct {
		in   time.Duration
		want string
	}{
		{2 * time.Minute, "120s"},
		{90 * time.Second, "90s"},
		{time.Hour, "3600s"},
		{500 * time.Millisecond, "1s"},
	}
	for _, tc := range tests {
		if got := FormatWindow(tc.in); got != tc.want {
			t.Errorf("FormatWindow(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func guardrail(url string) config.Guardrail {
	return config.Guardrail{
		Name: "error_rate", Source: "prometheus", PrometheusURL: url,
		Errors: `sum(increase(app_errors_total{variant="$variant"}[$window]))`,
		Total:  `sum(increase(app_requests_total{variant="$variant"}[$window]))`,
	}
}

func TestQuerySubstitutesAndParses(t *testing.T) {
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		queries = append(queries, q)
		val := "250"
		if strings.Contains(q, "app_errors_total") {
			val = "12.5"
		}
		fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1.7e9,"%s"]}]}}`, val)
	}))
	defer srv.Close()

	got, err := NewPrometheus(nil).Query(context.Background(), guardrail(srv.URL), "redesign", 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if got.Errors != 12.5 || got.Total != 250 {
		t.Fatalf("counts = %+v", got)
	}
	if len(queries) != 2 || !strings.Contains(queries[0], `variant="redesign"`) || !strings.Contains(queries[0], "[120s]") {
		t.Fatalf("queries not substituted: %v", queries)
	}
}

func TestQueryEmptyResultIsZero(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
	}))
	defer srv.Close()
	got, err := NewPrometheus(nil).Query(context.Background(), guardrail(srv.URL), "control", time.Minute)
	if err != nil || got.Errors != 0 || got.Total != 0 {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestQueryNaNIsZero(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"status":"success","data":{"result":[{"value":[1,"NaN"]}]}}`)
	}))
	defer srv.Close()
	got, err := NewPrometheus(nil).Query(context.Background(), guardrail(srv.URL), "control", time.Minute)
	if err != nil || got.Total != 0 {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestQueryPrometheusError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"status":"error","errorType":"bad_data","error":"parse error: unexpected end of input"}`)
	}))
	defer srv.Close()
	_, err := NewPrometheus(nil).Query(context.Background(), guardrail(srv.URL), "control", time.Minute)
	if err == nil || !strings.Contains(err.Error(), "bad_data") || !strings.Contains(err.Error(), "parse error") {
		t.Fatalf("err = %v", err)
	}
}

func TestQueryNonJSONAndUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusBadGateway)
	}))
	if _, err := NewPrometheus(nil).Query(context.Background(), guardrail(srv.URL), "control", time.Minute); err == nil {
		t.Fatal("expected error for non-JSON response")
	}
	srv.Close()
	if _, err := NewPrometheus(nil).Query(context.Background(), guardrail(srv.URL), "control", time.Minute); err == nil {
		t.Fatal("expected error for unreachable server")
	}
}
