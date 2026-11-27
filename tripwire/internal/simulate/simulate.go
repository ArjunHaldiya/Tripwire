// Package simulate answers two questions about Tripwire's decision rule:
// "how often does it pull a healthy variant?" and "how fast does it pull a
// broken one?" It replays the REAL decide.Evaluate over many simulated runs.
//
// Model (all assumptions, nothing here is measured from production):
//   - Time advances in `Interval` steps. Each step, each arm receives
//     Poisson(RPS*Interval) requests (or exactly RPS*Interval if Fixed), and each
//     request fails independently with the arm's true error rate (Binomial).
//   - The guardrail window is a SLIDING window of Window/Interval steps, so
//     consecutive checks share most of their data, exactly like Prometheus
//     increase() over [window] in production. The window is full at t=0 and
//     holds healthy traffic at the base rate (steady state before the "incident").
//   - At t=0 the incident starts: control and variant switch to their scenario
//     rates. A check runs at the end of every step and calls decide.Evaluate with
//     the real Params and the State carried over from the previous check.
//   - A run ends at the first ActionBreach (a pull) or at the horizon. Cooldown
//     therefore never matters. Time-to-pull is measured from the incident start.
//   - Requests are independent and rates are constant. Real traffic has bursts,
//     diurnal patterns and correlated failures, which make false pulls MORE likely
//     than this model says. Treat the numbers as a floor, not a guarantee.
//   - Draws (Monte Carlo samples per check) is lower than production's 20000 for
//     speed, which adds a little noise to P(worse) near the threshold.
package simulate

import (
	"math"
	"math/rand/v2"
	"runtime"
	"slices"
	"sync"
	"time"

	"tripwire/internal/decide"
)

// Scenario is a pair of true error rates that apply from t=0. Base is what both
// arms had before the incident (it fills the window).
type Scenario struct {
	Name                   string
	Base, Control, Variant float64
}

// Config is everything a simulation needs.
type Config struct {
	Interval, Window, Horizon time.Duration
	RPS                       float64 // requests per second PER ARM
	Fixed                     bool    // exactly RPS*Interval requests per step instead of Poisson
	Params                    decide.Params
	Runs                      int
	Seed                      uint64
	Workers                   int // 0 => runtime.NumCPU()
}

// Result summarises Runs independent runs of one scenario.
type Result struct {
	Scenario    Scenario      `json:"scenario"`
	Runs        int           `json:"runs"`
	Pulls       int           `json:"pulls"`
	PullRate    float64       `json:"pull_rate_within_horizon"`
	PullsPer24h float64       `json:"pulls_per_24h"` // hazard-equivalent, see Run doc
	MedianTTP   time.Duration `json:"median_time_to_pull_ns"`
	P95TTP      time.Duration `json:"p95_time_to_pull_ns"`
}

// Run simulates cfg.Runs independent runs of sc. Each run is seeded from
// (Seed, run index), so the result does not depend on the worker count.
// PullsPer24h converts the within-horizon pull probability p into events per
// day assuming a constant hazard: -ln(1-p) * (24h/Horizon).
func Run(cfg Config, sc Scenario) Result {
	workers := cfg.Workers
	if workers <= 0 {
		workers = runtime.NumCPU()
	}
	ttp := make([]time.Duration, cfg.Runs) // 0 = no pull
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := w; i < cfg.Runs; i += workers {
				rng := rand.New(rand.NewPCG(cfg.Seed, uint64(i)+1))
				ttp[i] = runOnce(cfg, sc, rng)
			}
		}()
	}
	wg.Wait()

	res := Result{Scenario: sc, Runs: cfg.Runs}
	var pulled []time.Duration
	for _, d := range ttp {
		if d > 0 {
			pulled = append(pulled, d)
		}
	}
	res.Pulls = len(pulled)
	res.PullRate = float64(res.Pulls) / float64(cfg.Runs)
	if res.Pulls > 0 { // (avoids printing -0)
		// Cap at (Runs-0.5)/Runs so "every run pulled" stays finite (a lower bound).
		p := math.Min(res.PullRate, 1-0.5/float64(cfg.Runs))
		res.PullsPer24h = -math.Log(1-p) * float64(24*time.Hour) / float64(cfg.Horizon)
	}
	slices.Sort(pulled)
	if n := len(pulled); n > 0 {
		res.MedianTTP = pulled[n/2]
		res.P95TTP = pulled[min(n-1, int(math.Ceil(0.95*float64(n)))-1)]
	}
	return res
}

