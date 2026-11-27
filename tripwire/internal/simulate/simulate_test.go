package simulate

import (
	"math"
	"math/rand/v2"
	"testing"
	"time"

	"tripwire/internal/decide"
)

// testCfg mirrors the demo (20 req/s total, 15s interval, 1m window) with the
// settings recommended by the backtest (threshold 0.999, 3 consecutive checks).
// Draws are reduced to keep the test fast under -race.
func testCfg(runs int) Config {
	return Config{
		Interval: 15 * time.Second, Window: time.Minute, Horizon: time.Hour,
		RPS: 10, Runs: runs, Seed: 1,
		Params: decide.Params{MinSamples: 200, Threshold: 0.999, ConsecutiveChecks: 3, Cooldown: 10 * time.Minute, Draws: 1000},
	}
}

func TestReproducibleAndIndependentOfWorkers(t *testing.T) {
	cfg := testCfg(40)
	sc := DefaultScenarios(0.02)[2] // subtle effect: pulls at varied times
	cfg.Workers = 1
	a := Run(cfg, sc)
	cfg.Workers = 7
	b := Run(cfg, sc)
	if a != b {
		t.Fatalf("same seed, different results:\n%+v\n%+v", a, b)
	}
	cfg.Seed = 2
	if c := Run(cfg, sc); c == a {
		t.Fatalf("different seed gave identical results")
	}
}

// With window == interval == horizon there is exactly one check on fresh data, so
// the pull rate is the single-check false-positive rate. For a uniform-prior
// Beta posterior that should be about 5% at threshold 0.95. This ties the
// simulator to theory.
func TestSingleCheckCalibration(t *testing.T) {
	cfg := testCfg(4000)
	cfg.Window, cfg.Horizon = 15*time.Second, 15*time.Second
	cfg.RPS = 20 // ~300 requests per arm
	cfg.Params.Threshold, cfg.Params.ConsecutiveChecks = 0.95, 1
	r := Run(cfg, DefaultScenarios(0.02)[0])
	t.Logf("single-check false-pull rate at threshold 0.95: %.1f%%", 100*r.PullRate)
	if r.PullRate < 0.02 || r.PullRate > 0.08 {
		t.Fatalf("single-check false-pull rate %.3f, want about 0.05", r.PullRate)
	}
}

func TestNoEffectFalsePullRate(t *testing.T) {
	r := Run(testCfg(150), DefaultScenarios(0.02)[0])
	t.Logf("no effect, recommended settings: %.1f%% of runs pulled within 1h (%.2f/day)", 100*r.PullRate, r.PullsPer24h)
	if r.PullRate >= 0.05 {
		t.Fatalf("false-pull rate %.3f per hour, want < 0.05", r.PullRate)
	}
	// The old demo settings (0.95 x 2) must be visibly worse: repeated looks
	// at a sliding window inflate false positives. This documents why we moved.
	old := testCfg(60)
	old.Params.Threshold, old.Params.ConsecutiveChecks = 0.95, 2
	o := Run(old, DefaultScenarios(0.02)[0])
	t.Logf("no effect, threshold 0.95 x 2 checks: %.1f%% per hour", 100*o.PullRate)
	if o.PullRate <= r.PullRate {
		t.Fatalf("expected looser settings (%.3f) to false-pull more than recommended (%.3f)", o.PullRate, r.PullRate)
	}
}

func TestDemoEffectDetectedFast(t *testing.T) {
	r := Run(testCfg(200), DefaultScenarios(0.02)[1])
	t.Logf("demo effect: detected %.1f%%, median %s, p95 %s", 100*r.PullRate, r.MedianTTP, r.P95TTP)
	if r.PullRate < 0.95 || r.MedianTTP >= 2*time.Minute {
		t.Fatalf("demo effect: detected %.3f, median %s", r.PullRate, r.MedianTTP)
	}
}

func TestSharedOutageNotPulled(t *testing.T) {
	r := Run(testCfg(150), DefaultScenarios(0.02)[3])
	t.Logf("shared outage: %.1f%% of runs pulled within 1h", 100*r.PullRate)
	if r.PullRate >= 0.05 {
		t.Fatalf("shared outage pulled in %.3f of runs, want ~0", r.PullRate)
	}
}

func TestSamplers(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 8))
	const n = 40000
	moments := func(draw func() float64) (mean, variance float64) {
		var s, s2 float64
		for i := 0; i < n; i++ {
			x := draw()
			s, s2 = s+x, s2+x*x
		}
		mean = s / n
		return mean, s2/n - mean*mean
	}
	near := func(name string, got, want float64) {
		if math.Abs(got-want) > 0.04*want+0.02 {
			t.Errorf("%s = %.3f, want about %.3f", name, got, want)
		}
	}
	for _, tc := range []struct {
		n int
		p float64
	}{{150, 0.02}, {150, 0.2}, {150, 0.6}, {1000, 0.4}, {5, 0.5}} {
		m, v := moments(func() float64 { return float64(Binomial(rng, tc.n, tc.p)) })
		near("binomial mean", m, float64(tc.n)*tc.p)
		near("binomial variance", v, float64(tc.n)*tc.p*(1-tc.p))
	}
	for _, mean := range []float64{2, 150} {
		m, v := moments(func() float64 { return float64(Poisson(rng, mean)) })
		near("poisson mean", m, mean)
		near("poisson variance", v, mean)
	}
	if Binomial(rng, 10, 0) != 0 || Binomial(rng, 10, 1) != 10 {
		t.Error("binomial edge cases")
	}
}
