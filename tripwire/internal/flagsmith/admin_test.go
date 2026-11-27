package flagsmith

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeFlagsmith mimics just enough of the Admin API. If ignorePut is set, PUTs
// are accepted but change nothing (the PATCH-style silent failure).
type fakeFlagsmith struct {
	mu         sync.Mutex
	alloc      float64
	ignorePut  bool
	featTags   []int
	tags       map[string]int
	lastPut    map[string]interface{}
	lastPatch  map[string]interface{}
	createdTag bool

	// experiment mode: the rollout holds the live allocation
	hasExp        bool
	expStatus     string // default "running"
	ignoreRollout bool
	lastRollout   map[string]interface{}
	fsPuts        int
}

func (f *fakeFlagsmith) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	write := func(w http.ResponseWriter, v interface{}) { _ = json.NewEncoder(w).Encode(v) }
	mux.HandleFunc("/api/v1/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Header.Get("Authorization") != "Token tok" {
			http.Error(w, "unauth", 401)
			return
		}
		p := strings.TrimPrefix(r.URL.Path, "/api/v1")
		switch {
		case p == "/environments/ek/":
			write(w, map[string]int{"id": 7, "project": 3})
		case p == "/projects/3/features/" && r.Method == "GET":
			write(w, map[string]interface{}{"results": []map[string]interface{}{
				{"id": 99, "name": "checkout_redesign_v2"}, // substring decoy
				{"id": 11, "name": "checkout_redesign", "tags": f.featTags,
					"multivariate_options": []map[string]interface{}{{"id": 5, "string_value": "redesign"}}},
			}})
		case p == "/environments/ek/experiments/" && r.Method == "GET":
			res := []map[string]interface{}{}
			if f.hasExp {
				st := f.expStatus
				if st == "" {
					st = "running"
				}
				res = append(res,
					map[string]interface{}{"id": 8, "status": "completed", "feature": map[string]int{"id": 11}},
					map[string]interface{}{"id": 9, "status": st, "feature": map[string]int{"id": 11}},
					map[string]interface{}{"id": 10, "status": "running", "feature": map[string]int{"id": 99}})
			}
			write(w, map[string]interface{}{"results": res})
		case p == "/environments/ek/experiments/9/" && r.Method == "GET":
			write(w, map[string]interface{}{"id": 9, "experiment_rollout": map[string]interface{}{
				"enabled": true, "rollout_percentage": 100.0,
				"feature_state_value": map[string]string{"type": "string", "value": "control"},
				"multivariate_feature_state_values": []map[string]interface{}{
					{"multivariate_feature_option": 5, "percentage_allocation": f.alloc}},
				"audience": map[string]interface{}{"match": "any", "segments": []int{}}}})
		case p == "/environments/ek/experiments/9/rollout/" && r.Method == "PATCH":
			var body map[string]interface{}
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.lastRollout = body
			if _, ok := body["audience"]; ok {
				http.Error(w, `{"audience":{"segment_ids":["required"]}}`, 400)
				return
			}
			if !f.ignoreRollout {
				mv := body["multivariate_feature_state_values"].([]interface{})[0].(map[string]interface{})
				f.alloc = mv["percentage_allocation"].(float64)
			}
			write(w, map[string]string{})
		case p == "/environments/ek/featurestates/" && r.Method == "GET":
			write(w, map[string]interface{}{"results": []map[string]interface{}{
				{"id": 1000, "feature_segment": 4, "identity": nil, "multivariate_feature_state_values": []interface{}{}}, // segment override decoy
				{"id": 21, "enabled": true, "feature_state_value": "control", "identity": nil, "feature_segment": nil,
					"multivariate_feature_state_values": []map[string]interface{}{
						{"id": 31, "multivariate_feature_option": 5, "percentage_allocation": f.alloc}}},
			}})
		case p == "/environments/ek/featurestates/21/" && r.Method == "PUT":
			var body map[string]interface{}
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.lastPut = body
			f.fsPuts++
			if !f.ignorePut {
				mv := body["multivariate_feature_state_values"].([]interface{})[0].(map[string]interface{})
				f.alloc = mv["percentage_allocation"].(float64)
			}
			write(w, map[string]string{})
		case p == "/projects/3/tags/" && r.Method == "GET":
			res := []map[string]interface{}{{"id": 1, "label": "other"}}
			for l, id := range f.tags {
				res = append(res, map[string]interface{}{"id": id, "label": l})
			}
			write(w, map[string]interface{}{"results": res})
		case p == "/projects/3/tags/" && r.Method == "POST":
			f.createdTag = true
			w.WriteHeader(201)
			write(w, map[string]int{"id": 42})
		case p == "/projects/3/features/11/" && r.Method == "PATCH":
			_ = json.NewDecoder(r.Body).Decode(&f.lastPatch)
			write(w, map[string]string{})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	})
	return mux
}

func newFake(t *testing.T, f *fakeFlagsmith) *Admin {
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)
	return NewAdmin(srv.URL+"/api/v1", "tok", "ek", srv.Client())
}

