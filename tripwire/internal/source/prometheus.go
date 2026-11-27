// Package source reads guardrail counts (errors, total) for a variant.
package source

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"tripwire/internal/config"
	"tripwire/internal/decide"
)

// Source returns error and total counts for one variant over a window.
type Source interface {
	Query(ctx context.Context, g config.Guardrail, variant string, window time.Duration) (decide.Counts, error)
}

type prometheus struct{ hc *http.Client }

// NewPrometheus returns a Source backed by the Prometheus HTTP API. A nil
// client falls back to one with a 10s timeout.
func NewPrometheus(hc *http.Client) Source {
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	return &prometheus{hc: hc}
}

// FormatWindow renders a duration the way PromQL wants it. Go prints 2m as
// "2m0s", which Prometheus rejects, so use whole seconds ("120s").
func FormatWindow(d time.Duration) string {
	secs := int64(d / time.Second)
	if secs < 1 {
		secs = 1
	}
	return strconv.FormatInt(secs, 10) + "s"
}

func (p *prometheus) Query(ctx context.Context, g config.Guardrail, variant string, window time.Duration) (decide.Counts, error) {
	errs, err := p.instant(ctx, g.PrometheusURL, expand(g.Errors, variant, window))
	if err != nil {
		return decide.Counts{}, fmt.Errorf("guardrail %s errors query: %w", g.Name, err)
	}
	total, err := p.instant(ctx, g.PrometheusURL, expand(g.Total, variant, window))
	if err != nil {
		return decide.Counts{}, fmt.Errorf("guardrail %s total query: %w", g.Name, err)
	}
	return decide.Counts{Errors: errs, Total: total}, nil
}

// expand substitutes $variant and $window into a PromQL template.
func expand(q, variant string, window time.Duration) string {
	return strings.NewReplacer("$variant", variant, "$window", FormatWindow(window)).Replace(q)
}

type promResponse struct {
	Status    string `json:"status"`
	ErrorType string `json:"errorType"`
	Error     string `json:"error"`
	Data      struct {
		Result []struct {
			Value [2]json.RawMessage `json:"value"` // [unix_ts, "string_value"]
		} `json:"result"`
	} `json:"data"`
}

// instant runs an instant query and returns the first sample's value.
// An empty result (no series yet) is 0, not an error.
func (p *prometheus) instant(ctx context.Context, baseURL, query string) (float64, error) {
	u := strings.TrimRight(baseURL, "/") + "/api/v1/query?" + url.Values{"query": {query}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, fmt.Errorf("build request: %w", err)
	}
	resp, err := p.hc.Do(req)
	if err != nil {
		return 0, fmt.Errorf("query prometheus: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, fmt.Errorf("read prometheus response: %w", err)
	}
	var pr promResponse
	if err := json.Unmarshal(body, &pr); err != nil {
		return 0, fmt.Errorf("prometheus returned HTTP %d, not JSON: %w", resp.StatusCode, err)
	}
	if pr.Status != "success" {
		return 0, fmt.Errorf("prometheus %s error (HTTP %d): %s", pr.ErrorType, resp.StatusCode, pr.Error)
	}
	if len(pr.Data.Result) == 0 {
		return 0, nil
	}
	var s string
	if err := json.Unmarshal(pr.Data.Result[0].Value[1], &s); err != nil {
		return 0, fmt.Errorf("unexpected sample value: %w", err)
	}
	v, err := strconv.ParseFloat(s, 64) // handles "NaN" too
	if err != nil {
		return 0, fmt.Errorf("parse sample %q: %w", s, err)
	}
	if v != v { // NaN, e.g. increase() over a series with a single point: treat as no data
		return 0, nil
	}
	return v, nil
}
