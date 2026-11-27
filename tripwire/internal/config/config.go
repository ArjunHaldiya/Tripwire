// Package config loads and validates tripwire.yaml.
package config

import (
	"bytes"
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"

	"tripwire/internal/decide"
)

type Config struct {
	Flagsmith   Flagsmith
	Interval    time.Duration
	WebhookURL  string
	AuditLog    string
	Experiments []Experiment
}

type Flagsmith struct {
	APIURL            string
	AdminTokenEnv     string
	EnvironmentKeyEnv string
	KillSwitchFlag    string
}

type Experiment struct {
	Flag                 string
	Control              string
	Mode                 string // "enforce" or "dry_run"
	Window               time.Duration
	MinSamplesPerVariant int
	Threshold            float64
	ConsecutiveChecks    int
	MinRelativeIncrease  float64
	Cooldown             time.Duration
	Guardrails           []Guardrail
}

type Guardrail struct {
	Name          string
	Source        string
	PrometheusURL string
	Errors        string // PromQL; $variant and $window are substituted
	Total         string
}

// Params converts the experiment settings into the decision-logic parameters.
func (e Experiment) Params() decide.Params {
	return decide.Params{
		MinSamples:          e.MinSamplesPerVariant,
		Threshold:           e.Threshold,
		ConsecutiveChecks:   e.ConsecutiveChecks,
		MinRelativeIncrease: e.MinRelativeIncrease,
		Cooldown:            e.Cooldown,
	}
}

// The raw* types mirror the YAML file. Durations are strings ("15s", "2m") and
// numbers are pointers so we can tell "unset" (apply default) from an explicit 0.
type rawConfig struct {
	Flagsmith struct {
		APIURL            string `yaml:"api_url"`
		AdminTokenEnv     string `yaml:"admin_token_env"`
		EnvironmentKeyEnv string `yaml:"environment_key_env"`
		KillSwitchFlag    string `yaml:"kill_switch_flag"`
	} `yaml:"flagsmith"`
	Interval    string          `yaml:"interval"`
	WebhookURL  string          `yaml:"webhook_url"`
	AuditLog    string          `yaml:"audit_log"`
	Experiments []rawExperiment `yaml:"experiments"`
}

type rawExperiment struct {
	Flag                string         `yaml:"flag"`
	Control             string         `yaml:"control"`
	Mode                string         `yaml:"mode"`
	Window              string         `yaml:"window"`
	MinSamples          *int           `yaml:"min_samples_per_variant"`
	Threshold           *float64       `yaml:"threshold"`
	ConsecutiveChecks   *int           `yaml:"consecutive_checks"`
	MinRelativeIncrease float64        `yaml:"min_relative_increase"`
	Cooldown            string         `yaml:"cooldown"`
	Guardrails          []rawGuardrail `yaml:"guardrails"`
}

type rawGuardrail struct {
	Name          string `yaml:"name"`
	Source        string `yaml:"source"`
	PrometheusURL string `yaml:"prometheus_url"`
	Errors        string `yaml:"errors"`
	Total         string `yaml:"total"`
}

// Load reads path, applies defaults (dry_run, window 2m, 200 samples, threshold
// 0.999, 3 consecutive checks, cooldown 10m, interval 15s) and validates. 0.95 x 2 false-pulls a
// healthy variant most hours (see `tripwire simulate`), so the defaults are stricter.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var raw rawConfig
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true) // typos in keys should fail loudly, not be ignored
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}

	cfg := &Config{
		Flagsmith: Flagsmith{
			APIURL:            raw.Flagsmith.APIURL,
			AdminTokenEnv:     raw.Flagsmith.AdminTokenEnv,
			EnvironmentKeyEnv: raw.Flagsmith.EnvironmentKeyEnv,
			KillSwitchFlag:    raw.Flagsmith.KillSwitchFlag,
		},
		WebhookURL: raw.WebhookURL,
		AuditLog:   raw.AuditLog,
	}
	if cfg.Interval, err = duration("interval", raw.Interval, 15*time.Second); err != nil {
		return nil, err
	}
	for i, re := range raw.Experiments {
		e, err := buildExperiment(re)
		if err != nil {
			return nil, fmt.Errorf("experiments[%d] (%s): %w", i, re.Flag, err)
		}
		cfg.Experiments = append(cfg.Experiments, e)
	}
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("invalid config %s: %w", path, err)
	}
	return cfg, nil
}

