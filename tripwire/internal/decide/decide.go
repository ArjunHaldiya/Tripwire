// Package decide holds Tripwire's pure decision logic: given error counts for
// the control and one variant, should the variant be pulled? No I/O, no clock,
// no global randomness, so it is fully unit-testable.
package decide

import (
	"fmt"
	"math"
	"math/rand/v2"
	"time"
)

// Counts is a guardrail observation over the window. Floats because
// Prometheus increase() extrapolates and returns non-integers.
type Counts struct{ Errors, Total float64 }

// Rate is errors/total (0 when there is no traffic).
func (c Counts) Rate() float64 {
	if c.Total <= 0 {
		return 0
	}
	return c.Errors / c.Total
}

// Params are the per-experiment knobs (see tripwire.yaml).
type Params struct {
	MinSamples          int           // each arm needs at least this many requests
	Threshold           float64       // P(variant worse) needed to count a check as a breach
	ConsecutiveChecks   int           // breaches in a row needed to act
	MinRelativeIncrease float64       // optional: also require (variant-control)/control >= this; 0 disables
	Cooldown            time.Duration // quiet period after acting
	Draws               int           // Monte Carlo draws; 0 => 20000
}

// State is what the caller remembers between checks, one per (experiment, variant).
type State struct {
	Streak        int
	CooldownUntil time.Time
}

type Action string

const (
	ActionNone        Action = "none"
	ActionSkipSamples Action = "skip_min_samples"
	ActionCooldown    Action = "cooldown"
	ActionPending     Action = "breach_pending"
	ActionBreach      Action = "breach"
)

// Decision is the outcome of one check, with every number that led to it
// (the caller writes these to the audit log).
type Decision struct {
	Action                                     Action
	Reason                                     string
	Probability                                float64
	Streak                                     int
	ControlRate, VariantRate, RelativeIncrease float64
	Control, Variant                           Counts
}

// ProbWorse estimates P(p_variant > p_control), where each arm's true error
// rate has a Beta(1+errors, 1+successes) posterior (uniform prior), by Monte
// Carlo. Seeded rng => reproducible.
func ProbWorse(control, variant Counts, draws int, rng *rand.Rand) float64 {
	if draws <= 0 {
		draws = 20000
	}
	ca, cb := betaParams(control)
	va, vb := betaParams(variant)
	worse := 0
	for i := 0; i < draws; i++ {
		if betaSample(rng, va, vb) > betaSample(rng, ca, cb) {
			worse++
		}
	}
	return float64(worse) / float64(draws)
}

func betaParams(c Counts) (alpha, beta float64) {
	errs := math.Max(c.Errors, 0)
	succ := math.Max(c.Total-errs, 0)
	return 1 + errs, 1 + succ
}

// betaSample draws Beta(a,b) as X/(X+Y) with X~Gamma(a), Y~Gamma(b).
func betaSample(rng *rand.Rand, a, b float64) float64 {
	x, y := gammaSample(rng, a), gammaSample(rng, b)
	return x / (x + y)
}

// gammaSample draws Gamma(shape, 1) for shape >= 1 using Marsaglia-Tsang
// (2000). Our shapes are always >= 1 because of the "1+" in the posteriors.
func gammaSample(rng *rand.Rand, shape float64) float64 {
	d := shape - 1.0/3
	c := 1 / math.Sqrt(9*d)
	for {
		x := rng.NormFloat64()
		v := 1 + c*x
		if v <= 0 {
			continue
		}
		v = v * v * v
		u := rng.Float64()
		if math.Log(u) < 0.5*x*x+d-d*v+d*math.Log(v) {
			return d * v
		}
	}
}

// Evaluate runs one check for one variant against the control and returns the
// decision plus the new state. See package doc and the README for the rules.
func Evaluate(p Params, control, variant Counts, st State, now time.Time, rng *rand.Rand) (Decision, State) {
	d := Decision{
		Control: control, Variant: variant,
		ControlRate: control.Rate(), VariantRate: variant.Rate(),
		Streak: st.Streak,
	}

	// 1. Still cooling down after a previous pull: do nothing, keep the streak.
	if now.Before(st.CooldownUntil) {
		d.Action = ActionCooldown
		d.Reason = fmt.Sprintf("cooling down until %s", st.CooldownUntil.UTC().Format(time.RFC3339))
		return d, st
	}

	// 2. Not enough traffic in either arm: no verdict, and any streak is stale.
	min := float64(p.MinSamples)
	if control.Total < min || variant.Total < min {
		d.Action = ActionSkipSamples
		d.Streak = 0
		d.Reason = fmt.Sprintf("need >= %d samples per arm (control %.0f, variant %.0f)", p.MinSamples, control.Total, variant.Total)
		st.Streak = 0
		return d, st
	}

	// 3. Bayesian comparison.
	d.Probability = ProbWorse(control, variant, p.Draws, rng)
	d.RelativeIncrease = (d.VariantRate - d.ControlRate) / math.Max(d.ControlRate, 1e-9)
	breached := d.Probability >= p.Threshold &&
		(p.MinRelativeIncrease == 0 || d.RelativeIncrease >= p.MinRelativeIncrease)

	if breached {
		st.Streak++
	} else {
		st.Streak = 0
	}
	d.Streak = st.Streak

	nums := fmt.Sprintf("P(worse)=%.3f, error rate control %.2f%% vs variant %.2f%%",
		d.Probability, 100*d.ControlRate, 100*d.VariantRate)
	switch {
	case breached && st.Streak >= p.ConsecutiveChecks:
		d.Action = ActionBreach
		d.Reason = fmt.Sprintf("%s; breach on %d consecutive checks", nums, st.Streak)
		st.Streak = 0
		st.CooldownUntil = now.Add(p.Cooldown)
	case breached:
		d.Action = ActionPending
		d.Reason = fmt.Sprintf("%s; breach %d of %d", nums, st.Streak, p.ConsecutiveChecks)
	default:
		d.Action = ActionNone
		d.Reason = fmt.Sprintf("%s; within threshold %.2f", nums, p.Threshold)
	}
	return d, st
}
