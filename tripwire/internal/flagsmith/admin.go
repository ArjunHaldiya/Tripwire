// Package flagsmith is a tiny client for the parts of the Flagsmith Admin API
// that Tripwire needs: read a multivariate flag's variant allocations, change
// one, and tag a feature. Plain net/http, no SDK.
//
// The recipes here were verified against Flagsmith 2.295.2 (see NOTES.md).
// The non-obvious ones:
//   - "control" is the flag's base value, not a multivariate option. Only the
//     other variants are options, and control absorbs the leftover percentage.
//   - To change an allocation you must PUT the whole feature state including
//     the id of the existing multivariate value. PATCH returns 200 and does
//     nothing; omitting the id gives a confusing "already exists" 400.
//   - PATCHing a feature's tags REPLACES the list, so we merge first.
//   - Once an experiment is running (or paused) on the flag, the live split is
//     held by the experiment's rollout, NOT by the environment feature state:
//     a PUT to the feature state reads back fine but changes nothing users are
//     served. So when the flag has an experiment we PATCH
//     /experiments/{id}/rollout/ instead, and fall back to the feature-state
//     PUT only when there is no experiment.
package flagsmith

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Variant is one non-control option of a multivariate flag.
type Variant struct {
	Name       string  // the option's string value, e.g. "redesign"
	OptionID   int     // multivariate option id (project level)
	ValueID    int     // multivariate feature state value id (environment level)
	Allocation float64 // current percentage_allocation in this environment
}

// Admin talks to the Admin API for a single environment.
type Admin struct {
	base   string // e.g. http://flagsmith:8000/api/v1 (no trailing slash)
	token  string
	envKey string
	hc     *http.Client
}

// NewAdmin builds a client. hc must have a timeout; nil gets a 10s default.
func NewAdmin(apiURL, adminToken, envKey string, hc *http.Client) *Admin {
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	return &Admin{base: strings.TrimRight(apiURL, "/"), token: adminToken, envKey: envKey, hc: hc}
}

// ids are resolved on every operation so we never act on stale data.
type ids struct {
	project, env, feature, featureState int
	options                             []option
	fsRaw                               featureState
	featureTags                         []int
	exp                                 *experiment // running/paused experiment on this flag, if any
}

// experiment is the part of an experiment we need: its id and rollout, which
// holds the allocation actually served while the experiment is live.
type experiment struct {
	ID      int     `json:"id"`
	Rollout rollout `json:"experiment_rollout"`
}

type rollout struct {
	Enabled           bool            `json:"enabled"`
	RolloutPercentage float64         `json:"rollout_percentage"`
	FeatureStateValue json.RawMessage `json:"feature_state_value"`
	MV                []rolloutMV     `json:"multivariate_feature_state_values"`
}

type rolloutMV struct {
	Option     int     `json:"multivariate_feature_option"`
	Percentage float64 `json:"percentage_allocation"`
}

type option struct {
	ID          int    `json:"id"`
	StringValue string `json:"string_value"`
}

type mvValue struct {
	ID         int     `json:"id"`
	Option     int     `json:"multivariate_feature_option"`
	Percentage float64 `json:"percentage_allocation"`
}

type featureState struct {
	ID           int         `json:"id"`
	Enabled      bool        `json:"enabled"`
	Value        interface{} `json:"feature_state_value"`
	MV           []mvValue   `json:"multivariate_feature_state_values"`
	Identity     *int        `json:"identity"`
	FeatureSegID *int        `json:"feature_segment"`
}

// do sends a JSON request and decodes a JSON response into out (if non-nil).
func (a *Admin) do(ctx context.Context, method, path string, body, out interface{}) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("marshal %s %s: %w", method, path, err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.base+path, rd)
	if err != nil {
		return fmt.Errorf("build %s %s: %w", method, path, err)
	}
	req.Header.Set("Authorization", "Token "+a.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.hc.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("%s %s: status %d: %s", method, path, resp.StatusCode, truncate(string(data), 300))
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("decode %s %s: %w", method, path, err)
		}
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