func buildExperiment(re rawExperiment) (Experiment, error) {
	e := Experiment{
		Flag: re.Flag, Control: re.Control, Mode: re.Mode,
		MinSamplesPerVariant: 200, Threshold: 0.999, ConsecutiveChecks: 3,
		MinRelativeIncrease: re.MinRelativeIncrease,
	}
	if e.Mode == "" {
		e.Mode = "dry_run" // safe default: never pull anything unless asked
	}
	if re.MinSamples != nil {
		e.MinSamplesPerVariant = *re.MinSamples
	}
	if re.Threshold != nil {
		e.Threshold = *re.Threshold
	}
	if re.ConsecutiveChecks != nil {
		e.ConsecutiveChecks = *re.ConsecutiveChecks
	}
	var err error
	if e.Window, err = duration("window", re.Window, 2*time.Minute); err != nil {
		return e, err
	}
	if e.Cooldown, err = duration("cooldown", re.Cooldown, 10*time.Minute); err != nil {
		return e, err
	}
	for _, rg := range re.Guardrails {
		e.Guardrails = append(e.Guardrails, Guardrail(rg))
	}
	return e, nil
}

func duration(field, s string, def time.Duration) (time.Duration, error) {
	if s == "" {
		return def, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", field, err)
	}
	return d, nil
}

func (c *Config) validate() error {
	if c.Flagsmith.APIURL == "" {
		return fmt.Errorf("flagsmith.api_url is required")
	}
	if c.Flagsmith.AdminTokenEnv == "" || c.Flagsmith.EnvironmentKeyEnv == "" {
		return fmt.Errorf("flagsmith.admin_token_env and flagsmith.environment_key_env are required")
	}
	if c.Interval <= 0 {
		return fmt.Errorf("interval must be > 0")
	}
	if len(c.Experiments) == 0 {
		return fmt.Errorf("at least one experiment is required")
	}
	for i, e := range c.Experiments {
		if err := e.validate(); err != nil {
			return fmt.Errorf("experiments[%d] (%s): %w", i, e.Flag, err)
		}
	}
	return nil
}

func (e Experiment) validate() error {
	switch {
	case e.Flag == "":
		return fmt.Errorf("flag is required")
	case e.Control == "":
		return fmt.Errorf("control is required")
	case e.Mode != "enforce" && e.Mode != "dry_run":
		return fmt.Errorf("mode must be \"enforce\" or \"dry_run\", got %q", e.Mode)
	case e.Threshold <= 0.5 || e.Threshold >= 1:
		return fmt.Errorf("threshold must be in (0.5, 1), got %v", e.Threshold)
	case e.Window <= 0:
		return fmt.Errorf("window must be > 0")
	case e.Cooldown < 0:
		return fmt.Errorf("cooldown must be >= 0")
	case e.MinSamplesPerVariant < 1:
		return fmt.Errorf("min_samples_per_variant must be >= 1")
	case e.ConsecutiveChecks < 1:
		return fmt.Errorf("consecutive_checks must be >= 1")
	case len(e.Guardrails) == 0:
		return fmt.Errorf("at least one guardrail is required")
	}
	for i, g := range e.Guardrails {
		switch {
		case g.Name == "":
			return fmt.Errorf("guardrails[%d]: name is required", i)
		case g.Source != "prometheus":
			return fmt.Errorf("guardrails[%d] (%s): source must be \"prometheus\", got %q", i, g.Name, g.Source)
		case g.PrometheusURL == "":
			return fmt.Errorf("guardrails[%d] (%s): prometheus_url is required", i, g.Name)
		case g.Errors == "" || g.Total == "":
			return fmt.Errorf("guardrails[%d] (%s): errors and total queries are required", i, g.Name)
		}
	}
	return nil
}
