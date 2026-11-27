package main

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"time"

	"tripwire/internal/config"
	"tripwire/internal/decide"
	"tripwire/internal/flagsmith"
	"tripwire/internal/notify"
	"tripwire/internal/source"
)

const compromisedTag = "tripwire:compromised"

// decideStates holds the decision state of one experiment, keyed by
// "variant/guardrail". Kept on the loop struct (no globals).
type decideStates map[string]decide.State

// adminAPI is the slice of flagsmith.Admin the loop uses (an interface so tests can fake it).
type adminAPI interface {
	Variants(ctx context.Context, flag string) ([]flagsmith.Variant, error)
	PullVariant(ctx context.Context, flag, variant string) (float64, error)
	TagFeature(ctx context.Context, flag, tag string) error
}

type loop struct {
	cfg        *config.Config
	admin      adminAPI
	src        source.Source
	notifier   *notify.Notifier
	killSwitch func(context.Context) (bool, error)
	rng        *rand.Rand
	states     map[string]decideStates // by experiment flag name
	now        func() time.Time
}

// tick runs one full check over every configured experiment.
func (l *loop) tick(ctx context.Context) {
	// 1. Tripwire's own on/off switch is a Flagsmith flag. If we cannot read
	// it we do nothing: never act on information we could not confirm.
	on, err := l.killSwitch(ctx)
	if err != nil {
		slog.Warn("cannot evaluate kill switch, skipping tick (fail safe)", "flag", l.cfg.Flagsmith.KillSwitchFlag, "error", err)
		return
	}
	if !on {
		slog.Info("kill switch off, skipping", "flag", l.cfg.Flagsmith.KillSwitchFlag)
		return
	}
	for _, e := range l.cfg.Experiments {
		l.checkExperiment(ctx, e)
	}
}

func (l *loop) checkExperiment(ctx context.Context, e config.Experiment) {
	variants, err := l.admin.Variants(ctx, e.Flag)
	if err != nil {
		slog.Error("cannot read variants", "flag", e.Flag, "error", err)
		return
	}
	if l.states[e.Flag] == nil {
		l.states[e.Flag] = decideStates{}
	}
	st := l.states[e.Flag]

	for _, g := range e.Guardrails {
		control, err := l.src.Query(ctx, g, e.Control, e.Window)
		if err != nil {
			slog.Error("guardrail query failed", "flag", e.Flag, "guardrail", g.Name, "variant", e.Control, "error", err)
			continue
		}
		for _, v := range variants {
			if v.Name == e.Control {
				continue
			}
			// A variant already at 0% is not serving anyone: nothing to protect.
			if v.Allocation == 0 {
				slog.Info("variant at 0%, skipping", "flag", e.Flag, "variant", v.Name)
				delete(st, v.Name+"/"+g.Name)
				continue
			}
			counts, err := l.src.Query(ctx, g, v.Name, e.Window)
			if err != nil {
				slog.Error("guardrail query failed", "flag", e.Flag, "guardrail", g.Name, "variant", v.Name, "error", err)
				continue
			}
			l.evaluate(ctx, e, g, v, control, counts, st)
		}
	}
}

func (l *loop) evaluate(ctx context.Context, e config.Experiment, g config.Guardrail, v flagsmith.Variant,
	control, counts decide.Counts, st decideStates) {
	key := v.Name + "/" + g.Name
	now := l.now()
	d, next := decide.Evaluate(e.Params(), control, counts, st[key], now, l.rng)
	st[key] = next

	entry := notify.Entry{
		Time: now.UTC(), Experiment: e.Flag, Flag: e.Flag, Variant: v.Name, Guardrail: g.Name,
		Mode: e.Mode, Action: string(d.Action), Reason: d.Reason,
		Probability: d.Probability, Threshold: e.Threshold, Streak: d.Streak,
		ControlErrors: d.Control.Errors, ControlTotal: d.Control.Total,
		VariantErrors: d.Variant.Errors, VariantTotal: d.Variant.Total,
		ControlRate: d.ControlRate, VariantRate: d.VariantRate,
	}
	// The demo log line: watch probability climb after "Inject errors".
	slog.Info("check", "flag", e.Flag, "variant", v.Name, "guardrail", g.Name, "action", d.Action,
		"p_worse", fmt.Sprintf("%.3f", d.Probability),
		"control_rate", fmt.Sprintf("%.3f", d.ControlRate), "variant_rate", fmt.Sprintf("%.3f", d.VariantRate),
		"control_n", d.Control.Total, "variant_n", d.Variant.Total, "streak", d.Streak, "mode", e.Mode)

	if d.Action != decide.ActionBreach {
		l.audit(entry)
		return
	}

	if e.Mode != "enforce" {
		entry.Message = fmt.Sprintf("DRY RUN: would pull variant %q of %q to 0%% (%s)", v.Name, e.Flag, d.Reason)
		slog.Warn(entry.Message)
		l.audit(entry)
		l.webhook(ctx, entry)
		return
	}

	prev, err := l.admin.PullVariant(ctx, e.Flag, v.Name)
	if err == nil {
		// Tag failure must not hide the fact that the pull succeeded.
		if terr := l.admin.TagFeature(ctx, e.Flag, compromisedTag); terr != nil {
			slog.Error("variant pulled but tagging failed", "flag", e.Flag, "error", terr)
			entry.Error = "tag failed: " + terr.Error()
		}
		entry.Pulled = true
		entry.Message = fmt.Sprintf("PULLED variant %q of %q from %.0f%% to 0%% (%s); tagged %s",
			v.Name, e.Flag, prev, d.Reason, compromisedTag)
		slog.Warn(entry.Message)
		// Cooldown applies to the whole experiment, not just this variant.
		until := now.Add(e.Cooldown)
		for k, s := range st {
			s.CooldownUntil = until
			st[k] = s
		}
	} else {
		entry.Error = err.Error()
		entry.Message = fmt.Sprintf("FAILED to pull variant %q of %q: %v", v.Name, e.Flag, err)
		slog.Error(entry.Message)
		// Retry on the next tick instead of sitting out a cooldown for an
		// action that never happened.
		next.Streak = e.ConsecutiveChecks - 1
		next.CooldownUntil = time.Time{}
		st[key] = next
	}
	l.audit(entry)
	l.webhook(ctx, entry)
}

func (l *loop) audit(e notify.Entry) {
	if err := l.notifier.Audit(e); err != nil {
		slog.Error("audit log write failed", "error", err)
	}
}

func (l *loop) webhook(ctx context.Context, e notify.Entry) {
	if err := l.notifier.Webhook(ctx, e); err != nil {
		slog.Error("webhook failed", "error", err)
	}
}
