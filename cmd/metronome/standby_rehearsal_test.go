package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/store/pgtest"
)

type rolloutSample struct {
	key, target       string
	elapsed, latency  time.Duration
	code              int
	err               error
	events            []flow.Event
	postSignalOverlap bool
}

func rolloutWrite(base, key string) (sample rolloutSample) {
	start := time.Now()
	defer func() { sample.latency = time.Since(start) }()
	sample = rolloutSample{key: key}
	req, _ := http.NewRequest(http.MethodPost, base+"/v1/workstreams", strings.NewReader(fmt.Sprintf(`{"name":%q}`, key)))
	req.Header.Set(api.HeaderActor, "owner")
	req.Header.Set(api.HeaderRequestID, key)
	req.Header.Set("Content-Type", "application/json")
	// Fresh connections prevent the transport's automatic replay on stale pooled connections.
	transport := &http.Transport{DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client := http.Client{Timeout: 35 * time.Second, Transport: transport}
	resp, err := client.Do(req)
	sample.err = err
	if err != nil {
		return sample
	}
	defer resp.Body.Close()
	sample.code = resp.StatusCode
	sample.target = resp.Header.Get("X-Example-Replica")
	if resp.StatusCode/100 == 2 {
		var result flow.Result
		sample.err = json.NewDecoder(resp.Body).Decode(&result)
		sample.events = result.Events
	} else {
		_, _ = io.Copy(io.Discard, resp.Body)
	}
	return sample
}

// P starts at the candidate's observed 200 standby readiness. It becomes
// routable at P; SIGTERM is sent at M and the old endpoint remains eligible
// through M+S. P > M+S leaves a routing gap, while S >= drain risks stale traffic.
func rolloutReplica(elapsed, p, m, s time.Duration, preferOld bool) string {
	oldEligible, newEligible := elapsed < m+s, elapsed >= p
	if oldEligible && (preferOld || !newEligible) {
		return "old"
	}
	if newEligible {
		return "new"
	}
	return "none"
}

func rehearseHandoff(t *testing.T, a, b *postgresChild, p, s time.Duration, keyPrefix string, expectSuccess bool) []rolloutSample {
	t.Helper()
	const measurement = 2 * time.Second
	waitChildState(t, b, "standby")
	start := time.Now()
	t.Logf("%s +0: observed candidate 200 standby; P=%s M=%s S=%s; old removal at +%s", keyPrefix, p, measurement, s, measurement+s)
	router := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		elapsed := time.Since(start)
		name := rolloutReplica(elapsed, p, measurement, s, strings.HasSuffix(r.Header.Get(api.HeaderRequestID), "0"))
		w.Header().Set("X-Example-Replica", name)
		if name == "none" {
			http.Error(w, "no eligible replica", http.StatusServiceUnavailable)
			return
		}
		target := b.url
		if name == "old" {
			target = a.url
		}
		req, err := http.NewRequestWithContext(r.Context(), r.Method, target+r.URL.Path, r.Body)
		if err != nil {
			http.Error(w, "router request", 502)
			return
		}
		req.Header = r.Header.Clone()
		transport := &http.Transport{DisableKeepAlives: true}
		defer transport.CloseIdleConnections()
		resp, err := transport.RoundTrip(req)
		if err != nil {
			http.Error(w, "upstream transport failed", 502)
			return
		}
		defer resp.Body.Close()
		for k, values := range resp.Header {
			for _, value := range values {
				w.Header().Add(k, value)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer router.Close()
	type pending struct {
		elapsed time.Duration
		done    <-chan rolloutSample
	}
	var requests []pending
	launch := func(i int) {
		key := fmt.Sprintf("%s-%d%d", keyPrefix, i, i%2)
		done := make(chan rolloutSample, 1)
		requests = append(requests, pending{time.Since(start), done})
		go func() { done <- rolloutWrite(router.URL, key) }()
	}
	traffic := time.NewTicker(100 * time.Millisecond)
	defer traffic.Stop()
	probes := time.NewTicker(measurement)
	defer probes.Stop()
	signal := time.NewTimer(time.Until(start.Add(measurement)))
	defer signal.Stop()
	end := time.NewTimer(time.Until(start.Add(max(p, measurement+s) + 1500*time.Millisecond)))
	defer end.Stop()
	var signalAt time.Duration
	launch(0)
	i := 1
	running := true
	for running {
		select {
		case <-signal.C:
			signalAt = time.Since(start)
			a.signal(t)
			t.Logf("%s +%s: SIGTERM incumbent; post-signal overlap [%s,%s)", keyPrefix, signalAt, signalAt, signalAt+s)
		case <-probes.C:
			oldCode, oldState := probeState(a.url)
			newCode, newState := probeState(b.url)
			t.Logf("%s +%s: probe old=%d/%s new=%d/%s", keyPrefix, time.Since(start), oldCode, oldState, newCode, newState)
		case <-traffic.C:
			launch(i)
			i++
		case <-end.C:
			running = false
		}
	}
	if signalAt == 0 {
		t.Fatal("incumbent was never signaled")
	}
	samples := make([]rolloutSample, 0, len(requests))
	failures, oldDuringOverlap, heldNew := 0, 0, 0
	var maximum time.Duration
	for _, request := range requests {
		result := <-request.done
		result.elapsed = request.elapsed
		result.postSignalOverlap = result.elapsed >= signalAt && result.elapsed < signalAt+s
		samples = append(samples, result)
		maximum = max(maximum, result.latency)
		if result.err != nil || result.code/100 != 2 {
			failures++
		} else {
			if result.target == "old" && result.postSignalOverlap {
				oldDuringOverlap++
			}
			if result.target == "new" && result.latency > time.Second {
				heldNew++
			}
		}
		t.Logf("%s +%s (signal offset %s): %s target=%s overlap=%v status=%d latency=%s transport_error=%v", keyPrefix, result.elapsed, result.elapsed-signalAt, result.key, result.target, result.postSignalOverlap, result.code, result.latency, result.err != nil)
	}
	t.Logf("%s: failures=%d max_latency=%s old_post_signal_overlap=%d held_new=%d", keyPrefix, failures, maximum, oldDuringOverlap, heldNew)
	if expectSuccess && (failures != 0 || maximum > 27*time.Second || oldDuringOverlap == 0 || heldNew == 0) {
		t.Fatal("handoff budget or per-handoff traffic evidence failed")
	}
	waitChildState(t, b, "ready")
	a.wait(t, true)
	return samples
}

func TestStandbyRouterBudget(t *testing.T) {
	for _, tc := range []struct {
		name          string
		elapsed, p, s time.Duration
		preferOld     bool
		want          string
	}{
		{"candidate cannot route before P", 500 * time.Millisecond, time.Second, time.Second, false, "old"},
		{"old during post-signal overlap", 2500 * time.Millisecond, time.Second, time.Second, true, "old"},
		{"new during post-signal overlap", 2500 * time.Millisecond, time.Second, time.Second, false, "new"},
		{"old removed at M plus S", 3 * time.Second, time.Second, time.Second, true, "new"},
		{"P exceeds M plus S", 3500 * time.Millisecond, 4 * time.Second, time.Second, false, "none"},
		{"gap ends at P", 4 * time.Second, 4 * time.Second, time.Second, true, "new"},
		{"S exceeds drain retains old", 5500 * time.Millisecond, time.Second, 4 * time.Second, true, "old"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := rolloutReplica(tc.elapsed, tc.p, 2*time.Second, tc.s, tc.preferOld); got != tc.want {
				t.Fatalf("target=%s, want %s", got, tc.want)
			}
		})
	}
}

func TestServePostgresStandbyRehearsal(t *testing.T) {
	_ = pgtest.URL(t)
	bin := standbyBinary(t)
	for _, tc := range []struct {
		name     string
		p, s     time.Duration
		negative bool
	}{
		{"p1-s1", time.Second, time.Second, false},
		{"p2-5-s1", 2500 * time.Millisecond, time.Second, false},
		{"p4-s1", 4 * time.Second, time.Second, true},
		{"p1-s4", time.Second, 4 * time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dsn := pgtest.URL(t)
			db, err := store.OpenPostgres(t.Context(), dsn)
			if err != nil {
				t.Fatal(err)
			}
			eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), db, nil)
			if err != nil {
				t.Fatal(err)
			}
			for i := range 2000 {
				if _, err := eng.CreateWorkstream(t.Context(), "owner", fmt.Sprintf("seed-%d", i), fmt.Sprintf("seed-%d", i), flow.PartialLimits{}); err != nil {
					t.Fatal(err)
				}
			}
			baseline := eng.LastSeq()
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			config := filepath.Join(t.TempDir(), "instance.json")
			if err := os.WriteFile(config, []byte(`{"version":1,"actor":"owner"}`), 0600); err != nil {
				t.Fatal(err)
			}
			a := startPostgresChild(t, bin, dsn, "--config", config)
			waitChildState(t, a, "ready")
			b := startPostgresChild(t, bin, dsn, "--config", config, "--standby")
			samples := rehearseHandoff(t, a, b, tc.p, tc.s, "first", !tc.negative)
			if !tc.negative {
				c := startPostgresChild(t, bin, dsn, "--config", config, "--standby")
				samples = append(samples, rehearseHandoff(t, b, c, tc.p, tc.s, "second", true)...)
				c.signal(t)
				c.wait(t, true)
			} else {
				b.signal(t)
				b.wait(t, true)
			}
			failures, oldDuringOverlap, heldNew := 0, 0, 0
			expected := map[string]int{}
			var maximum time.Duration
			for _, sample := range samples {
				maximum = max(maximum, sample.latency)
				if sample.err != nil || sample.code/100 != 2 {
					failures++
					continue
				}
				if sample.target == "old" && sample.postSignalOverlap {
					oldDuringOverlap++
				}
				if sample.target == "new" && sample.latency > time.Second {
					heldNew++
				}
				for i, ev := range sample.events {
					if ev.ID != fmt.Sprintf("%s/%d", sample.key, i) {
						t.Fatalf("response ID: %s", ev.ID)
					}
					expected[ev.ID]++
				}
			}
			t.Logf("failures=%d max_latency=%s old_during_overlap=%d held_new=%d baseline=%d", failures, maximum, oldDuringOverlap, heldNew, baseline)
			if tc.negative {
				if failures == 0 {
					t.Fatal("negative control failed to measure a routing failure")
				}
				return
			}
			if failures != 0 || maximum > 27*time.Second || oldDuringOverlap == 0 || heldNew == 0 {
				t.Fatal("rollout budget or traffic evidence failed")
			}
			db, err = store.OpenPostgres(t.Context(), dsn)
			if err != nil {
				t.Fatal(err)
			}
			events, err := db.Load(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			for i, ev := range events {
				if ev.Seq != int64(i+1) {
					t.Fatal("sequence gap")
				}
				if ev.Seq > baseline {
					if expected[ev.ID] != 1 {
						t.Fatalf("unacknowledged/duplicate event %s", ev.ID)
					}
					delete(expected, ev.ID)
				}
			}
			if len(expected) != 0 {
				t.Fatal("acknowledged events missing from log")
			}
			if _, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), db, nil); err != nil {
				t.Fatal("cold replay:", err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			admin := postgresAdmin(t, dsn)
			var version int
			if err := admin.QueryRow(t.Context(), `SELECT max(version) FROM metronome_schema`).Scan(&version); err != nil || version != 3 {
				t.Fatalf("schema version %d: %v", version, err)
			}
			var tables int
			if err := admin.QueryRow(t.Context(), `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=current_schema() AND c.relname IN ('events','metronome_schema','board_sessions','skill_blobs','skill_verified_pins')`).Scan(&tables); err != nil || tables != 5 {
				t.Fatalf("combined v3 tables %d: %v", tables, err)
			}
			rollbackBin := os.Getenv("METRONOME_TEST_ROLLBACK_BINARY")
			if rollbackBin == "" {
				rollbackBin = bin
				t.Log("same-binary compatible restart only; historical version rollback remains release-gate evidence")
			} else {
				t.Log("rehearsing supplied earlier handoff-capable binary")
			}
			rollback := startPostgresChild(t, rollbackBin, dsn, "--config", config, "--standby")
			waitChildState(t, rollback, "ready")
			resp, err := (&http.Client{Timeout: 5 * time.Second}).Get(rollback.url + "/v1/workstreams")
			if err != nil {
				t.Fatal("rollback persisted read failed")
			}
			var views []flow.WorkstreamView
			decodeErr := json.NewDecoder(resp.Body).Decode(&views)
			resp.Body.Close()
			if decodeErr != nil || resp.StatusCode != 200 || len(views) < 2000 {
				t.Fatal("rollback did not replay persisted workstreams")
			}
			persisted := make(map[string]bool, len(views))
			for _, view := range views {
				persisted[view.Name] = true
			}
			for _, sample := range samples {
				if sample.err == nil && sample.code/100 == 2 && !persisted[sample.key] {
					t.Fatalf("rollback lost acknowledged workstream %s", sample.key)
				}
			}
			rollback.signal(t)
			rollback.wait(t, true)
		})
	}
	t.Run("sigkill", func(t *testing.T) {
		dsn := pgtest.URL(t)
		a := startPostgresChild(t, bin, dsn)
		waitChildState(t, a, "ready")
		acknowledged := rolloutWrite(a.url, "acknowledged")
		if acknowledged.err != nil || acknowledged.code/100 != 2 {
			t.Fatal("pre-kill acknowledgement failed")
		}
		admin := postgresAdmin(t, dsn)
		_, _, gate := handoffKeys(t, admin)
		tx, err := admin.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(context.Background())
		if _, err := tx.Exec(t.Context(), `SELECT pg_advisory_xact_lock($1)`, gate); err != nil {
			t.Fatal(err)
		}
		inflight := make(chan rolloutSample, 1)
		go func() { inflight <- rolloutWrite(a.url, "interrupted") }()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		for {
			var waiting bool
			err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND NOT granted AND objsubid=1 AND classid::bigint=$1 AND objid::bigint=$2)`, int64(uint32(uint64(gate)>>32)), int64(uint32(uint64(gate)))).Scan(&waiting)
			if err != nil {
				t.Fatal(err)
			}
			if waiting {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal("inflight append not observed")
			case <-time.After(time.Millisecond):
			}
		}
		t.Log("SIGKILL after acknowledgement and observed in-flight transaction")
		if err := a.cmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		a.wait(t, false)
		<-inflight
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
		// The killed backend may still be unwinding its blocked transaction.
		// Wait through the actual standby protocol rather than assuming TCP
		// teardown has released its session locks when the child is reaped.
		takeover, stopTakeover := context.WithTimeout(t.Context(), 10*time.Second)
		defer stopTakeover()
		db, err := store.OpenPostgresStandby(takeover, dsn, true, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		events, err := db.Load(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		counts := map[string]int{}
		for i, ev := range events {
			if ev.Seq != int64(i+1) {
				t.Fatal("kill left sequence gap")
			}
			counts[ev.ID]++
		}
		for _, ev := range acknowledged.events {
			if counts[ev.ID] != 1 {
				t.Fatal("acknowledged write lost or duplicated")
			}
		}
		for _, count := range counts {
			if count > 1 {
				t.Fatal("duplicate after kill")
			}
		}
		if counts["interrupted/0"] > 1 || counts["interrupted/1"] > 1 || counts["interrupted/0"] != counts["interrupted/1"] {
			t.Fatal("partial interrupted write")
		}
		if _, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), db, nil); err != nil {
			t.Fatal("kill replay:", err)
		}
	})
}
