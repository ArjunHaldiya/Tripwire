package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const header = `
flagsmith:
  api_url: http://flagsmith:8000/api/v1
  admin_token_env: FLAGSMITH_ADMIN_TOKEN
  environment_key_env: FLAGSMITH_ENV_KEY
  kill_switch_flag: tripwire_enabled
`

const guardrail = `
    guardrails:
      - name: error_rate
        source: prometheus
        prometheus_url: http://prometheus:9090
        errors: sum(increase(app_errors_total{variant="$variant"}[$window]))
        total: sum(increase(app_requests_total{variant="$variant"}[$window]))
`

func load(t *testing.T, body string) (*Config, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "tripwire.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(p)
}

func TestLoadAppliesDefaults(t *testing.T) {
	cfg, err := load(t, header+"experiments:\n  - flag: checkout_redesign\n    control: control\n"+guardrail)
	if err != nil {
		t.Fatal(err)
	}
	e := cfg.Experiments[0]
	if cfg.Interval != 15*time.Second || e.Mode != "dry_run" || e.Window != 2*time.Minute ||
		e.MinSamplesPerVariant != 200 || e.Threshold != 0.999 || e.ConsecutiveChecks != 3 ||
		e.Cooldown != 10*time.Minute {
		t.Fatalf("unexpected defaults: %+v interval=%v", e, cfg.Interval)
	}
	if p := e.Params(); p.MinSamples != 200 || p.Cooldown != 10*time.Minute {
		t.Fatalf("Params() wrong: %+v", p)
	}
}

func TestLoadExplicitValues(t *testing.T) {
	cfg, err := load(t, header+"interval: 5s\nexperiments:\n  - flag: f\n    control: c\n    mode: enforce\n    window: 90s\n    threshold: 0.99\n    min_samples_per_variant: 50\n    consecutive_checks: 3\n    cooldown: 1m\n"+guardrail)
	if err != nil {
		t.Fatal(err)
	}
	e := cfg.Experiments[0]
	if cfg.Interval != 5*time.Second || e.Mode != "enforce" || e.Window != 90*time.Second ||
		e.Threshold != 0.99 || e.MinSamplesPerVariant != 50 || e.ConsecutiveChecks != 3 || e.Cooldown != time.Minute {
		t.Fatalf("unexpected: %+v", e)
	}
}

func TestLoadValidation(t *testing.T) {
	exp := func(extra string) string {
		return header + "experiments:\n  - flag: f\n    control: c\n" + extra + guardrail
	}
	tests := []struct {
		name, body, wantErr string
	}{
		{"missing control", header + "experiments:\n  - flag: f\n" + guardrail, "control is required"},
		{"bad mode", exp("    mode: yolo\n"), "mode must be"},
		{"threshold too low", exp("    threshold: 0.5\n"), "threshold must be in (0.5, 1)"},
		{"threshold too high", exp("    threshold: 1\n"), "threshold must be in (0.5, 1)"},
		{"bad duration", exp("    window: soon\n"), "window"},
		{"zero window", exp("    window: 0s\n"), "window must be > 0"},
		{"no guardrails", header + "experiments:\n  - flag: f\n    control: c\n", "at least one guardrail"},
		{"bad source", header + "experiments:\n  - flag: f\n    control: c\n    guardrails:\n      - {name: x, source: sql, prometheus_url: u, errors: a, total: b}\n", "source must be"},
		{"missing query", header + "experiments:\n  - flag: f\n    control: c\n    guardrails:\n      - {name: x, source: prometheus, prometheus_url: u, errors: a}\n", "queries are required"},
		{"missing url", header + "experiments:\n  - flag: f\n    control: c\n    guardrails:\n      - {name: x, source: prometheus, errors: a, total: b}\n", "prometheus_url is required"},
		{"no experiments", header, "at least one experiment"},
		{"unknown key", exp("    treshold: 0.9\n"), "treshold"},
		{"no api_url", "experiments: []\n", "api_url is required"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := load(t, tc.body)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "nope.yaml")); err == nil {
		t.Fatal("expected error")
	}
}
