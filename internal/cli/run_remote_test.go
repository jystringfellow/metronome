package cli_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
)

func fakeRemoteStatus(dir string) (int, error) {
	path := func(name string) string { return filepath.Join(dir, name) }
	data, _ := os.ReadFile(path("polls"))
	count, _ := strconv.Atoi(string(data))
	if err := os.WriteFile(path("polls"), []byte(strconv.Itoa(count+1)), 0600); err != nil {
		return 0, err
	}
	if os.Getenv("METRONOME_TASK") != "T1" {
		return 0, fmt.Errorf("missing task ref")
	}
	if err := os.WriteFile(path("identity"), []byte(os.Getenv("METRONOME_RUN_AS")), 0600); err != nil {
		return 0, err
	}
	if fileExists(path("trap")) {
		return runHelper([]string{"trap", path("ready"), path("signal")})
	}
	if fileExists(path("fail-exit")) {
		return 3, nil
	}
	state, err := os.ReadFile(path(fmt.Sprintf("state-%d", count+1)))
	if os.IsNotExist(err) {
		state, err = os.ReadFile(path("state"))
	}
	if os.IsNotExist(err) {
		state, err = []byte("running"), nil
	}
	if err != nil {
		return 0, err
	}
	if report, err := os.ReadFile(path("release")); err == nil {
		if err := os.WriteFile(os.Getenv("METRONOME_RELEASE_FILE"), report, 0600); err != nil {
			return 0, err
		}
	}
	if string(state) == "succeeded" {
		if plan, err := os.ReadFile(path("plan")); err == nil {
			if err := os.WriteFile(os.Getenv("METRONOME_PLAN_FILE"), plan, 0600); err != nil {
				return 0, err
			}
		}
		if branch, err := os.ReadFile(path("branch")); err == nil {
			if err := os.WriteFile(os.Getenv("METRONOME_BRANCH_FILE"), branch, 0600); err != nil {
				return 0, err
			}
		}
	}
	fmt.Println(string(state))
	return 0, nil
}

const remoteReleaseReport = `{"outcome":"released","summary":"Deployment verified","evidence":"https://example.com/deployments/42"}`

func TestRunRemoteReleaseResults(t *testing.T) {
	for _, tc := range []struct {
		name, status, report, outcome, note string
		ask                                 flow.AskType
	}{
		{name: "released", status: "succeeded", report: remoteReleaseReport, outcome: "released", ask: flow.AskVerify},
		{name: "reported failure", status: "succeeded", report: `{"outcome":"failed","reason":"Unhealthy"}`, outcome: "failed", ask: flow.AskDecide},
		{name: "empty", status: "succeeded", note: "invalid release report"},
		{name: "invalid", status: "succeeded", report: `{"outcome":"released"}`, note: "invalid release report"},
		{name: "platform failure", status: "failed Unavailable", report: remoteReleaseReport, note: "remote task T1 failed: Unavailable"},
		{name: "platform cancellation", status: "cancelled Interrupted", report: remoteReleaseReport, note: "remote task T1 cancelled: Interrupted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newReleaseServiceEnv(t)
			seedRelease(e)
			writeRemote(e, "release", tc.report)
			writeRemote(e, "state", tc.status)
			args := append([]string{"run", "--stage", "release"}, remoteArgs(e)[1:]...)
			out, code := e.run("releaser", args...)
			client := api.Client{BaseURL: e.serverURL()}
			run := remoteRestartRun(t, client, "R2")
			board := e.board()
			var history flow.ReleaseHistory
			if err := client.Get(t.Context(), "/v1/items/I1/release-history", &history); err != nil || len(history.Attempts) != 1 || history.Attempts[0].RunID != "R2" {
				t.Fatalf("unexpected release history: %+v, %v", history, err)
			}
			if tc.outcome != "" {
				if code != 0 || run.ClosedReason != flow.CloseReported || history.Attempts[0].Outcome != tc.outcome ||
					len(board.Flags) != 1 || board.Flags[0].Ask != tc.ask || board.Flags[0].Owner != "pat" {
					t.Fatalf("exit %d, run %+v, asks %+v: %s", code, run, board.Flags, out)
				}
			} else if code != 1 || run.ClosedReason != flow.CloseReleased || history.Attempts[0].Outcome != "dropped" ||
				len(board.Flags) != 0 || !strings.Contains(out, tc.note) || !strings.Contains(run.LastNote, tc.note) {
				t.Fatalf("exit %d, run %+v, asks %+v: %s", code, run, board.Flags, out)
			}
		})
	}
}

