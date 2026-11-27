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
	if got["text"] == "" || got["text"] != got["content"] || got["entry"] == nil {
		t.Fatalf("unexpected payload: %v", got)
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
