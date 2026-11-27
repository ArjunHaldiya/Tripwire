package main

import (
	"context"
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tripwire/internal/config"
	"tripwire/internal/decide"
	"tripwire/internal/flagsmith"
	"tripwire/internal/notify"
)

type fakeAdmin struct {
	alloc          float64
	pulled, tagged int
	pullErr        error
}

func (f *fakeAdmin) Variants(context.Context, string) ([]flagsmith.Variant, error) {
	return []flagsmith.Variant{{Name: "redesign", Allocation: f.alloc}}, nil
}
func (f *fakeAdmin) PullVariant(context.Context, string, string) (float64, error) {
	if f.pullErr != nil {
		return 0, f.pullErr
	}
	f.pulled++
	prev := f.alloc
	f.alloc = 0
	return prev, nil
}
func (f *fakeAdmin) TagFeature(context.Context, string, string) error { f.tagged++; return nil }

// fakeSource: control is healthy, redesign fails 40% of requests.
type fakeSource struct{}

func (fakeSource) Query(_ context.Context, _ config.Guardrail, variant string, _ time.Duration) (decide.Counts, error) {
	if variant == "control" {
		return decide.Counts{Errors: 5, Total: 500}, nil
	}
	return decide.Counts{Errors: 200, Total: 500}, nil
}

func newTestLoop(t *testing.T, mode string, on bool, a *fakeAdmin) (*loop, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	n, err := notify.New(path, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { n.Close() })
	cfg := &config.Config{
		Flagsmith: config.Flagsmith{KillSwitchFlag: "tripwire_enabled"},
		Experiments: []config.Experiment{{
			Flag: "checkout_redesign", Control: "control", Mode: mode, Window: time.Minute,
			MinSamplesPerVariant: 100, Threshold: 0.95, ConsecutiveChecks: 2, Cooldown: time.Minute,
			Guardrails: []config.Guardrail{{Name: "error_rate"}},
		}},
	}
	return &loop{
		cfg: cfg, admin: a, src: fakeSource{}, notifier: n,
		killSwitch: func(context.Context) (bool, error) { return on, nil },
		rng:        rand.New(rand.NewPCG(1, 2)), states: map[string]decideStates{}, now: time.Now,
	}, path
}

func TestEnforcePullsOnSecondCheck(t *testing.T) {
	a := &fakeAdmin{alloc: 50}
	l, audit := newTestLoop(t, "enforce", true, a)
	l.tick(context.Background())
	if a.pulled != 0 {
		t.Fatal("must not pull on the first breach")
	}
	l.tick(context.Background())
	if a.pulled != 1 || a.tagged != 1 {
		t.Fatalf("pulled=%d tagged=%d, want 1/1", a.pulled, a.tagged)
	}
	l.tick(context.Background()) // variant now at 0%: skipped, no audit line
	b, _ := os.ReadFile(audit)
	if lines := strings.Count(string(b), "\n"); lines != 2 {
		t.Fatalf("audit lines=%d want 2:\n%s", lines, b)
	}
	if !strings.Contains(string(b), `"pulled":true`) {
		t.Fatalf("audit should record the pull:\n%s", b)
	}
}

func TestDryRunNeverPulls(t *testing.T) {
	a := &fakeAdmin{alloc: 50}
	l, audit := newTestLoop(t, "dry_run", true, a)
	l.tick(context.Background())
	l.tick(context.Background())
	if a.pulled != 0 {
		t.Fatal("dry run pulled a variant")
	}
	b, _ := os.ReadFile(audit)
	if !strings.Contains(string(b), "DRY RUN") {
		t.Fatalf("audit should say DRY RUN:\n%s", b)
	}
}

func TestKillSwitchOffAndError(t *testing.T) {
	a := &fakeAdmin{alloc: 50}
	l, audit := newTestLoop(t, "enforce", false, a)
	l.tick(context.Background())
	l.tick(context.Background())
	l.killSwitch = func(context.Context) (bool, error) { return true, errors.New("flagsmith down") }
	l.tick(context.Background())
	l.tick(context.Background())
	if b, _ := os.ReadFile(audit); a.pulled != 0 || len(b) != 0 {
		t.Fatalf("kill switch off / unreadable must do nothing (pulled=%d, audit=%q)", a.pulled, b)
	}
}

func TestPullFailureRetriesNextTick(t *testing.T) {
	a := &fakeAdmin{alloc: 50, pullErr: errors.New("boom")}
	l, audit := newTestLoop(t, "enforce", true, a)
	l.tick(context.Background())
	l.tick(context.Background()) // breach, pull fails
	a.pullErr = nil
	l.tick(context.Background()) // retried immediately, not after the cooldown
	if a.pulled != 1 {
		t.Fatalf("pulled=%d, want retry to succeed", a.pulled)
	}
	if b, _ := os.ReadFile(audit); !strings.Contains(string(b), `"error":"boom"`) {
		t.Fatalf("failed pull should be audited with the error:\n%s", b)
	}
}

// --- Multi-guardrail semantics: error_rate + slow_requests ---------------------------------------

// scriptedSource returns counts per "guardrail/variant", or an error for guardrails in failing.
// Unlisted keys are healthy (5/500). The test mutates it between ticks.
type scriptedSource struct {
	counts  map[string]decide.Counts
	failing map[string]bool // guardrail name -> query errors
}

