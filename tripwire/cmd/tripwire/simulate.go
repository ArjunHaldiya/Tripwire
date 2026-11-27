package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"time"

	"tripwire/internal/config"
	"tripwire/internal/decide"
	"tripwire/internal/simulate"
)

// runSimulate implements `tripwire simulate`: a statistical backtest of the real
// decision rule. It needs no Flagsmith, Prometheus or environment variables.
func runSimulate(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("simulate", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "optional tripwire.yaml: take interval, window, thresholds from its first experiment")
	interval := fs.Duration("interval", 15*time.Second, "check interval")
	window := fs.Duration("window", time.Minute, "guardrail look-back window")
	horizon := fs.Duration("horizon", time.Hour, "simulated time per run")
	minSamples := fs.Int("min-samples", 200, "min_samples_per_variant")
	threshold := fs.Float64("threshold", 0.95, "threshold")
	consecutive := fs.Int("consecutive", 2, "consecutive_checks")
	minRel := fs.Float64("min-relative-increase", 0, "min_relative_increase (0 = off)")
	cooldown := fs.Duration("cooldown", 10*time.Minute, "cooldown (irrelevant here: a run ends at its first pull)")
	rps := fs.Float64("rps", 20, "total requests/s, split evenly between control and the variant (the demo's default)")
	fixed := fs.Bool("fixed-traffic", false, "exactly rps*interval requests per step instead of Poisson")
	base := fs.Float64("base-rate", 0.02, "healthy error rate of both arms in the no-effect and shared-outage scenarios")
	runs := fs.Int("runs", 2000, "simulated runs per scenario")
	draws := fs.Int("draws", 2000, "Monte Carlo draws per check (production uses 20000; fewer = faster, noisier)")
	seed := fs.Uint64("seed", 1, "random seed (same seed => same numbers)")
	sweep := fs.Bool("sweep", false, "also sweep threshold {0.90,0.95,0.99,0.999} x consecutive_checks {1,2,3}")
	sweepRuns := fs.Int("sweep-runs", 1000, "runs per sweep cell")
	asJSON := fs.Bool("json", false, "machine-readable output")
	if err := fs.Parse(args); err != nil {
		return err
	}

	p := decide.Params{MinSamples: *minSamples, Threshold: *threshold, ConsecutiveChecks: *consecutive,
		MinRelativeIncrease: *minRel, Cooldown: *cooldown, Draws: *draws}
	if *cfgPath != "" {
		c, err := config.Load(*cfgPath)
		if err != nil {
			return err
		}
		e := c.Experiments[0]
		*interval, *window = c.Interval, e.Window
		p = e.Params()
		p.Draws = *draws
	}
	cfg := simulate.Config{Interval: *interval, Window: *window, Horizon: *horizon, RPS: *rps / 2,
		Fixed: *fixed, Params: p, Runs: *runs, Seed: *seed}

	start := time.Now()
	var results []simulate.Result
	for _, sc := range simulate.DefaultScenarios(*base) {
		results = append(results, simulate.Run(cfg, sc))
	}
	var rows []simulate.SweepRow
	if *sweep {
		sc := cfg
		sc.Runs = *sweepRuns
		rows = simulate.Sweep(sc, *base, []float64{0.90, 0.95, 0.99, 0.999}, []int{1, 2, 3})
	}
	elapsed := time.Since(start)

	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{"config": cfg, "results": results, "sweep": rows, "elapsed_seconds": elapsed.Seconds()})
	}
	printSimulation(out, cfg, results, rows, elapsed)
	return nil
}

func printSimulation(w io.Writer, cfg simulate.Config, results []simulate.Result, rows []simulate.SweepRow, elapsed time.Duration) {
	p := cfg.Params
	fmt.Fprintf(w, "Tripwire backtest: replays the real decide.Evaluate on simulated traffic (%d runs/scenario, seed %d)\n", cfg.Runs, cfg.Seed)
	fmt.Fprintf(w, "Settings: interval %s, window %s, min_samples %d, threshold %g, consecutive_checks %d, min_relative_increase %.2f, %.0f req/s per arm, horizon %s\n",
		cfg.Interval, cfg.Window, p.MinSamples, p.Threshold, p.ConsecutiveChecks, p.MinRelativeIncrease, cfg.RPS, cfg.Horizon)
	traffic := "Poisson"
	if cfg.Fixed {
		traffic = "fixed"
	}
	fmt.Fprintf(w, "Assumptions: %s request counts per step, independent errors at constant rates, sliding window full of healthy traffic at t=0,\n", traffic)
	fmt.Fprintf(w, "  incident starts at t=0, a run ends at its first pull, %d Monte Carlo draws per check (production: 20000). Real traffic is burstier,\n", p.Draws)
	fmt.Fprintf(w, "  so treat false-pull numbers as a lower bound.\n\n")

	fmt.Fprintf(w, "%-38s %10s %12s %10s %10s\n", "scenario", "pulled", "pulls/24h", "median", "p95")
	for _, r := range results {
		perDay := "n/a" // only meaningful when the arms truly do not differ (a pull is a false pull)
		if r.Scenario.Control == r.Scenario.Variant {
			perDay = simulate.PerDay(r.PullsPer24h)
		}
		fmt.Fprintf(w, "%-38s %9.1f%% %12s %10s %10s\n", r.Scenario.Name, 100*r.PullRate, perDay,
			simulate.Describe(r.MedianTTP), simulate.Describe(r.P95TTP))
	}
	fmt.Fprintf(w, "(pulled = share of runs with a pull within %s; for the two no-difference scenarios that is the FALSE pull rate, pulls/24h = -ln(1-rate) x 24h/horizon;\n median/p95 = time from incident start to pull, among pulled runs)\n", cfg.Horizon)

	if len(rows) > 0 {
		fmt.Fprintf(w, "\nSweep (healthy variant at %.0f%% errors vs demo effect 1%% -> 20%%):\n", 100*results[0].Scenario.Base)
		fmt.Fprintf(w, "%9s %12s %20s %14s %14s %10s\n", "threshold", "consecutive", "false pulls/hour", "pulls/24h", "demo detected", "demo median")
		for _, r := range rows {
			fmt.Fprintf(w, "%9.3f %12d %19.1f%% %14s %13.1f%% %10s\n", r.Threshold, r.ConsecutiveChecks, 100*r.FalsePull.PullRate,
				simulate.PerDay(r.FalsePull.PullsPer24h), 100*r.Demo.PullRate, simulate.Describe(r.Demo.MedianTTP))
		}
		fmt.Fprintf(w, "(false pulls/hour is the pull rate on the no-effect scenario within the horizon; it is per hour only when horizon is 1h)\n")
	}
	fmt.Fprintf(w, "\nRuntime: %.1fs\n", elapsed.Seconds())
}
