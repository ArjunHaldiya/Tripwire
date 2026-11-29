package notify

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func sample() Entry {
	return Entry{
		Time: time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC), Experiment: "checkout_redesign",
		Flag: "checkout_redesign", Variant: "redesign", Guardrail: "error_rate", Mode: "enforce",
		Action: "breach", Reason: "P(worse)=0.999", Probability: 0.999, Threshold: 0.95,
		ControlErrors: 5, ControlTotal: 500, VariantErrors: 200, VariantTotal: 500,
		ControlRate: 0.01, VariantRate: 0.4, Pulled: true,
	}
}

func TestAuditWritesOneJSONLinePerCall(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "audit.jsonl") // dir must be created
	n, err := New(path, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		e := sample()
		e.Streak = i
		if err := n.Audit(e); err != nil {
			t.Fatal(err)
		}
	}
	n.Close()

	f, _ := os.Open(path)
	defer f.Close()
	sc := bufio.NewScanner(f)
	lines := 0
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("line %d not JSON: %v", lines, err)
		}
		if m["variant"] != "redesign" || m["pulled"] != true || m["variant_errors"] != float64(200) {
			t.Fatalf("unexpected fields: %v", m)
		}
		if _, ok := m["error"]; ok {
			t.Fatal("empty error should be omitted")
		}
		if _, ok := m["message"]; ok {
			t.Fatal("empty message should be omitted")
		}
		lines++
	}
	if lines != 3 {
		t.Fatalf("got %d lines, want 3", lines)
	}
}

func TestAuditAppendsToExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	for i := 0; i < 2; i++ {
		n, err := New(path, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		n.Audit(sample())
		n.Close()
	}
	b, _ := os.ReadFile(path)
	if got := strings.Count(string(b), "\n"); got != 2 {
		t.Fatalf("got %d lines, want 2", got)
	}
}

func TestWebhookPostsTextAndEntry(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("bad request: %s %s", r.Method, r.Header.Get("Content-Type"))
		}
		json.NewDecoder(r.Body).Decode(&got)
	}))
	defer srv.Close()
	n, err := New(filepath.Join(t.TempDir(), "a.jsonl"), srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	if err := n.Webhook(context.Background(), sample()); err != nil {
		t.Fatal(err)
	}
	embeds, _ := got["embeds"].([]any)
	if got["text"] == "" || got["content"] == "" || got["entry"] == nil || len(embeds) != 1 {
		t.Fatalf("unexpected payload: %v", got)
	}
	if !strings.Contains(got["content"].(string), "withdrew variant `redesign`") {
		t.Fatalf("headline should name the variant: %v", got["content"])
	}
}

func TestRenderCases(t *testing.T) {
	pulled := sample()
	pulled.Streak, pulled.PreviousAllocation, pulled.Threshold = 3, 50, 0.999
	pulled.WindowSeconds, pulled.IntervalSeconds, pulled.Control = 60, 15, "control"

	dry := pulled
	dry.Pulled, dry.Mode = false, "dry_run"

	failed := pulled
	failed.Pulled, failed.Error = false, "admin API returned 500"

	slow := pulled
	slow.Guardrail = "slow_requests"

	tagFail := pulled
	tagFail.Error = "tag failed: boom"

	cases := []struct {
		name    string
		e       Entry
		color   int
		headIn  string
		bodyIn  []string
		bodyOut []string
	}{
		{"pulled", pulled, colorRed, "withdrew variant `redesign` from checkout_redesign",
			[]string{"Variant withdrawn: checkout_redesign / redesign", "allocation 50% → 0%", "40.0%", "1.0%",
				"99.9% threshold", "3 consecutive checks", "15 s apart", "last 1 minute",
				"✓ Feature tagged `tripwire:compromised`", "tripwire restore checkout_redesign redesign 50",
				"Tripwire · enforce mode", "error-rate"}, []string{"✗"}},
		{"dry run", dry, colorAmber, "(dry run)",
			[]string{"dry run", "flag was not changed", "Tripwire · dry run mode"}, []string{"→ 0%", "tripwire restore", "✓"}},
		{"failed", failed, colorAmber, "could not withdraw",
			[]string{"admin API returned 500", "retries on the next check"}, []string{"→ 0%", "✓"}},
		{"slow guardrail", slow, colorRed, "withdrew",
			[]string{"slow-request (over 500 ms)"}, nil},
		{"tag failed", tagFail, colorRed, "withdrew",
			[]string{"✗ Tagging failed: tag failed: boom", "✓ Allocation set to 0%"}, nil},
	}
	for _, c := range cases {
		m := render(c.e)
		all := m.title + "\n" + m.slackText()
		if m.color != c.color || !strings.Contains(m.headline, c.headIn) {
			t.Errorf("%s: color=%x headline=%q", c.name, m.color, m.headline)
		}
		for _, w := range c.bodyIn {
			if !strings.Contains(all, w) {
				t.Errorf("%s: message missing %q:\n%s", c.name, w, all)
			}
		}
		for _, w := range c.bodyOut {
			if strings.Contains(all, w) {
				t.Errorf("%s: message should not contain %q:\n%s", c.name, w, all)
			}
		}
	}
	if os.Getenv("SHOW_RENDER") != "" {
		t.Log("\n" + render(pulled).slackText())
	}
}

func TestWebhookDisabledAndErrors(t *testing.T) {
	n, _ := New(filepath.Join(t.TempDir(), "a.jsonl"), "", nil)
	if err := n.Webhook(context.Background(), sample()); err != nil {
		t.Fatalf("disabled webhook should be a no-op: %v", err)
	}
	n.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	defer srv.Close()
	n, _ = New(filepath.Join(t.TempDir(), "b.jsonl"), srv.URL, nil)
	defer n.Close()
	if err := n.Webhook(context.Background(), sample()); err == nil {
		t.Fatal("expected error on HTTP 500")
	}
}