func TestDispatchRemoteReleaseReportedFailureIsDispatchSuccess(t *testing.T) {
	e := newReleaseServiceEnv(t)
	seedRelease(e)
	writeRemote(e, "release", `{"outcome":"failed","reason":"Unhealthy"}`)
	writeRemote(e, "state", "succeeded")
	args := append([]string{"dispatch", "--stage", "release", "--max-failures", "1"}, remoteArgs(e)[1:]...)
	deps := e.deps()
	deps.Wait = func(_ context.Context, delay time.Duration) error {
		if delay == 10*time.Millisecond {
			return nil
		}
		return context.Canceled
	}
	var output runOutputBuffer
	if code := cli.RunWithDeps(t.Context(), append([]string{"--server", e.serverURL(), "--as", "releaser"}, args...), &output, &output, deps); code != 0 || !strings.Contains(output.String(), "run R2 reported") || strings.Contains(output.String(), "consecutive failed runs") {
		t.Fatalf("exit %d: %s", code, output.String())
	}
}

func writeRemote(e *env, name, data string) {
	e.t.Helper()
	path := filepath.Join(e.dir, name)
	if err := os.WriteFile(path+".tmp", []byte(data), 0600); err != nil {
		e.t.Fatal(err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		e.t.Fatal(err)
	}
}

func remoteArgs(e *env, submit ...string) []string {
	e.t.Helper()
	if len(submit) == 0 {
		submit = []string{"remote-submit", e.dir}
	}
	return append([]string{"run", "--runner", "example", "--remote", "--every", "20ms", "--poll", "10ms", "--"}, helper(e.t, submit...)...)
}

func waitPolls(e *env, want int) {
	e.t.Helper()
	waitFor(e.t, func() bool {
		data, _ := os.ReadFile(filepath.Join(e.dir, "polls"))
		count, _ := strconv.Atoi(string(data))
		return count >= want
	})
}

func checkRemoteDrop(e *env, note string) {
	e.t.Helper()
	assertRunClosed(e, flow.CloseReleased, "")
	client := api.Client{BaseURL: "http://example.com", HTTP: e.http}
	var run flow.Run
	if err := client.Get(e.t.Context(), "/v1/runs/R1", &run); err != nil {
		e.t.Fatal(err)
	}
	slice := e.board().Slices[0]
	if slice.Status != flow.SliceStalled || !slice.HoldsExecute || !slice.HoldsReview || !strings.Contains(run.LastNote, note) || len(run.LastNote) > 500 {
		e.t.Fatalf("slice %+v, note %q", slice, run.LastNote)
	}
}

func TestRemoteFinishes(t *testing.T) {
	for _, branch := range []string{"", "example/finished"} {
		t.Run("branch="+branch, func(t *testing.T) {
			e := newBriefEnv(t)
			t.Setenv("METRONOME_TASK", "stale")
			e.ok("operator", "workstream", "set", "default", "--run-as", "svc-example")
			cmd := startRun(e, remoteArgs(e)...)
			waitPolls(e, 2)
			waitFor(t, func() bool { return strings.Contains(e.ok("pat", "events"), "\theartbeat\t") })
			writeRemote(e, "branch", branch)
			writeRemote(e, "state", "succeeded")
			cmd.expectExit(t, 0)
			var submit helperEnvironment
			data, err := os.ReadFile(filepath.Join(e.dir, "env.json"))
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(data, &submit); err != nil {
				t.Fatal(err)
			}
			if _, exists := submit.Vars["METRONOME_TASK"]; exists || submit.Vars["METRONOME_RUN_AS"] != "svc-example" {
				t.Fatal("wrong submit environment")
			}
			identity, err := os.ReadFile(filepath.Join(e.dir, "identity"))
			if cmd.out.String() != "" || string(identity) != "svc-example" || err != nil {
				t.Fatal(cmd.out.String(), string(identity), err)
			}
			if branch == "" {
				checkRemoteDrop(e, "")
			} else {
				assertRunClosed(e, flow.CloseSubmitted, branch)
			}
		})
	}
}

func TestRemoteFailure(t *testing.T) {
	for _, state := range []string{"failed", "cancelled"} {
		t.Run(state, func(t *testing.T) {
			e := newBriefEnv(t)
			writeRemote(e, "state", state+" by platform "+strings.Repeat("é", 512))
			out, code := e.run("pat", remoteArgs(e)...)
			if code != 1 || !strings.Contains(out, "dropped R1") {
				t.Fatal(code, out)
			}
			checkRemoteDrop(e, "remote task T1 "+state+": by platform")
		})
	}
}

func TestRemoteLease(t *testing.T) {
	for _, serviceSide := range []bool{true, false} {
		t.Run(fmt.Sprintf("service=%t", serviceSide), func(t *testing.T) {
			clock := newRunClock()
			e := newBriefEnvWithClock(t, clock)
			transport := e.http.Transport
			var offline atomic.Bool
			offline.Store(true)
			e.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if strings.HasSuffix(req.URL.Path, "/heartbeat") && offline.Load() {
					return nil, errors.New("unavailable")
				}
				return transport.RoundTrip(req)
			})
			cmd := startRun(e, remoteArgs(e)...)
			waitPolls(e, 1)
			waitFor(t, func() bool { return strings.Contains(cmd.errOut.String(), "unavailable") })
			clock.advance(flow.DefaultConfig().Lease + time.Second)
			if serviceSide {
				e.ok("pat", "tick")
				offline.Store(false)
			} else {
				clock.advance(time.Minute)
			}
			cmd.expectExit(t, 1)
			if !strings.Contains(cmd.errOut.String(), "T1") || !strings.Contains(cmd.errOut.String(), "lease_expired") {
				t.Fatal(cmd.errOut.String())
			}
			if !serviceSide {
				e.ok("pat", "tick")
			}
			assertRunClosed(e, flow.CloseLeaseExpired, "")
			if e.board().Slices[0].Status != flow.SliceStalled {
				t.Fatal("slice not stalled")
			}
		})
	}
}

