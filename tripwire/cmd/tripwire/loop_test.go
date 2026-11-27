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
