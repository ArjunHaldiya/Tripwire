package simulate

import (
	"fmt"
	"time"
)

// DefaultScenarios are the cases the README quotes. base is the healthy error
// rate of both arms (e.g. 0.02).
func DefaultScenarios(base float64) []Scenario {
	return []Scenario{
		{Name: "no effect (healthy variant)", Base: base, Control: base, Variant: base},
		{Name: "demo effect (1% -> 20% in variant)", Base: 0.01, Control: 0.01, Variant: 0.20},
		{Name: "subtle effect (2% -> 4% in variant)", Base: 0.02, Control: 0.02, Variant: 0.04},
		{Name: "shared outage (both arms 40%)", Base: base, Control: 0.40, Variant: 0.40},
	}
}

// SweepRow is one (threshold, consecutive_checks) cell of the sweep.
type SweepRow struct {
	Threshold         float64 `json:"threshold"`
	ConsecutiveChecks int     `json:"consecutive_checks"`
	FalsePull         Result  `json:"false_pull"` // healthy variant
	Demo              Result  `json:"demo"`       // demo-like effect
}

// Sweep varies threshold x consecutive_checks and runs the no-effect and demo
// scenarios for each, so the defaults can be justified with numbers.
func Sweep(cfg Config, base float64, thresholds []float64, checks []int) []SweepRow {
	sc := DefaultScenarios(base)
	var rows []SweepRow
	for _, th := range thresholds {
		for _, n := range checks {
			c := cfg
			c.Params.Threshold, c.Params.ConsecutiveChecks = th, n
			rows = append(rows, SweepRow{th, n, Run(c, sc[0]), Run(c, sc[1])})
		}
	}
	return rows
}

// Describe renders a duration the way the table shows it ("-" for none).
func Describe(d time.Duration) string {
	if d == 0 {
		return "-"
	}
	return d.Round(time.Second).String()
}

// PerDay formats pulls per 24h.
func PerDay(x float64) string {
	if x > 1e6 {
		return "inf"
	}
	return fmt.Sprintf("%.2f", x)
}
