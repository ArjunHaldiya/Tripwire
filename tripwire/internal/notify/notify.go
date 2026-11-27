// Package notify records every Tripwire decision: a JSONL audit log (always)
// and an optional webhook (Slack/Discord-compatible).
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Entry is one decision with the numbers that produced it.
type Entry struct {
	Time          time.Time `json:"time"`
	Experiment    string    `json:"experiment"`
	Flag          string    `json:"flag"`
	Variant       string    `json:"variant"`
	Guardrail     string    `json:"guardrail"`
	Mode          string    `json:"mode"`
	Action        string    `json:"action"`
	Reason        string    `json:"reason"`
	Message       string    `json:"message,omitempty"`
	Probability   float64   `json:"probability"`
	Threshold     float64   `json:"threshold"`
	Streak        int       `json:"streak"`
	ControlErrors float64   `json:"control_errors"`
	ControlTotal  float64   `json:"control_total"`
	VariantErrors float64   `json:"variant_errors"`
	VariantTotal  float64   `json:"variant_total"`
	ControlRate   float64   `json:"control_rate"`
	VariantRate   float64   `json:"variant_rate"`
	Pulled        bool      `json:"pulled"`
	Error         string    `json:"error,omitempty"`
}

type Notifier struct {
	mu         sync.Mutex
	f          *os.File
	webhookURL string
	hc         *http.Client
}

// New opens (creating parent dirs) the audit file in append mode. An empty
// webhookURL disables the webhook.
func New(auditPath, webhookURL string, hc *http.Client) (*Notifier, error) {
	if err := os.MkdirAll(filepath.Dir(auditPath), 0o755); err != nil {
		return nil, fmt.Errorf("create audit log dir: %w", err)
	}
	f, err := os.OpenFile(auditPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open audit log: %w", err)
	}
	if hc == nil {
		hc = &http.Client{}
	}
	return &Notifier{f: f, webhookURL: webhookURL, hc: hc}, nil
}

// Audit appends one JSON line. Safe for concurrent use.
func (n *Notifier) Audit(e Entry) error {
	line, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("marshal audit entry: %w", err)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if _, err := n.f.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("write audit log: %w", err)
	}
	return nil // O_APPEND writes hit the OS immediately; no per-line fsync needed for a demo
}

// Webhook posts the entry. "text" is for Slack, "content" for Discord; both
// carry the same message. No-op when no webhook is configured.
func (n *Notifier) Webhook(ctx context.Context, e Entry) error {
	if n.webhookURL == "" {
		return nil
	}
	msg := e.Message
	if msg == "" {
		msg = fmt.Sprintf("Tripwire [%s] %s variant %q of %s: %s", e.Mode, e.Action, e.Variant, e.Flag, e.Reason)
	}
	body, err := json.Marshal(map[string]any{"text": msg, "content": msg, "entry": e})
	if err != nil {
		return fmt.Errorf("marshal webhook body: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.webhookURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build webhook request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := n.hc.Do(req)
	if err != nil {
		return fmt.Errorf("post webhook: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode >= 300 {
		return fmt.Errorf("webhook returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func (n *Notifier) Close() error { return n.f.Close() }
