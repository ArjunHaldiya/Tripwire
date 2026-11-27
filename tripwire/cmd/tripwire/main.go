// Command tripwire watches guardrail metrics per flag variant and pulls a
// variant that is hurting users, through the same Flagsmith flag that serves it.
//
//	tripwire [-config tripwire.yaml]                       run the watch loop
//	tripwire [-config tripwire.yaml] restore FLAG VARIANT PCT   manually undo a pull
//	tripwire simulate [-sweep] [-json] ...                 offline backtest of the decision rule
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	fsdk "github.com/Flagsmith/flagsmith-go-client/v5"

	"tripwire/internal/config"
	"tripwire/internal/flagsmith"
	"tripwire/internal/notify"
	"tripwire/internal/source"
)

func main() {
	cfgPath := flag.String("config", "/app/tripwire.yaml", "path to tripwire.yaml")
	flag.Parse()
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})))

	// `tripwire simulate` is an offline backtest: it needs no config or secrets.
	if args := flag.Args(); len(args) > 0 && args[0] == "simulate" {
		if err := runSimulate(args[1:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "simulate:", err)
			os.Exit(1)
		}
		return
	}
	if err := run(*cfgPath, flag.Args()); err != nil {
		slog.Error("tripwire exiting", "error", err)
		os.Exit(1)
	}
}

func run(cfgPath string, args []string) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	// Secrets come from the environment, never from the YAML file. Fail fast
	// with a clear message; compose restarts the container until .env is ready.
	token, err := mustEnv(cfg.Flagsmith.AdminTokenEnv)
	if err != nil {
		return err
	}
	envKey, err := mustEnv(cfg.Flagsmith.EnvironmentKeyEnv)
	if err != nil {
		return err
	}
	admin := flagsmith.NewAdmin(cfg.Flagsmith.APIURL, token, envKey, &http.Client{Timeout: 10 * time.Second})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if len(args) > 0 {
		if args[0] != "restore" || len(args) != 4 {
			return fmt.Errorf("usage: tripwire [-config path] [restore FLAG VARIANT PCT]")
		}
		return restore(ctx, admin, args[1], args[2], args[3])
	}

	// A webhook URL is effectively a secret, so it can come from the environment
	// (TRIPWIRE_WEBHOOK_URL, set in the git-ignored .env) instead of the YAML.
	if v := os.Getenv("TRIPWIRE_WEBHOOK_URL"); v != "" {
		cfg.WebhookURL = v
	}
	notifier, err := notify.New(cfg.AuditLog, cfg.WebhookURL, &http.Client{Timeout: 5 * time.Second})
	if err != nil {
		return err
	}
	defer notifier.Close()

	l := &loop{
		cfg:        cfg,
		admin:      admin,
		src:        source.NewPrometheus(&http.Client{Timeout: 10 * time.Second}),
		notifier:   notifier,
		killSwitch: sdkKillSwitch(envKey, cfg.Flagsmith),
		rng:        rand.New(rand.NewPCG(uint64(time.Now().UnixNano()), 0x7121)),
		states:     map[string]decideStates{},
		now:        time.Now,
	}
	slog.Info("tripwire started", "interval", cfg.Interval, "experiments", len(cfg.Experiments),
		"kill_switch_flag", cfg.Flagsmith.KillSwitchFlag)

	l.tick(ctx) // first check immediately, then on every interval
	t := time.NewTicker(cfg.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			slog.Info("shutting down")
			return nil
		case <-t.C:
			l.tick(ctx)
		}
	}
}

func mustEnv(name string) (string, error) {
	if v := os.Getenv(name); v != "" {
		return v, nil
	}
	return "", fmt.Errorf("environment variable %s is not set (bootstrap.sh writes it to .env)", name)
}

// sdkKillSwitch returns a function that evaluates the boolean kill-switch flag
// with the official Flagsmith Go SDK (remote evaluation: every call asks the
// server, so flipping the flag in the dashboard takes effect on the next tick).
// Any error is returned to the caller, which fails safe (skips the tick).
func sdkKillSwitch(envKey string, fs config.Flagsmith) func(context.Context) (bool, error) {
	// The SDK appends "flags/" to the base URL, so it needs a trailing slash.
	client := fsdk.NewClient(envKey,
		fsdk.WithBaseURL(trimSlash(fs.APIURL)+"/"),
		fsdk.WithRemoteEvaluation(),
		fsdk.WithRequestTimeout(5*time.Second),
		fsdk.WithSlogLogger(slog.Default()),
	)
	return func(ctx context.Context) (bool, error) {
		flags, err := client.GetEnvironmentFlags(ctx)
		if err != nil {
			return false, err
		}
		return flags.IsFeatureEnabled(fs.KillSwitchFlag)
	}
}

func trimSlash(s string) string {
	for len(s) > 0 && s[len(s)-1] == '/' {
		s = s[:len(s)-1]
	}
	return s
}

// restore undoes a pull by hand: tripwire restore checkout_redesign redesign 50.
// The tripwire:compromised tag stays on purpose: the experiment's data is still
// tainted, and a human should clear the tag once they have looked at it.
func restore(ctx context.Context, admin *flagsmith.Admin, flagName, variant, pctStr string) error {
	pct, err := strconv.ParseFloat(pctStr, 64)
	if err != nil || pct < 0 || pct > 100 {
		return fmt.Errorf("PCT must be a number between 0 and 100, got %q", pctStr)
	}
	if err := admin.SetAllocation(ctx, flagName, variant, pct); err != nil {
		return err
	}
	slog.Info("restored variant", "flag", flagName, "variant", variant, "allocation", pct)
	return nil
}