// runOnce returns the time of the first pull, or 0 if none within the horizon.
func runOnce(cfg Config, sc Scenario, rng *rand.Rand) time.Duration {
	steps := int(cfg.Horizon / cfg.Interval)
	w := max(1, int(cfg.Window/cfg.Interval))
	mean := cfg.RPS * cfg.Interval.Seconds()
	start := time.Unix(0, 0)

	// One ring buffer of per-step counts per arm, pre-filled with healthy traffic.
	ctrl, vari := newWindow(w), newWindow(w)
	for i := 0; i < w; i++ {
		ctrl.push(draw(rng, mean, sc.Base, cfg.Fixed))
		vari.push(draw(rng, mean, sc.Base, cfg.Fixed))
	}

	var st decide.State
	for k := 1; k <= steps; k++ {
		ctrl.push(draw(rng, mean, sc.Control, cfg.Fixed))
		vari.push(draw(rng, mean, sc.Variant, cfg.Fixed))
		now := start.Add(time.Duration(k) * cfg.Interval)
		var d decide.Decision
		d, st = decide.Evaluate(cfg.Params, ctrl.counts(), vari.counts(), st, now, rng)
		if d.Action == decide.ActionBreach {
			return time.Duration(k) * cfg.Interval
		}
	}
	return 0
}

// window is a ring buffer holding the last n steps and their running sums.
type window struct {
	buf  []decide.Counts
	next int
	sum  decide.Counts
}

func newWindow(n int) *window { return &window{buf: make([]decide.Counts, n)} }

func (w *window) push(c decide.Counts) {
	old := w.buf[w.next]
	w.sum.Errors += c.Errors - old.Errors
	w.sum.Total += c.Total - old.Total
	w.buf[w.next] = c
	w.next = (w.next + 1) % len(w.buf)
}

func (w *window) counts() decide.Counts { return w.sum }

// draw simulates one step of one arm.
func draw(rng *rand.Rand, mean, errRate float64, fixed bool) decide.Counts {
	n := int(math.Round(mean))
	if !fixed {
		n = Poisson(rng, mean)
	}
	return decide.Counts{Errors: float64(Binomial(rng, n, errRate)), Total: float64(n)}
}

// Binomial samples Binomial(n, p). It is exact (sequential inversion) when
// n*min(p,1-p) < 30 and uses a rounded, clamped normal approximation otherwise.
func Binomial(rng *rand.Rand, n int, p float64) int {
	if n <= 0 || p <= 0 {
		return 0
	}
	if p >= 1 {
		return n
	}
	if p > 0.5 { // work with the rarer outcome
		return n - Binomial(rng, n, 1-p)
	}
	np := float64(n) * p
	if np >= 30 {
		x := math.Round(np + math.Sqrt(np*(1-p))*rng.NormFloat64())
		return int(math.Min(math.Max(x, 0), float64(n)))
	}
	// Inversion: walk the CDF from 0 using P(k+1) = P(k) * (n-k)/(k+1) * p/(1-p).
	q := 1 - p
	pk := math.Pow(q, float64(n))
	u := rng.Float64()
	k := 0
	for u > pk && k < n {
		u -= pk
		pk *= float64(n-k) / float64(k+1) * p / q
		k++
	}
	return k
}

// Poisson samples Poisson(mean): Knuth's product method for small means, a
// rounded normal approximation for mean >= 30.
func Poisson(rng *rand.Rand, mean float64) int {
	if mean <= 0 {
		return 0
	}
	if mean >= 30 {
		return int(math.Max(math.Round(mean+math.Sqrt(mean)*rng.NormFloat64()), 0))
	}
	l, k, prod := math.Exp(-mean), 0, rng.Float64()
	for prod > l {
		k++
		prod *= rng.Float64()
	}
	return k
}
