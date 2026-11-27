package decide

import (
	"math/rand/v2"
	"testing"
	"time"
)

func newRNG() *rand.Rand { return rand.New(rand.NewPCG(1, 2)) }

var t0 = time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

func params() Params {
	return Params{MinSamples: 200, Threshold: 0.95, ConsecutiveChecks: 2, Cooldown: 10 * time.Minute}
}

func TestProbWorse(t *testing.T) {
	same := Counts{Errors: 50, Total: 1000}
	tests := []struct {
		name     string
		ctrl, v  Counts
		min, max float64
	}{
		{"identical counts ~0.5", same, same, 0.45, 0.55},
		{"wildly worse variant ~1", Counts{5, 1000}, Counts{400, 1000}, 0.999, 1},
		{"much better variant ~0", Counts{400, 1000}, Counts{5, 1000}, 0, 0.001},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ProbWorse(tc.ctrl, tc.v, 0, newRNG())
			if got < tc.min || got > tc.max {
				t.Fatalf("got %.4f, want in [%.3f, %.3f]", got, tc.min, tc.max)
			}
		})
	}
	a := ProbWorse(Counts{10, 500}, Counts{20, 500}, 5000, newRNG())
	b := ProbWorse(Counts{10, 500}, Counts{20, 500}, 5000, newRNG())
	if a != b {
		t.Fatalf("same seed gave different results: %v vs %v", a, b)
	}
}

func TestEvaluateNoActionCases(t *testing.T) {
	tests := []struct {
		name       string
		ctrl, v    Counts
		wantAction Action
	}{
		{"below min samples even at 100% errors", Counts{1, 100}, Counts{100, 100}, ActionSkipSamples},
		{"control below min samples", Counts{0, 50}, Counts{400, 500}, ActionSkipSamples},
		{"shared outage: both fail equally", Counts{1600, 4000}, Counts{1600, 4000}, ActionNone},
		{"variant healthier", Counts{200, 500}, Counts{5, 500}, ActionNone},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Repeat so that a (wrongly) sticky streak would turn into a breach.
			st := State{}
			for i := 0; i < 3; i++ {
				var d Decision
				d, st = Evaluate(params(), tc.ctrl, tc.v, st, t0, newRNG())
				if d.Action != tc.wantAction {
					t.Fatalf("check %d: action %q (%s), want %q", i, d.Action, d.Reason, tc.wantAction)
				}
			}
		})
	}
}

func TestSharedOutageProbabilityFarBelowThreshold(t *testing.T) {
	d, _ := Evaluate(params(), Counts{1600, 4000}, Counts{1600, 4000}, State{}, t0, newRNG())
	if d.Probability < 0.35 || d.Probability > 0.65 {
		t.Fatalf("probability %.3f not near 0.5", d.Probability)
	}
}

func TestVariantOnlyFailureBreachesAfterConsecutiveChecks(t *testing.T) {
	ctrl, bad := Counts{5, 500}, Counts{200, 500} // ~1% vs ~40%

	d1, st := Evaluate(params(), ctrl, bad, State{}, t0, newRNG())
	if d1.Action != ActionPending || st.Streak != 1 {
		t.Fatalf("first check: %q streak %d (%s), want pending/1", d1.Action, st.Streak, d1.Reason)
	}
	d2, st := Evaluate(params(), ctrl, bad, st, t0.Add(15*time.Second), newRNG())
	if d2.Action != ActionBreach {
		t.Fatalf("second check: %q (%s), want breach", d2.Action, d2.Reason)
	}
	if st.Streak != 0 || !st.CooldownUntil.Equal(t0.Add(15*time.Second+10*time.Minute)) {
		t.Fatalf("state after breach wrong: %+v", st)
	}
	if d2.Probability < 0.95 || d2.VariantRate < d2.ControlRate {
		t.Fatalf("decision numbers not populated: %+v", d2)
	}
}

func TestCooldownRespected(t *testing.T) {
	ctrl, bad := Counts{5, 500}, Counts{200, 500}
	st := State{CooldownUntil: t0.Add(10 * time.Minute), Streak: 1}
	d, st2 := Evaluate(params(), ctrl, bad, st, t0.Add(time.Minute), newRNG())
	if d.Action != ActionCooldown || st2 != st {
		t.Fatalf("during cooldown: %q, state %+v", d.Action, st2)
	}
	// After the cooldown expires evaluation resumes.
	d, _ = Evaluate(params(), ctrl, bad, st, t0.Add(11*time.Minute), newRNG())
	if d.Action != ActionBreach { // streak was 1, this breaching check makes 2
		t.Fatalf("after cooldown: %q, want breach", d.Action)
	}
}

func TestSingleBreachFollowedByCleanCheckResetsStreak(t *testing.T) {
	ctrl, bad, good := Counts{5, 500}, Counts{200, 500}, Counts{5, 500}
	_, st := Evaluate(params(), ctrl, bad, State{}, t0, newRNG())
	if st.Streak != 1 {
		t.Fatalf("streak %d, want 1", st.Streak)
	}
	d, st := Evaluate(params(), ctrl, good, st, t0.Add(15*time.Second), newRNG())
	if d.Action != ActionNone || st.Streak != 0 {
		t.Fatalf("clean check: %q streak %d, want none/0", d.Action, st.Streak)
	}
	d, _ = Evaluate(params(), ctrl, bad, st, t0.Add(30*time.Second), newRNG())
	if d.Action != ActionPending {
		t.Fatalf("breach after reset: %q, want pending (streak restarted)", d.Action)
	}
}

func TestMinRelativeIncrease(t *testing.T) {
	p := params()
	p.MinRelativeIncrease = 2 // require variant >= 3x control
	// Statistically clear (P~1) but only ~1.5x worse: must not breach.
	d, _ := Evaluate(p, Counts{1000, 10000}, Counts{1500, 10000}, State{}, t0, newRNG())
	if d.Action != ActionNone {
		t.Fatalf("got %q (%s), want none", d.Action, d.Reason)
	}
}
