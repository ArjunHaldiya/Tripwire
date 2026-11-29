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
	"strings"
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
	// PreviousAllocation is the variant's share (percent) before it was pulled.
	PreviousAllocation float64 `json:"previous_allocation,omitempty"`
	// Context for the webhook text: the control's name and the decision rule in force.
	Control           string `json:"control,omitempty"`
	WindowSeconds     int    `json:"window_seconds,omitempty"`
	IntervalSeconds   int    `json:"interval_seconds,omitempty"`
	ConsecutiveChecks int    `json:"consecutive_checks,omitempty"`
	Error             string `json:"error,omitempty"`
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

// Webhook posts a human-readable version of the entry. One payload serves both
// chat apps, because each ignores the keys it doesn't know:
//   - Discord shows "content" (a one-line headline) plus the "embeds" card.
//   - Slack shows "text" (the full message as plain lines).
//
// The raw entry rides along under "entry" for anyone parsing the webhook.
// No-op when no webhook is configured.
func (n *Notifier) Webhook(ctx context.Context, e Entry) error {
	if n.webhookURL == "" {
		return nil
	}
	m := render(e)
	body, err := json.Marshal(map[string]any{
		"text":    m.slackText(),
		"content": m.headline,
		"embeds": []map[string]any{{
			"title":       m.title,
			"description": m.summary,
			"color":       m.color,
			"fields":      m.fields,
			"footer":      map[string]string{"text": m.footer},
			"timestamp":   e.Time.UTC().Format(time.RFC3339),
		}},
		"entry": e,
	})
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

const (
	colorRed   = 0xE74C3C // a variant was pulled
	colorAmber = 0xF39C12 // dry run, or the pull failed: a human should look
)

// field is one name/value cell of a Discord embed.
type field struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Inline bool   `json:"inline"`
}

// message is the chat-friendly rendering of an Entry.
type message struct {
	headline string // one line, shown as the notification preview
	title    string // embed title
	summary  string // embed description
	fields   []field
	footer   string
	color    int
}

// slackText is the whole message as plain lines (Slack has no embeds here).
func (m message) slackText() string {
	lines := []string{m.headline, "", m.summary, ""}
	for _, f := range m.fields {
		lines = append(lines, fmt.Sprintf("%s: %s", f.Name, f.Value))
	}
	lines = append(lines, "", m.footer)
	return strings.Join(lines, "\n")
}

// render turns a breach Entry into an incident-style notice: what happened,
// the evidence, why Tripwire acted, what it did, and what to do next. It is
// pure so it can be unit tested without HTTP. The case comes from Pulled,
// Mode and Error.
func render(e Entry) message {
	v, control := e.Variant, e.Control
	if control == "" {
		control = "control"
	}
	label := guardrailLabel(e.Guardrail)
	summary := fmt.Sprintf("Tripwire found `%s` measurably worse than `%s` on the %s guardrail.", v, control, label)

	m := message{
		color:  colorAmber,
		footer: fmt.Sprintf("Tripwire · %s mode", modeLabel(e.Mode)),
	}
	var decision, actions string
	switch {
	case e.Pulled:
		m.color = colorRed
		m.headline = fmt.Sprintf("Tripwire withdrew variant `%s` from %s", v, e.Flag)
		m.title = fmt.Sprintf("Variant withdrawn: %s / %s", e.Flag, v)
		m.summary = fmt.Sprintf("Tripwire withdrew `%s` from traffic because it was measurably worse than `%s` on the %s guardrail.", v, control, label)
		decision = fmt.Sprintf("Withdrawn: allocation %.0f%% → 0%%", e.PreviousAllocation)
		actions = "✓ Allocation set to 0%\n✓ Feature tagged `tripwire:compromised`\n✓ Audit log written"
		if strings.HasPrefix(e.Error, "tag failed") {
			actions = "✓ Allocation set to 0%\n✗ Tagging failed: " + e.Error + "\n✓ Audit log written"
		}
	case e.Mode != "enforce":
		m.headline = fmt.Sprintf("Tripwire flagged variant `%s` of %s (dry run)", v, e.Flag)
		m.title = fmt.Sprintf("Variant flagged (dry run): %s / %s", e.Flag, v)
		m.summary = summary
		decision = "Not applied: dry run. Tripwire would withdraw this variant in enforce mode."
		actions = "None. Dry run: the flag was not changed."
	default:
		m.headline = fmt.Sprintf("Tripwire could not withdraw variant `%s` of %s", v, e.Flag)
		m.title = fmt.Sprintf("Withdrawal failed: %s / %s", e.Flag, v)
		m.summary = summary
		decision = "Not applied: the Flagsmith update failed. Tripwire retries on the next check."
		actions = "None. Error: " + e.Error
	}

	why := fmt.Sprintf("%s probability that the difference is real, against a %s threshold, on %d consecutive checks",
		pct(e.Probability), pct(e.Threshold), e.Streak)
	if e.IntervalSeconds > 0 && e.WindowSeconds > 0 {
		why += fmt.Sprintf(" (%s apart, each over the last %s)", seconds(e.IntervalSeconds), seconds(e.WindowSeconds))
	}
	why += "."

	m.fields = []field{
		{"Decision", decision, false},
		{"Evidence (" + label + ")", evidenceTable(control, v, e), false},
		{"Why", why, false},
		{"Actions taken", actions, false},
	}
	if e.Pulled {
		m.fields = append(m.fields, field{"Next steps", fmt.Sprintf(
			"1. Find and fix the cause.\n2. Restore with `tripwire restore %s %s %.0f`.\n3. The experiment's data is now tainted: review it before clearing the `tripwire:compromised` tag.",
			e.Flag, v, e.PreviousAllocation), false})
	}
	return m
}

// evidenceTable is a monospaced control-vs-variant table for a code block.
func evidenceTable(control, variant string, e Entry) string {
	w := len(control)
	if len(variant) > w {
		w = len(variant)
	}
	row := func(name string, bad, total, rate float64) string {
		return fmt.Sprintf("%-*s %9.0f %7.0f %7s", w, name, total, bad, pct(rate))
	}
	head := fmt.Sprintf("%-*s %9s %7s %7s", w, "", "Requests", "Errors", "Rate")
	return "```\n" + head + "\n" +
		row(control, e.ControlErrors, e.ControlTotal, e.ControlRate) + "\n" +
		row(variant, e.VariantErrors, e.VariantTotal, e.VariantRate) + "\n```"
}

func modeLabel(mode string) string {
	if mode == "enforce" {
		return "enforce"
	}
	return "dry run"
}

// seconds renders 15 -> "15 s", 60 -> "1 minute", 120 -> "2 minutes".
func seconds(n int) string {
	switch {
	case n%60 != 0:
		return fmt.Sprintf("%d s", n)
	case n == 60:
		return "1 minute"
	}
	return fmt.Sprintf("%d minutes", n/60)
}

func pct(rate float64) string { return fmt.Sprintf("%.1f%%", rate*100) }

// guardrailLabel names a guardrail in plain words; unknown names pass through.
func guardrailLabel(name string) string {
	switch name {
	case "error_rate":
		return "error-rate"
	case "slow_requests":
		return "slow-request (over 500 ms)"
	}
	return name
}

func (n *Notifier) Close() error { return n.f.Close() }