func TestVariants(t *testing.T) {
	f := &fakeFlagsmith{alloc: 50}
	vs, err := newFake(t, f).Variants(context.Background(), "checkout_redesign")
	if err != nil || len(vs) != 1 {
		t.Fatalf("vs=%v err=%v", vs, err)
	}
	if vs[0] != (Variant{Name: "redesign", OptionID: 5, ValueID: 31, Allocation: 50}) {
		t.Fatalf("got %+v", vs[0])
	}
}

func TestPullVariant(t *testing.T) {
	f := &fakeFlagsmith{alloc: 50}
	prev, err := newFake(t, f).PullVariant(context.Background(), "checkout_redesign", "redesign")
	if err != nil || prev != 50 {
		t.Fatalf("prev=%v err=%v", prev, err)
	}
	mv := f.lastPut["multivariate_feature_state_values"].([]interface{})[0].(map[string]interface{})
	if mv["id"].(float64) != 31 || mv["percentage_allocation"].(float64) != 0 || mv["multivariate_feature_option"].(float64) != 5 {
		t.Fatalf("PUT body missing mv id or pct 0: %v", f.lastPut)
	}
	if f.lastPut["feature"].(float64) != 11 || f.lastPut["environment"].(float64) != 7 {
		t.Fatalf("bad ids in body: %v", f.lastPut)
	}
}

func TestPullVariantStillNonZero(t *testing.T) {
	f := &fakeFlagsmith{alloc: 50, ignorePut: true}
	_, err := newFake(t, f).PullVariant(context.Background(), "checkout_redesign", "redesign")
	if err == nil || !strings.Contains(err.Error(), "still") {
		t.Fatalf("want 'still non-zero' error, got %v", err)
	}
}

func TestUnknownVariant(t *testing.T) {
	f := &fakeFlagsmith{alloc: 50}
	if _, err := newFake(t, f).PullVariant(context.Background(), "checkout_redesign", "nope"); err == nil {
		t.Fatal("want error")
	}
}

func TestTagFeatureMergesAndCreates(t *testing.T) {
	f := &fakeFlagsmith{featTags: []int{1, 2}, tags: map[string]int{}}
	if err := newFake(t, f).TagFeature(context.Background(), "checkout_redesign", "tripwire:compromised"); err != nil {
		t.Fatal(err)
	}
	if !f.createdTag {
		t.Error("tag should have been created")
	}
	if got := fmt.Sprint(f.lastPatch["tags"]); got != "[1 2 42]" {
		t.Fatalf("tags = %s, want [1 2 42]", got)
	}
}

func TestTagFeatureExistingTagIdempotent(t *testing.T) {
	f := &fakeFlagsmith{featTags: []int{1, 8}, tags: map[string]int{"tripwire:compromised": 8}}
	if err := newFake(t, f).TagFeature(context.Background(), "checkout_redesign", "tripwire:compromised"); err != nil {
		t.Fatal(err)
	}
	if f.lastPatch != nil || f.createdTag {
		t.Fatal("already tagged: expected no writes")
	}
}

func TestExperimentRolloutUsedWhenRunning(t *testing.T) {
	for _, status := range []string{"running", "paused"} {
		f := &fakeFlagsmith{alloc: 50, hasExp: true, expStatus: status}
		a := newFake(t, f)
		vs, err := a.Variants(context.Background(), "checkout_redesign")
		if err != nil || len(vs) != 1 || vs[0].Name != "redesign" || vs[0].Allocation != 50 || vs[0].OptionID != 5 {
			t.Fatalf("%s: vs=%+v err=%v", status, vs, err)
		}
		prev, err := a.PullVariant(context.Background(), "checkout_redesign", "redesign")
		if err != nil || prev != 50 {
			t.Fatalf("%s: prev=%v err=%v", status, prev, err)
		}
		mv := f.lastRollout["multivariate_feature_state_values"].([]interface{})[0].(map[string]interface{})
		if mv["multivariate_feature_option"].(float64) != 5 || mv["percentage_allocation"].(float64) != 0 {
			t.Fatalf("rollout body wrong: %v", f.lastRollout)
		}
		if f.lastRollout["enabled"] != true || f.lastRollout["rollout_percentage"].(float64) != 100 ||
			f.lastRollout["feature_state_value"].(map[string]interface{})["value"] != "control" {
			t.Fatalf("rollout body must carry the other fields unchanged: %v", f.lastRollout)
		}
		if f.fsPuts != 0 {
			t.Fatal("must not PUT the feature state while an experiment owns the allocation")
		}
		// Variants now reports 0, which is how the loop knows to skip it.
		if vs, _ := a.Variants(context.Background(), "checkout_redesign"); vs[0].Allocation != 0 {
			t.Fatalf("variants after pull: %+v", vs)
		}
		// Restore goes through the same path.
		if err := a.SetAllocation(context.Background(), "checkout_redesign", "redesign", 50); err != nil || f.alloc != 50 {
			t.Fatalf("restore: err=%v alloc=%v", err, f.alloc)
		}
	}
}

func TestExperimentRolloutStillNonZero(t *testing.T) {
	f := &fakeFlagsmith{alloc: 50, hasExp: true, ignoreRollout: true}
	_, err := newFake(t, f).PullVariant(context.Background(), "checkout_redesign", "redesign")
	if err == nil || !strings.Contains(err.Error(), "still") {
		t.Fatalf("want 'still non-zero' error, got %v", err)
	}
}