func TestRemoteSucceedsAfterLeaseExpired(t *testing.T) {
	for _, name := range []string{"submit sees closure", "renewal sees closure"} {
		t.Run(name, func(t *testing.T) {
			clock := newRunClock()
			e := newBriefEnvWithClock(t, clock)
			transport := e.http.Transport
			var hold atomic.Bool
			var once sync.Once
			held := make(chan struct{})
			e.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if strings.HasSuffix(req.URL.Path, "/heartbeat") {
					if !hold.Load() {
						return nil, errors.New("unavailable")
					}
					once.Do(func() { close(held) })
					select {
					case <-req.Context().Done():
						return transport.RoundTrip(req.Clone(context.Background()))
					case <-time.After(10 * time.Second):
						return nil, errors.New("timed out waiting for heartbeat cancellation")
					}
				}
				return transport.RoundTrip(req)
			})
			cmd := startRun(e, remoteArgs(e)...)
			waitPolls(e, 1)
			waitFor(t, func() bool { return strings.Contains(cmd.errOut.String(), "unavailable") })
			clock.advance(flow.DefaultConfig().Lease + time.Second)
			e.ok("pat", "tick")
			if name == "renewal sees closure" {
				hold.Store(true)
				select {
				case <-held:
				case <-time.After(10 * time.Second):
					t.Fatal("heartbeat was not held")
				}
			}
			writeRemote(e, "branch", "example/finished")
			writeRemote(e, "state", "succeeded")
			cmd.expectExit(t, 1)
			stderr := cmd.errOut.String()
			if !strings.Contains(stderr, "branch example/finished was not submitted") || !strings.HasSuffix(strings.TrimSpace(stderr), "under the new run") {
				t.Fatal(stderr)
			}
			assertRunClosed(e, flow.CloseLeaseExpired, "")
			if e.board().Slices[0].Status != flow.SliceStalled {
				t.Fatal("slice not stalled")
			}
		})
	}
}