// resolve fetches env -> feature (by exact name) -> environment-level feature state.
func (a *Admin) resolve(ctx context.Context, flag string) (*ids, error) {
	var env struct {
		ID      int `json:"id"`
		Project int `json:"project"`
	}
	if err := a.do(ctx, http.MethodGet, "/environments/"+a.envKey+"/", nil, &env); err != nil {
		return nil, fmt.Errorf("resolve environment: %w", err)
	}

	// ?search= is a substring match, so filter for the exact name ourselves.
	var feats struct {
		Results []struct {
			ID               int      `json:"id"`
			Name             string   `json:"name"`
			Tags             []int    `json:"tags"`
			MultivariateOpts []option `json:"multivariate_options"`
		} `json:"results"`
	}
	q := fmt.Sprintf("/projects/%d/features/?search=%s&page_size=100", env.Project, url.QueryEscape(flag))
	if err := a.do(ctx, http.MethodGet, q, nil, &feats); err != nil {
		return nil, fmt.Errorf("resolve feature %q: %w", flag, err)
	}
	r := &ids{project: env.Project, env: env.ID}
	found := false
	for _, f := range feats.Results {
		if f.Name == flag {
			r.feature, r.options, r.featureTags, found = f.ID, f.MultivariateOpts, f.Tags, true
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("feature %q not found in project %d", flag, env.Project)
	}

	// A running or paused experiment owns the live allocation (see header).
	exp, err := a.findExperiment(ctx, r.feature)
	if err != nil {
		return nil, err
	}
	if exp != nil {
		r.exp = exp
		return r, nil
	}

	// The list may also contain segment/identity overrides; we want the
	// plain environment-level state only.
	var states struct {
		Results []featureState `json:"results"`
	}
	path := fmt.Sprintf("/environments/%s/featurestates/?feature=%d", a.envKey, r.feature)
	if err := a.do(ctx, http.MethodGet, path, nil, &states); err != nil {
		return nil, fmt.Errorf("resolve feature state: %w", err)
	}
	for _, s := range states.Results {
		if s.Identity == nil && s.FeatureSegID == nil {
			r.featureState, r.fsRaw = s.ID, s
			return r, nil
		}
	}
	return nil, fmt.Errorf("no environment-level feature state for %q", flag)
}

// findExperiment returns the running or paused experiment for the feature
// (with its rollout), or nil if there is none.
func (a *Admin) findExperiment(ctx context.Context, featureID int) (*experiment, error) {
	var list struct {
		Results []struct {
			ID      int    `json:"id"`
			Status  string `json:"status"`
			Feature struct {
				ID int `json:"id"`
			} `json:"feature"`
		} `json:"results"`
	}
	base := "/environments/" + a.envKey + "/experiments/"
	if err := a.do(ctx, http.MethodGet, base+"?page_size=100", nil, &list); err != nil {
		return nil, fmt.Errorf("list experiments: %w", err)
	}
	for _, e := range list.Results {
		if e.Feature.ID == featureID && (e.Status == "running" || e.Status == "paused") {
			var exp experiment
			if err := a.do(ctx, http.MethodGet, fmt.Sprintf("%s%d/", base, e.ID), nil, &exp); err != nil {
				return nil, fmt.Errorf("read experiment %d: %w", e.ID, err)
			}
			return &exp, nil
		}
	}
	return nil, nil
}

func variantsFrom(r *ids) []Variant {
	names := map[int]string{}
	for _, o := range r.options {
		names[o.ID] = o.StringValue
	}
	if r.exp != nil { // allocation lives in the experiment rollout; there is no mv value id
		out := make([]Variant, 0, len(r.exp.Rollout.MV))
		for _, v := range r.exp.Rollout.MV {
			out = append(out, Variant{Name: names[v.Option], OptionID: v.Option, Allocation: v.Percentage})
		}
		return out
	}
	out := make([]Variant, 0, len(r.fsRaw.MV))
	for _, v := range r.fsRaw.MV {
		out = append(out, Variant{Name: names[v.Option], OptionID: v.Option, ValueID: v.ID, Allocation: v.Percentage})
	}
	return out
}

// Variants lists the non-control variants of flag with their current allocation.
func (a *Admin) Variants(ctx context.Context, flag string) ([]Variant, error) {
	r, err := a.resolve(ctx, flag)
	if err != nil {
		return nil, err
	}
	return variantsFrom(r), nil
}

// SetAllocation sets the percentage allocation of one variant and re-reads the
// flag to confirm Flagsmith really applied it (PATCH-style silent no-ops are a
// known trap, so we never trust the HTTP status alone).
func (a *Admin) SetAllocation(ctx context.Context, flag, variant string, pct float64) error {
	_, err := a.setAllocation(ctx, flag, variant, pct)
	return err
}

func (a *Admin) setAllocation(ctx context.Context, flag, variant string, pct float64) (prev float64, err error) {
	r, err := a.resolve(ctx, flag)
	if err != nil {
		return 0, err
	}
	var target *Variant
	vs := variantsFrom(r)
	for i := range vs {
		if vs[i].Name == variant {
			target = &vs[i]
		}
	}
	if target == nil {
		return 0, fmt.Errorf("variant %q not found on flag %q", variant, flag)
	}
	prev = target.Allocation

	if r.exp != nil {
		// PATCH the rollout with its full body, changing only the target
		// option. (The GET also returns an "audience" object; the PATCH rejects
		// the shape GET returns and we have no segments to preserve, so omit it.)
		mv := make([]rolloutMV, 0, len(r.exp.Rollout.MV))
		for _, v := range r.exp.Rollout.MV {
			if v.Option == target.OptionID {
				v.Percentage = pct
			}
			mv = append(mv, v)
		}
		body := map[string]interface{}{
			"enabled":                           r.exp.Rollout.Enabled,
			"rollout_percentage":                r.exp.Rollout.RolloutPercentage,
			"feature_state_value":               r.exp.Rollout.FeatureStateValue,
			"multivariate_feature_state_values": mv,
		}
		path := fmt.Sprintf("/environments/%s/experiments/%d/rollout/", a.envKey, r.exp.ID)
		if err := a.do(ctx, http.MethodPatch, path, body, nil); err != nil {
			return prev, fmt.Errorf("set rollout allocation: %w", err)
		}
		return prev, a.confirm(ctx, flag, variant, pct)
	}

	// No experiment: send every mv value back, changing only the target. The ids are mandatory.
	mv := make([]mvValue, 0, len(r.fsRaw.MV))
	for _, v := range r.fsRaw.MV {
		if v.ID == target.ValueID {
			v.Percentage = pct
		}
		mv = append(mv, v)
	}
	body := map[string]interface{}{
		"feature":                           r.feature,
		"environment":                       r.env,
		"enabled":                           r.fsRaw.Enabled,
		"feature_state_value":               r.fsRaw.Value,
		"multivariate_feature_state_values": mv,
	}
	path := fmt.Sprintf("/environments/%s/featurestates/%d/", a.envKey, r.featureState)
	if err := a.do(ctx, http.MethodPut, path, body, nil); err != nil {
		return prev, fmt.Errorf("set allocation: %w", err)
	}

	return prev, a.confirm(ctx, flag, variant, pct)
}

// confirm re-reads the flag (rollout if an experiment owns it, else feature
// state) and checks the variant really has the wanted allocation.
func (a *Admin) confirm(ctx context.Context, flag, variant string, pct float64) error {
	r, err := a.resolve(ctx, flag)
	if err != nil {
		return fmt.Errorf("confirm allocation: %w", err)
	}
	for _, v := range variantsFrom(r) {
		if v.Name == variant {
			if v.Allocation != pct {
				return fmt.Errorf("allocation of %q still %.1f after update (wanted %.1f)", variant, v.Allocation, pct)
			}
			return nil
		}
	}
	return fmt.Errorf("variant %q vanished after update", variant)
}

// PullVariant sets the variant's allocation to 0% (control absorbs it) and
// returns the allocation it had before, so the caller can log or restore it.
func (a *Admin) PullVariant(ctx context.Context, flag, variant string) (prev float64, err error) {
	return a.setAllocation(ctx, flag, variant, 0)
}

// TagFeature adds tag (created in the project if missing) to the feature,
// keeping its existing tags.
func (a *Admin) TagFeature(ctx context.Context, flag, tag string) error {
	r, err := a.resolve(ctx, flag)
	if err != nil {
		return err
	}
	var tags struct {
		Results []struct {
			ID    int    `json:"id"`
			Label string `json:"label"`
		} `json:"results"`
	}
	tagsPath := fmt.Sprintf("/projects/%d/tags/", r.project)
	if err := a.do(ctx, http.MethodGet, tagsPath, nil, &tags); err != nil {
		return fmt.Errorf("list tags: %w", err)
	}
	tagID := 0
	for _, t := range tags.Results {
		if t.Label == tag {
			tagID = t.ID
		}
	}
	if tagID == 0 {
		var created struct {
			ID int `json:"id"`
		}
		body := map[string]interface{}{"label": tag, "color": "#EF4444", "project": r.project}
		if err := a.do(ctx, http.MethodPost, tagsPath, body, &created); err != nil {
			return fmt.Errorf("create tag %q: %w", tag, err)
		}
		tagID = created.ID
	}
	for _, id := range r.featureTags {
		if id == tagID {
			return nil // already tagged
		}
	}
	merged := append(append([]int{}, r.featureTags...), tagID)
	path := fmt.Sprintf("/projects/%d/features/%d/", r.project, r.feature)
	if err := a.do(ctx, http.MethodPatch, path, map[string]interface{}{"tags": merged}, nil); err != nil {
		return fmt.Errorf("tag feature: %w", err)
	}
	return nil
}