func (s *scriptedSource) Query(_ context.Context, g config.Guardrail, variant string, _ time.Duration) (decide.Counts, error) {
	if s.failing[g.Name] {
		return decide.Counts{}, errors.New("prometheus down")
	}
	if c, ok := s.counts[g.Name+"/"+variant]; ok {
		return c, nil
	}
	return decide.Counts{Errors: 5, Total: 500}, nil
}

var (
	healthy = decide.Counts{Errors: 5, Total: 500}
	broken  = decide.Counts{Errors: 200, Total: 500}
)

// twoGuardrailLoop is newTestLoop with both guardrails and a scripted source.
func twoGuardrailLoop(t *testing.T, a *fakeAdmin) (*loop, *scriptedSource, string) {
	t.Helper()
	l, audit := newTestLoop(t, "enforce", true, a)
	l.cfg.Experiments[0].Guardrails = []config.Guardrail{{Name: "error_rate"}, {Name: "slow_requests"}}
	src := &scriptedSource{counts: map[string]decide.Counts{}, failing: map[string]bool{}}
	l.src = src
	return l, src, audit
}

func ticks(l *loop, n int) {
	for i := 0; i < n; i++ {
		l.tick(context.Background())
	}
}

func TestLatencyBreachAlonePulls(t *testing.T) {
	a := &fakeAdmin{alloc: 50}
	l, src, audit := twoGuardrailLoop(t, a)
	src.counts["slow_requests/redesign"] = broken
	ticks(l, 2)
	if a.pulled != 1 || a.tagged != 1 {
		t.Fatalf("pulled=%d tagged=%d, want 1/1", a.pulled, a.tagged)
	}
	b, _ := os.ReadFile(audit)
	if !strings.Contains(string(b), `"guardrail":"slow_requests"`) || !strings.Contains(string(b), `slow_requests: P(worse)=`) ||
		!strings.Contains(string(b), `"pulled":true`) {
		t.Fatalf("audit should name slow_requests as the breaching guardrail:\n%s", b)
	}
}

func TestErrorBreachAlonePulls(t *testing.T) {
	a := &fakeAdmin{alloc: 50}
	l, src, audit := twoGuardrailLoop(t, a)
	src.counts["error_rate/redesign"] = broken
	ticks(l, 2)
	if a.pulled != 1 {
		t.Fatalf("pulled=%d, want 1", a.pulled)
	}
	b, _ := os.ReadFile(audit)
	for _, line := range strings.Split(string(b), "\n") {
		if strings.Contains(line, `"pulled":true`) && !strings.Contains(line, `"guardrail":"error_rate"`) {
			t.Fatalf("the pull should be attributed to error_rate:\n%s", line)
		}
	}
}

// Streaks are per (variant, guardrail): one breach on each guardrail must NOT add up to two.
func TestStreakNotSharedBetweenGuardrails(t *testing.T) {
	a := &fakeAdmin{alloc: 50}
	l, src, _ := twoGuardrailLoop(t, a)
	src.counts["error_rate/redesign"] = broken // tick 1: error_rate breaches (1 of 2)
	ticks(l, 1)
	delete(src.counts, "error_rate/redesign")
	src.counts["slow_requests/redesign"] = broken // tick 2: only slow_requests breaches (its 1 of 2)
	ticks(l, 1)
	if a.pulled != 0 {
		t.Fatal("a streak built on error_rate was continued by slow_requests")
	}
	ticks(l, 1) // slow_requests breaches a second time in a row: now it pulls
	if a.pulled != 1 {
		t.Fatalf("pulled=%d, want 1 after two consecutive slow_requests breaches", a.pulled)
	}
}

func TestHealthyOnBothGuardrailsNeverPulls(t *testing.T) {
	a := &fakeAdmin{alloc: 50}
	l, _, audit := twoGuardrailLoop(t, a)
	ticks(l, 4)
	if a.pulled != 0 {
		t.Fatal("pulled a healthy variant")
	}
	// 2 guardrails x 4 ticks, one audit line each.
	if b, _ := os.ReadFile(audit); strings.Count(string(b), "\n") != 8 {
		t.Fatalf("want 8 audit lines:\n%s", b)
	}
}

func TestOneGuardrailQueryErrorDoesNotBlockTheOther(t *testing.T) {
	a := &fakeAdmin{alloc: 50}
	l, src, audit := twoGuardrailLoop(t, a)
	src.failing["error_rate"] = true
	src.counts["slow_requests/redesign"] = broken
	ticks(l, 2)
	if a.pulled != 1 {
		t.Fatalf("pulled=%d: slow_requests must still pull while error_rate queries fail", a.pulled)
	}
	b, _ := os.ReadFile(audit)
	if !strings.Contains(string(b), `"action":"error"`) || !strings.Contains(string(b), `"error":"prometheus down"`) {
		t.Fatalf("query failure should be audited:\n%s", b)
	}
}

// After a pull the whole experiment cools down; the other guardrail must not pull again.
func TestPullStartsCooldownForAllGuardrails(t *testing.T) {
	a := &fakeAdmin{alloc: 50}
	l, src, _ := twoGuardrailLoop(t, a)
	src.counts["error_rate/redesign"] = broken
	src.counts["slow_requests/redesign"] = broken
	ticks(l, 2)
	a.alloc = 50 // someone restored the variant while still in cooldown
	ticks(l, 3)
	if a.pulled != 1 {
		t.Fatalf("pulled=%d, want exactly 1 (cooldown covers both guardrails)", a.pulled)
	}
}