func TestRemoteSubmitErrors(t *testing.T) {
	for _, text := range []string{"", "bad", `{"task":"","status":["unused"]}`, `{"task":"T1","status":[]}`, `{"task":"T1","status":[""]}`, `{"task":"T1","status":["unused"]} {}`, `{"task":"bad\nref","status":["unused"]}`, strings.Repeat(" ", 65536) + `{"task":"T1","status":["unused"]}`} {
		e := newBriefEnv(t)
		out, code := e.run("pat", remoteArgs(e, "stdout", text)...)
		if code != 1 || !strings.Contains(out, "remote submit printed no valid task") || strings.Contains(out, "polling every") {
			t.Fatal(code, out)
		}
		checkRemoteDrop(e, "")
	}
	e := newBriefEnv(t)
	if out, code := e.run("pat", remoteArgs(e, "exit", "3")...); code != 3 {
		t.Fatal(out, code)
	}
	checkRemoteDrop(e, "")
}

func TestRemoteStatusErrors(t *testing.T) {
	e := newBriefEnv(t)
	writeRemote(e, "fail-exit", "3")
	if out, code := e.run("pat", remoteArgs(e)...); code != 1 {
		t.Fatal(out, code)
	}
	checkRemoteDrop(e, "status command failed 5 times")
	e = newBriefEnv(t)
	for index, state := range []string{"", "running\nfailed bad", "unknown", strings.Repeat("a", 65537), "running", "unknown", "succeeded"} {
		writeRemote(e, fmt.Sprintf("state-%d", index+1), state)
	}
	writeRemote(e, "branch", "example/finished")
	e.ok("pat", remoteArgs(e)...)
	assertRunClosed(e, flow.CloseSubmitted, "example/finished")
}

func TestRemoteInterrupted(t *testing.T) {
	for _, external := range []bool{false, true} {
		e := newBriefEnv(t)
		writeRemote(e, "trap", "")
		cmd := startRun(e, remoteArgs(e)...)
		waitFor(t, func() bool { return fileExists(filepath.Join(e.dir, "ready")) })
		if external {
			e.ok("pat", "drop", "R1")
			cmd.expectExit(t, 0)
			assertRunClosed(e, flow.CloseReleased, "")
		} else {
			cmd.cancel()
			cmd.expectExit(t, 143)
			checkRemoteDrop(e, "stopped waiting for remote task T1")
		}
		if !fileExists(filepath.Join(e.dir, "signal")) || !strings.Contains(cmd.errOut.String(), "T1") {
			t.Fatal(cmd.errOut.String())
		}
	}
}

func TestRemoteClosedDuringSubmit(t *testing.T) {
	for _, tc := range []struct {
		name string
		tail []string
		code int
		want string
	}{
		{"submitted", nil, 0, "T1"},
		{"failed submit", []string{"exit", "3"}, 3, ""},
		{"invalid output", []string{"stdout", "bad"}, 1, "remote submit printed no valid task"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newBriefEnv(t)
			tail := tc.tail
			if tail == nil {
				tail = []string{"remote-submit", e.dir}
			}
			ready := filepath.Join(e.dir, "ready")
			submit := append([]string{"wait", ready, filepath.Join(e.dir, "release")}, tail...)
			cmd := startRun(e, remoteArgs(e, submit...)...)
			waitFor(t, func() bool { return fileExists(ready) })
			e.ok("pat", "drop", "R1")
			waitFor(t, func() bool { return strings.Contains(cmd.errOut.String(), "stopped renewing") })
			writeRemote(e, "release", "")
			cmd.expectExit(t, tc.code)
			stderr := cmd.errOut.String()
			if fileExists(filepath.Join(e.dir, "polls")) || strings.Contains(stderr, `remote task ""`) || strings.Contains(stderr, "polling every") || !strings.Contains(stderr, tc.want) {
				t.Fatal(stderr)
			}
			assertRunClosed(e, flow.CloseReleased, "")
		})
	}
}

func TestRemoteFlagUsage(t *testing.T) {
	e := newBriefEnv(t)
	for _, flags := range [][]string{{"--poll", "1s"}, {"--remote", "--poll", "0"}} {
		args := append([]string{"run", "--runner", "example"}, flags...)
		out, code := e.run("pat", append(args, "--", "unused")...)
		if code != 2 || !strings.Contains(out, "--poll") {
			t.Fatal(out, code)
		}
	}
	if strings.Contains(e.ok("pat", "events"), flow.EvSliceClaimed) {
		t.Fatal("usage error claimed work")
	}
}
