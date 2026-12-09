package cli_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/skill"
	"github.com/jystringfellow/metronome/internal/store"
)

const restartStatus = `
	if [ -n "${METRONOME_RUN_TOKEN-}" ]; then token=present; else token=absent; fi
	printf '%s' "$token" > "$1/$METRONOME_RUN_ID.token"
	test "$METRONOME_TASK" = T1
 if [ -n "${METRONOME_SKILL_REF-}" ]; then
  printf '%s' "$METRONOME_SKILL_REF" > "$1/$METRONOME_RUN_ID.skill-ref"
  if [ "$token" = absent ]; then
   test -z "${METRONOME_SKILL_DIR+x}${METRONOME_SKILL_ARCHIVE+x}"
  else
   test -f "$METRONOME_SKILL_DIR/SKILL.md"
   test -f "$METRONOME_SKILL_ARCHIVE"
  fi
 fi
	if [ -f "$1/block" ]; then
		: > "$1/status-blocked"
		exec sleep 60
	fi
	if [ -f "$1/$METRONOME_RUN_ID.done" ]; then
		printf '%s\n' example/finished > "$METRONOME_BRANCH_FILE"
		printf '%s\n' succeeded
	else
		printf '%s\n' running
	fi`

func remoteRestartConfig(dir, origin, poll, resumable string, concurrency int, status []string) map[string]any {
	if status == nil {
		status = []string{"sh", "-ec", restartStatus, "sh", dir}
	}
	payload, _ := json.Marshal(map[string]any{"task": "T1", "status": status, "resumable": json.RawMessage(resumable)})
	if resumable == "" {
		payload, _ = json.Marshal(map[string]any{"task": "T1", "status": status})
	}
	command := []string{"sh", "-ec", `printf '%s\n' "$METRONOME_RUN_ID" >> "$1/submits"; printf '%s\n' "$2"`, "sh", dir, string(payload)}
	workstream := map[string]any{"name": "default", "owners": []string{"owner"}}
	config := map[string]any{"version": 1, "actor": "owner", "workstreams": []any{workstream}}
	if origin == "stored" {
		config["commands"] = []any{map[string]any{"name": "worker", "kind": "dispatch", "actor": "builder", "command": command}}
	} else {
		workstream["dispatch"] = []any{map[string]any{"name": "build", "runner": "builder", "actor": "builder", "remote": true,
			"poll": poll, "idle": "5ms", "max_idle": "10ms", "concurrency": concurrency, "command": command}}
	}
	return config
}

func seedRemoteRestart(t *testing.T, client api.Client, count int) {
	t.Helper()
	var items []flow.BacklogItem
	for number := 1; number <= count; number++ {
		items = append(items, flow.BacklogItem{Ref: fmt.Sprintf("ACME-%d", number), Title: "Example", Owner: "owner",
			Slices: []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}})
	}
	post := func(path string, body any) {
		t.Helper()
		if err := client.Post(t.Context(), path, "", body, nil); err != nil {
			t.Fatal(err)
		}
	}
	post("/v1/backlog/sync", api.BacklogRequest{Items: items})
	for number := 1; number <= count; number++ {
		id := fmt.Sprintf("I%d", number)
		post("/v1/plan/start", api.PlanStartRequest{ItemID: id})
		post("/v1/items/"+id+"/plan/approve", api.ApproveRequest{})
	}
}

func remoteRestartEvents(t *testing.T, client api.Client) []flow.Event {
	t.Helper()
	var events []flow.Event
	if err := client.Get(t.Context(), "/v1/events", &events); err != nil {
		t.Fatal(err)
	}
	return events
}

func remoteRestartRun(t *testing.T, client api.Client, id string) flow.Run {
	t.Helper()
	var run flow.Run
	if err := client.Get(t.Context(), "/v1/runs/"+id, &run); err != nil {
		t.Fatal(err)
	}
	return run
}

func TestServeResumesRemoteRun(t *testing.T) {
	for _, origin := range []string{"stored", "config", "skill"} {
		t.Run(origin, func(t *testing.T) {
			dir := t.TempDir()
			db, config := filepath.Join(dir, "tracker.db"), filepath.Join(dir, "config.json")
			deps := cli.Deps{CacheDir: filepath.Join(dir, "cache")}
			data := remoteRestartConfig(dir, origin, "10ms", "true", 1, nil)
			if origin == "skill" {
				blob, err := skill.Build([]skill.Entry{{Path: "SKILL.md", Mode: 0100644, Data: []byte("reviewed guidance")}}, skill.Limits{})
				if err != nil {
					t.Fatal(err)
				}
				storage, err := store.OpenSQLite(t.Context(), db)
				if err != nil {
					t.Fatal(err)
				}
				if err := storage.PutSkillBlob(t.Context(), store.BlobRecord(blob)); err != nil {
					t.Fatal(err)
				}
				tuple := store.SkillVerifiedPin{SourceURL: "https://skills.example.com/acme/skills.git", Path: "review", CommitSHA: strings.Repeat("a", 40), Digest: blob.Digest}
				if err := storage.PutSkillVerifiedPin(t.Context(), tuple); err != nil {
					t.Fatal(err)
				}
				storage.Close()
				data["skill_sources"] = []any{map[string]any{"repo": "acme/skills", "url": tuple.SourceURL}}
				data["skills"] = []any{map[string]any{"name": "review", "repo": "acme/skills", "path": tuple.Path, "commit": tuple.CommitSHA, "digest": blob.Digest}}
				workstream := data["workstreams"].([]any)[0].(map[string]any)
				workstream["dispatch"].([]any)[0].(map[string]any)["skill"] = "review"
			}
			writeServeConfig(t, filepath.Join(dir, "block"), "")
			client, firstLog, stop := startStoredLoopService(t, db, config, data, deps)
			seedRemoteRestart(t, client, 1)
			if origin == "stored" {
				runLoopCLI(t, client, 0, "dispatcher", "add", "default", "build", "--command", "worker", "--runner", "builder", "--remote", "--poll", "10ms", "--idle", "5ms", "--max-idle", "10ms")
			}
			waitFor(t, func() bool { return fileExists(filepath.Join(dir, "status-blocked")) })
			if origin == "stored" {
				runLoopCLI(t, client, 0, "dispatcher", "set", "default", "build", "--link-template", "https://example.com/tasks/{task}")
				var board api.Board
				if err := client.Get(t.Context(), "/v1/board", &board); err != nil || len(board.Runs) != 1 || board.Runs[0].RemoteURL != "https://example.com/tasks/T1" {
					t.Fatalf("live link: %+v %v", board.Runs, err)
				}
				runLoopCLI(t, client, 0, "dispatcher", "set", "default", "build", "--runner", "builder")
				var definitions []flow.StoredDispatcher
				listed := runLoopCLI(t, client, 0, "dispatcher", "list", "default", "--json")
				if err := json.Unmarshal([]byte(listed), &definitions); err != nil || len(definitions) != 1 || definitions[0].LinkTemplate != "https://example.com/tasks/{task}" {
					t.Fatalf("absent flag cleared template: %s %v", listed, err)
				}
				runLoopCLI(t, client, 0, "dispatcher", "set", "default", "build", "--link-template", "")
				if run := remoteRestartRun(t, client, "R1"); run.Closed {
					t.Fatal("template update released live run")
				}
			}
			runLoopCLI(t, client, 0, "dispatcher", "pause", "default", "build")
			stop()
			if log := firstLog.String(); !strings.Contains(log, "left run R1 open") || strings.Contains(log, "run R1 failed") {
				t.Fatal(log)
			}
			if origin == "skill" {
				cache := filepath.Join(deps.CacheDir, "metronome", "skills")
				entries, err := os.ReadDir(cache)
				if err != nil {
					t.Fatal(err)
				}
				for _, entry := range entries {
					if err := os.Remove(filepath.Join(cache, entry.Name())); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := os.Remove(filepath.Join(dir, "block")); err != nil {
				t.Fatal(err)
			}
			client, log, _ := startStoredLoopService(t, db, config, data, deps)
			waitFor(t, func() bool {
				return strings.Contains(log.String(), "resumed polling remote task T1 after service restart")
			})
			if run := remoteRestartRun(t, client, "R1"); run.Closed || run.LastNote != "resumed polling remote task T1 after service restart" {
				t.Fatalf("adopted run = %+v", run)
			}
			if status := readPauseStatus(t, client); !status.Paused || status.OpenRuns != 1 || status.Drained {
				t.Fatalf("adopted dispatcher status: %+v", status)
			}
			writeServeConfig(t, filepath.Join(dir, "R1.done"), "")
			expectedOrigin := origin
			if origin == "skill" {
				expectedOrigin = "config"
			}
			assertRemoteRestartSubmitted(t, client, dir, expectedOrigin)
			if origin == "skill" {
				ref, err := os.ReadFile(filepath.Join(dir, "R1.skill-ref"))
				if err != nil || !strings.HasPrefix(string(ref), "skills.example.com/acme/skills@aaaaaaaaaaaa sha256:") {
					t.Fatal("resumed skill reference", err)
				}
				entries, err := os.ReadDir(filepath.Join(deps.CacheDir, "metronome", "skills"))
				if err != nil || len(entries) != 0 {
					t.Fatal("restart fetched skill", err)
				}
			}
			if status := readPauseStatus(t, client); !status.Drained {
				t.Fatalf("dispatcher with closed adopted run: %+v", status)
			}
		})
	}
}

func remotePlanRestartConfig(dir, resumable string) map[string]any {
	status := []string{"sh", "-ec", `
		if [ -f "$1/restarted" ]; then : > "$1/resumed-status"; fi
		test "$METRONOME_TASK:$METRONOME_STAGE:$METRONOME_ITEM_ID" = T1:plan:I1
		test "$METRONOME_PLAN_FILE" = "${METRONOME_BRIEF%/*}/plan.json"
		test -z "${METRONOME_BRANCH_FILE+x}${METRONOME_REPLIES_FILE+x}"
		test -z "${METRONOME_SLACK_BOT_TOKEN+x}"
		test -z "${METRONOME_SLACK_APP_TOKEN+x}"
		if [ ! -f "$1/restarted" ]; then
			printf '%s' "${METRONOME_BRIEF%/*}" > "$1/submit-dir"
			: > "$1/status-blocked"
			exec sleep 60
		fi
		test -z "${METRONOME_RUN_TOKEN+x}"
		test "${METRONOME_BRIEF%/*}" != "$(cat "$1/submit-dir")"
		cp "$METRONOME_BRIEF" "$1/resumed-brief.tmp"
		mv "$1/resumed-brief.tmp" "$1/resumed-brief"
		if [ -f "$1/block-resumed" ]; then exec sleep 60; fi
		while [ ! -f "$1/R1.done" ]; do sleep 0.01; done
		printf '%s\n' '[{"title":"Example slice","repo":"acme/app"}]' > "$METRONOME_PLAN_FILE"
		printf '%s\n' succeeded`, "sh", dir}
	data := remoteRestartConfig(dir, "config", "10ms", resumable, 1, status)
	workstream := data["workstreams"].([]any)[0].(map[string]any)
	workstream["plan_gate"] = map[string]any{"approval": "never"}
	dispatcher := remoteRestartDispatcher(data)
	dispatcher["stage"], dispatcher["max_failures"], dispatcher["every"] = "plan", 1, "1h"
	command := dispatcher["command"].([]string)
	command[2] = `if [ -f "$1/ask" ]; then (umask 077; printf '%s' "$METRONOME_RUN_TOKEN" > "$1/original-token"); fi; ` + command[2]
	return data
}

func remoteRestartDispatcher(data map[string]any) map[string]any {
	return data["workstreams"].([]any)[0].(map[string]any)["dispatch"].([]any)[0].(map[string]any)
}

func remotePlanPost(t *testing.T, client api.Client, path string, body any) {
	t.Helper()
	if err := client.Post(t.Context(), path, "", body, nil); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

func seedRemotePlanRestart(t *testing.T, client api.Client) {
	t.Helper()
	remotePlanPost(t, client, "/v1/backlog/sync", api.BacklogRequest{Items: []flow.BacklogItem{{
		Ref: "ACME-1", Title: "Example plan", Owner: "owner", PredictedTier: new(1),
	}}})
}

func TestServeRemotePlanRestart(t *testing.T) {
	for _, outcome := range []string{"propose", "ask", "replace", "replace-during-renewal", "drop", "decline", "send-back", "superseded-offline", "execute-dispatcher"} {
		t.Run(outcome, func(t *testing.T) {
			t.Setenv("METRONOME_SLACK_BOT_TOKEN", "example-slack-token")
			t.Setenv("METRONOME_SLACK_APP_TOKEN", "example-slack-app-token")
			dir := t.TempDir()
			db, config := filepath.Join(dir, "tracker.db"), filepath.Join(dir, "config.json")
			data := remotePlanRestartConfig(dir, "true")
			if outcome == "ask" {
				writeServeConfig(t, filepath.Join(dir, "ask"), "")
			}
			blocked := outcome == "ask" || outcome == "replace-during-renewal"
			if blocked {
				writeServeConfig(t, filepath.Join(dir, "block-resumed"), "")
				remoteRestartDispatcher(data)["every"] = "30ms"
			}
			client, firstLog, stop := startStoredLoopService(t, db, config, data, cli.Deps{})
			seedRemotePlanRestart(t, client)

			waitFor(t, func() bool { return fileExists(filepath.Join(dir, "status-blocked")) })
			if outcome != "execute-dispatcher" {
				runLoopCLI(t, client, 0, "dispatcher", "pause", "default", "build")
			}
			stop()
			if !strings.Contains(firstLog.String(), "left run R1 open") {
				t.Fatal(firstLog.String())
			}
			if outcome == "superseded-offline" {
				client, _, stop = startStoredLoopService(t, db, config, remoteRestartConfig(dir, "stored", "10ms", "true", 1, nil), cli.Deps{})
				remotePlanPost(t, client, "/v1/items/I1/plan/drop", struct{}{})
				if run := remoteRestartRun(t, client, "R1"); run.ClosedReason != flow.CloseSuperseded {
					t.Fatalf("offline run = %+v", run)
				}
				stop()
			}
			if outcome == "execute-dispatcher" {
				remoteRestartDispatcher(data)["stage"] = "execute"
			}
			writeServeConfig(t, filepath.Join(dir, "restarted"), "")
			t.Setenv("METRONOME_SLACK_BOT_TOKEN", "example-slack-token")
			t.Setenv("METRONOME_SLACK_APP_TOKEN", "example-slack-app-token")
			client, log, stop := startStoredLoopService(t, db, config, data, cli.Deps{})
			if outcome == "execute-dispatcher" || outcome == "superseded-offline" {
				waitFor(t, func() bool {
					var board api.Board
					return client.Get(t.Context(), "/v1/board", &board) == nil && len(board.Loops) == 1 &&
						(strings.Contains(board.Loops[0].Summary, "paused") || strings.Contains(log.String(), "no work ("))
				})
				stop()
				if fileExists(filepath.Join(dir, "resumed-status")) || strings.Contains(log.String(), "resumed polling") {
					t.Fatalf("unexpected adoption: %s", log.String())
				}
				return
			}
			briefPath := filepath.Join(dir, "resumed-brief")
			waitFor(t, func() bool { return fileExists(briefPath) })
			assertResumedPlanningBrief(t, briefPath)
			if run := remoteRestartRun(t, client, "R1"); run.Closed || (!blocked && !strings.Contains(run.LastNote, "resumed polling remote task T1")) {
				t.Fatalf("resumed run = %+v", run)
			}

			wantReason, wantProposals, wantFlags := flow.CloseSuperseded, 0, 0
			switch outcome {
			case "propose":
				wantReason, wantProposals = flow.CloseProposed, 1
			case "ask":
				wantReason, wantFlags = flow.CloseFlagged, 1
				token, err := os.ReadFile(filepath.Join(dir, "original-token"))
				if err != nil || len(token) == 0 {
					t.Fatal("submit did not receive its run token")
				}
				agent := api.Client{BaseURL: client.BaseURL, Token: func(context.Context) (string, error) { return string(token), nil }}
				remotePlanPost(t, agent, "/v1/runs/R1/flag", api.FlagRequest{Ask: flow.AskAnswer, Question: "Which format?"})
			case "drop":
				remotePlanPost(t, client, "/v1/items/I1/plan/drop", struct{}{})
			default:
				writer := client
				writer.Actor = "editor"
				remotePlanPost(t, writer, "/v1/items/I1/plan/propose", api.ProposeRequest{Slices: []flow.SliceSpec{{Title: "Replacement", Repo: "acme/app"}}})
				if outcome == "send-back" {
					remotePlanPost(t, client, "/v1/items/I1/plan/approve", api.ApproveRequest{})
				}
				if outcome == "decline" || outcome == "send-back" {
					remotePlanPost(t, client, "/v1/items/I1/plan/send-back", api.SendBackRequest{Reason: "Use the other format"})
				}
			}
			if !blocked {
				writeServeConfig(t, filepath.Join(dir, "R1.done"), "")
			}
			wantLog := "run R1 " + wantReason
			if wantReason == flow.CloseSuperseded {
				wantLog = "after 1 consecutive failed runs; last: R1 (superseded"
			}
			waitFor(t, func() bool { return strings.Contains(log.String(), wantLog) })
			if diagnostic := strings.Contains(log.String(), `result from remote task "T1" was not collected`); diagnostic != (wantReason == flow.CloseSuperseded) {
				t.Fatal(log.String())
			}
			if run := remoteRestartRun(t, client, "R1"); run.ClosedReason != wantReason {
				t.Fatalf("completed run = %+v", run)
			}
			assertRemotePlanEvents(t, client, dir, wantProposals, wantFlags)
		})
	}
}

func remoteReleaseRestartConfig(dir, optIn string) map[string]any {
	status := []string{"sh", "-ec", `
		test "$METRONOME_TASK:$METRONOME_STAGE:$METRONOME_ITEM_ID:$METRONOME_RUN_ID" = T1:release:I1:R2
		test "$METRONOME_RELEASE_FILE" = "${METRONOME_BRIEF%/*}/release.json"
		test -z "${METRONOME_BRANCH_FILE+x}${METRONOME_PLAN_FILE+x}${METRONOME_REPLIES_FILE+x}"
		if [ ! -f "$1/restarted" ]; then
			printf '%s' "$METRONOME_BRIEF" > "$1/first-brief"
			: > "$1/status-blocked"
			exec sleep 60
		fi
		test -z "${METRONOME_RUN_TOKEN+x}"
		test "$METRONOME_BRIEF" != "$(cat "$1/first-brief")"
		cp "$METRONOME_BRIEF" "$1/resumed-brief.tmp"
		mv "$1/resumed-brief.tmp" "$1/resumed-brief"
		if [ -f "$1/wait-for-renewal" ]; then exec sleep 60; fi
		while [ ! -f "$1/finish" ]; do sleep 0.01; done
		printf '%s\n' "$2" > "$METRONOME_RELEASE_FILE"
		printf '%s\n' succeeded`, "sh", dir, remoteReleaseReport}
	data := remoteRestartConfig(dir, "config", "10ms", optIn, 1, status)
	dispatcher := remoteRestartDispatcher(data)
	dispatcher["stage"], dispatcher["max_failures"], dispatcher["every"] = "release", 1, "1h"
	return data
}

func TestServeRemoteReleaseRestart(t *testing.T) {
	for _, outcome := range []string{"reported", "owner-is-claimant", "superseded-before-report", "superseded-before-renewal", "superseded-offline"} {
		t.Run(outcome, func(t *testing.T) {
			dir := t.TempDir()
			db, config := filepath.Join(dir, "tracker.db"), filepath.Join(dir, "config.json")
			data := remoteReleaseRestartConfig(dir, "true")
			dispatcher := remoteRestartDispatcher(data)
			claimant := "builder"
			if outcome == "owner-is-claimant" {
				claimant = "pat"
				dispatcher["actor"] = claimant
			}
			client, firstLog, stop := startStoredLoopService(t, db, config, data, cli.Deps{})
			seedRelease(&env{t: t, dir: dir, url: client.BaseURL})
			waitFor(t, func() bool { return fileExists(filepath.Join(dir, "status-blocked")) })
			runLoopCLI(t, client, 0, "dispatcher", "pause", "default", "build")
			stop()
			if !strings.Contains(firstLog.String(), "left run R2 open for remote task T1") {
				t.Fatal(firstLog.String())
			}
			const donePath = "/v1/items/I1/release-done"
			if outcome == "superseded-offline" {
				client, _, stop = startStoredLoopService(t, db, config, remoteRestartConfig(dir, "stored", "10ms", "", 1, nil), cli.Deps{})
				owner := client
				owner.Actor = "pat"
				remotePlanPost(t, owner, donePath, struct{}{})
				stop()
			}
			if outcome == "superseded-before-renewal" {
				writeServeConfig(t, filepath.Join(dir, "wait-for-renewal"), "")
				dispatcher["every"] = "30ms"
			}
			writeServeConfig(t, filepath.Join(dir, "restarted"), "")
			client, log, stop := startStoredLoopService(t, db, config, data, cli.Deps{})
			wantClose, wantReports, wantRenewals := flow.CloseReported, 1, 1
			if strings.HasPrefix(outcome, "superseded-") {
				wantClose, wantReports = flow.CloseSuperseded, 0
			}
			if outcome == "superseded-offline" {
				wantRenewals = 0
				waitFor(t, func() bool {
					var board api.Board
					return client.Get(t.Context(), "/v1/board", &board) == nil && len(board.Loops) == 1 && strings.Contains(board.Loops[0].Summary, "paused")
				})
				if fileExists(filepath.Join(dir, "resumed-brief")) || strings.Contains(log.String(), "resumed polling") {
					t.Fatal("polled a release superseded offline: ", log.String())
				}
			} else {
				briefPath := filepath.Join(dir, "resumed-brief")
				waitFor(t, func() bool { return fileExists(briefPath) })
				body, err := os.ReadFile(briefPath)
				if err != nil {
					t.Fatal(err)
				}
				var resumed api.ReleaseBrief
				if err := json.Unmarshal(body, &resumed); err != nil || resumed.Claim.Stage != "release" || resumed.Claim.RunID != "R2" || resumed.Claim.ItemID != "I1" ||
					resumed.Item.Title != "Export" || resumed.Item.Tier != 2 || len(resumed.PRs) != 1 || resumed.PRs[0].MergeCommit != releaseTestCommit || resumed.History.Attempts == nil {
					t.Fatalf("invalid resumed release brief: %+v, %v", resumed, err)
				}
				if wantClose == flow.CloseSuperseded {
					owner := client
					owner.Actor = "pat"
					remotePlanPost(t, owner, donePath, struct{}{})
				}
				writeServeConfig(t, filepath.Join(dir, "finish"), "")
				if wantClose == flow.CloseSuperseded {
					waitFor(t, func() bool {
						return strings.Contains(log.String(), "after 1 consecutive failed runs; last: R2 (superseded")
					})
					if !strings.Contains(log.String(), `result from remote task "T1" was not collected: run superseded`) ||
						strings.Contains(log.String(), "stopped renewing") != (outcome == "superseded-before-renewal") {
						t.Fatal(log.String())
					}
				} else {
					waitFor(t, func() bool { return strings.Contains(log.String(), "run R2 reported") })
				}
			}
			if run := remoteRestartRun(t, client, "R2"); run.ClosedReason != wantClose {
				t.Fatalf("completed run = %+v", run)
			}
			assertRemoteReleaseEvents(t, client, dir, claimant, wantReports, wantRenewals)
			var board api.Board
			if err := client.Get(t.Context(), "/v1/board", &board); err != nil || len(board.Items) != 1 || board.Items[0].ReleaseAttempts != 1 || len(board.Flags) != wantReports {
				t.Fatalf("unexpected release state: %+v, %v", board, err)
			}
			if wantReports == 0 {
				var history flow.ReleaseHistory
				if err := client.Get(t.Context(), "/v1/items/I1/release-history", &history); err != nil || len(history.Attempts) != 1 || history.Attempts[0].RunID != "R2" || history.Attempts[0].Outcome != "superseded" {
					t.Fatalf("unexpected release history: %+v, %v", history, err)
				}
			} else {
				flag := board.Flags[0]
				if flag.Ask != flow.AskVerify || flag.Owner != "pat" || flag.ID != board.Items[0].ReleaseSignoff {
					t.Fatal(flag)
				}
				owner := client
				owner.Actor = "pat"
				if claimant == owner.Actor {
					if output := runLoopCLI(t, owner, 1, "answer", flag.ID, flow.SignoffAnswer); !strings.Contains(output, "owner distinct from the reporter and claimant") {
						t.Fatal(output)
					}
				} else {
					runLoopCLI(t, owner, 0, "answer", flag.ID, flow.SignoffAnswer)
				}
			}
			stop()
		})
	}
}

func assertRemoteReleaseEvents(t *testing.T, client api.Client, dir, claimant string, wantReports, wantRenewals int) {
	t.Helper()
	if body, err := os.ReadFile(filepath.Join(dir, "submits")); err != nil || string(body) != "R2\n" {
		t.Fatalf("submits = %q, %v", body, err)
	}
	claims, records, renewals, reports := 0, 0, 0, 0
	for _, event := range remoteRestartEvents(t, client) {
		switch event.Type {
		case flow.EvReleaseClaimed:
			claims++
			if event.Actor != claimant {
				t.Fatalf("release claimant = %q, want %q", event.Actor, claimant)
			}
		case flow.EvRemoteTaskRecorded:
			records++
		case flow.EvRunTokenIssued:
			t.Fatalf("unexpected token reissuance: %s", event.Type)
		case flow.EvHeartbeat:
			if strings.Contains(string(event.Data), "resumed polling remote task T1") {
				renewals++
			}
		case flow.EvReleaseReported:
			reports++
			var payload struct {
				RunID  string `json:"run_id"`
				Source string `json:"source"`
				flow.ReleaseReport
			}
			if err := json.Unmarshal(event.Data, &payload); err != nil || payload.RunID != "R2" || payload.Source != "claimant" || payload.Outcome != "released" || event.Actor != claimant {
				t.Fatalf("unexpected report provenance: %s %s, %v", event.Actor, event.Data, err)
			}
		}
	}
	if claims != 1 || records != 1 || renewals != wantRenewals || reports != wantReports {
		t.Fatalf("claims=%d records=%d renewals=%d reports=%d", claims, records, renewals, reports)
	}
}

func TestServeRemoteReleaseUnrecordedDrops(t *testing.T) {
	for _, tc := range []struct {
		name, optIn, diagnostic string
		polls                   bool
	}{
		{name: "missing opt-in", diagnostic: "stopped waiting for remote task T1", polls: true},
		{name: "non-boolean opt-in", optIn: `"true"`, diagnostic: "stopped waiting for remote task T1", polls: true},
		{name: "invalid submit", optIn: "true", diagnostic: "remote submit printed no valid task"},
		{name: "refused persistence", optIn: "true", diagnostic: "remote task is not resumable", polls: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			db, config := filepath.Join(dir, "tracker.db"), filepath.Join(dir, "config.json")
			data := remoteReleaseRestartConfig(dir, tc.optIn)
			command := remoteRestartDispatcher(data)["command"].([]string)
			switch tc.name {
			case "invalid submit":
				command[2] += `; printf '%s\n' 'trailing data'`
			case "refused persistence":
				var payload struct {
					Status []string `json:"status"`
				}
				if err := json.Unmarshal([]byte(command[5]), &payload); err != nil {
					t.Fatal(err)
				}
				status, err := json.Marshal(payload.Status)
				if err != nil {
					t.Fatal(err)
				}
				command[2] = `printf '%s\n' "$METRONOME_RUN_ID" >> "$1/submits"; printf '{"task":"T1","status":%s,"resumable":true}\n' "${2%]} ,\"$METRONOME_BRIEF\"]"`
				command[5] = string(status)
			}
			client, log, stop := startStoredLoopService(t, db, config, data, cli.Deps{})
			seedRelease(&env{t: t, dir: dir, url: client.BaseURL})
			marker := filepath.Join(dir, "status-blocked")
			if tc.polls {
				waitFor(t, func() bool { return fileExists(marker) })
				runLoopCLI(t, client, 0, "dispatcher", "pause", "default", "build")
			} else {
				waitFor(t, func() bool { return strings.Contains(log.String(), "after 1 consecutive failed runs") })
			}
			stop()
			if fileExists(marker) != tc.polls || !strings.Contains(log.String(), tc.diagnostic) || strings.Contains(log.String(), "left run R2 open") {
				t.Fatal(log.String())
			}
			client, _, stop = startStoredLoopService(t, db, config, remoteRestartConfig(dir, "stored", "10ms", "", 1, nil), cli.Deps{})
			if run := remoteRestartRun(t, client, "R2"); run.ClosedReason != flow.CloseReleased {
				t.Fatalf("unrecorded run = %+v", run)
			}
			for _, event := range remoteRestartEvents(t, client) {
				if event.Type == flow.EvRemoteTaskRecorded || event.Type == flow.EvReleaseReported {
					t.Fatalf("unexpected %s", event.Type)
				}
			}
			stop()
		})
	}
}

func assertResumedPlanningBrief(t *testing.T, path string) {
	t.Helper()
	var resumed struct {
		Claim      api.BriefClaim         `json:"claim"`
		Item       api.PlanningItem       `json:"item"`
		Workstream api.PlanningWorkstream `json:"workstream"`
		History    *flow.PlanHistory      `json:"history"`
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &resumed); err != nil || resumed.Claim.Stage != "plan" || resumed.Claim.RunID != "R1" || resumed.Claim.ItemID != "I1" || resumed.Item.Title != "Example plan" || resumed.Workstream.Name != "default" || resumed.History == nil {
		t.Fatalf("resumed planning brief = %+v, %v", resumed, err)
	}
	if resumed.Item.TierDefaulted || resumed.Item.PredictedTier != 1 {
		t.Fatalf("expected an explicit tier 1 in the resumed brief, got tier %d (defaulted: %t)", resumed.Item.PredictedTier, resumed.Item.TierDefaulted)
	}
}

func assertRemotePlanEvents(t *testing.T, client api.Client, dir string, wantProposals, wantFlags int) {
	t.Helper()
	if data, err := os.ReadFile(filepath.Join(dir, "submits")); err != nil || string(data) != "R1\n" {
		t.Fatalf("submits = %q, %v", data, err)
	}
	claims, recorded, renewals, proposals, flags := 0, 0, 0, 0, 0
	var revision int64
	for _, event := range remoteRestartEvents(t, client) {
		var payload struct {
			RunID  string `json:"run_id"`
			Source string `json:"source"`
		}
		if err := json.Unmarshal(event.Data, &payload); err != nil {
			t.Fatal(err)
		}
		switch event.Type {
		case flow.EvPlanClaimed:
			claims++
		case flow.EvRemoteTaskRecorded:
			if payload.RunID == "R1" {
				recorded++
			}
		case flow.EvRunTokenIssued, flow.EvPlanAutoApproved, flow.EvSliceClaimed, flow.EvReleaseClaimed:
			t.Fatalf("unexpected %s", event.Type)
		case flow.EvHeartbeat:
			if payload.RunID == "R1" && strings.Contains(string(event.Data), "resumed polling remote task T1") {
				renewals++
			}
		case flow.EvPlanProposed:
			if payload.RunID == "R1" {
				proposals++
				revision = event.Seq
				if event.Actor != "builder" || payload.Source != "claimant" {
					t.Fatalf("unexpected proposal provenance: %s %s", event.Actor, payload.Source)
				}
			}
		case flow.EvFlagRaised:
			if event.Actor == "builder" && (wantProposals == 0 || strings.Contains(string(event.Data), `"ask":"answer"`)) {
				flags++
			}
		}
	}
	if claims != 1 || recorded != 1 || renewals != 1 || proposals != wantProposals || flags != wantFlags {
		t.Fatalf("plan claims=%d records=%d resume renewals=%d proposals=%d asks=%d", claims, recorded, renewals, proposals, flags)
	}
	if revision != 0 {
		var board api.Board
		if err := client.Get(t.Context(), "/v1/board", &board); err != nil {
			t.Fatal(err)
		}
		if len(board.Items) != 1 || board.Items[0].ProposalRevision != revision || board.Items[0].ApprovedRevision != 0 || board.Items[0].Status != flow.ItemPlanning || len(board.Slices) != 0 {
			t.Fatalf("resumed proposal not pending at its event revision %d: %+v", revision, board.Items)
		}
	}
}

func assertRemoteRestartSubmitted(t *testing.T, client api.Client, dir, origin string) {
	t.Helper()
	waitFor(t, func() bool {
		var run flow.Run
		return client.Get(t.Context(), "/v1/runs/R1", &run) == nil && run.Closed
	})
	if run := remoteRestartRun(t, client, "R1"); run.ClosedReason != flow.CloseSubmitted {
		t.Fatalf("completed run = %+v", run)
	}
	for name, want := range map[string]string{"submits": "R1\n", "R1.token": "absent"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(data) != want {
			t.Fatalf("%s = %q, %v; want %q", name, data, err, want)
		}
	}
	claims, records, closes, notes := 0, 0, 0, 0
	for _, event := range remoteRestartEvents(t, client) {
		switch event.Type {
		case flow.EvSliceClaimed:
			claims++
			if !strings.Contains(string(event.Data), `"origin":"`+origin+`"`) {
				t.Fatalf("dispatcher origin: %s", event.Data)
			}
		case flow.EvRemoteTaskRecorded:
			records++
		case flow.EvRunClosed:
			closes++
		case flow.EvRunTokenIssued:
			if claims > 0 {
				t.Fatal("run token reissued after claim")
			}
		case flow.EvHeartbeat:
			notes++
			if !strings.Contains(string(event.Data), "resumed polling remote task T1 after service restart") {
				t.Fatalf("unexpected heartbeat: %s", event.Data)
			}
		}
	}
	if claims != 1 || records != 1 || closes != 1 || notes != 1 {
		t.Fatalf("claims=%d records=%d closes=%d notes=%d", claims, records, closes, notes)
	}
}

func TestServeRecoversRemoteRunAfterCrash(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	db, config := filepath.Join(dir, "tracker.db"), filepath.Join(dir, "config.json")
	data := remoteRestartConfig(dir, "config", "1s", "true", 1, nil)
	body, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	writeServeConfig(t, config, string(body))
	argv := helper(t, "metronome", "serve", "--addr", "127.0.0.1:0", "--db", db, "--config", config, "--tick", "1h")
	cmd := exec.Command(argv[0], argv[1:]...)
	started := make(chan string, 1)
	var log runOutputBuffer
	cmd.Stdout, cmd.Stderr = serveOutput{&log, started}, &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	kill := sync.OnceFunc(func() {
		if err := cmd.Process.Kill(); err != nil {
			t.Error(err)
		}
		if err := cmd.Wait(); err == nil {
			t.Error("service did not crash")
		}
	})
	t.Cleanup(kill)
	var client api.Client
	select {
	case address := <-started:
		client = api.Client{BaseURL: address, Actor: "owner"}
	case <-time.After(10 * time.Second):
		t.Fatal(log.String())
	}
	waitFor(t, func() bool { return client.Get(t.Context(), "/v1/board", new(api.Board)) == nil })
	seedRemoteRestart(t, client, 1)
	waitFor(t, func() bool {
		for _, event := range remoteRestartEvents(t, client) {
			if event.Type == flow.EvRemoteTaskRecorded {
				return true
			}
		}
		return false
	})
	kill()
	writeServeConfig(t, filepath.Join(dir, "R1.done"), "")
	client, _, _ = startStoredLoopService(t, db, config, data, cli.Deps{})
	assertRemoteRestartSubmitted(t, client, dir, "config")
}

func TestServeRemoteAdoptionRespectsLowerConcurrency(t *testing.T) {
	dir := t.TempDir()
	db, config := filepath.Join(dir, "tracker.db"), filepath.Join(dir, "config.json")
	client, _, stop := startStoredLoopService(t, db, config, remoteRestartConfig(dir, "config", "10ms", "true", 2, nil), cli.Deps{})
	seedRemoteRestart(t, client, 3)
	waitFor(t, func() bool {
		return fileExists(filepath.Join(dir, "R1.token")) && fileExists(filepath.Join(dir, "R2.token"))
	})
	stop()
	client, _, _ = startStoredLoopService(t, db, config, remoteRestartConfig(dir, "config", "10ms", "true", 1, nil), cli.Deps{})
	waitFor(t, func() bool {
		return strings.HasPrefix(remoteRestartRun(t, client, "R1").LastNote, "resumed") && strings.HasPrefix(remoteRestartRun(t, client, "R2").LastNote, "resumed")
	})
	writeServeConfig(t, filepath.Join(dir, "R1.done"), "")
	waitFor(t, func() bool {
		var run flow.Run
		return client.Get(t.Context(), "/v1/runs/R1", &run) == nil && run.Closed
	})
	if data, err := os.ReadFile(filepath.Join(dir, "submits")); err != nil || len(strings.Fields(string(data))) != 2 {
		t.Fatalf("claimed with one adopted run still running: %q, %v", data, err)
	}
	writeServeConfig(t, filepath.Join(dir, "R2.done"), "")
	waitFor(t, func() bool { return fileExists(filepath.Join(dir, "R3.token")) })
	writeServeConfig(t, filepath.Join(dir, "R3.done"), "")
	waitFor(t, func() bool { return remoteRestartRun(t, client, "R3").Closed })
	for _, id := range []string{"R1", "R2", "R3"} {
		if run := remoteRestartRun(t, client, id); run.ClosedReason != flow.CloseSubmitted {
			t.Fatalf("run = %+v", run)
		}
	}
}

func TestServeRemoteStoredDefinitionChangeBeforeShutdown(t *testing.T) {
	for _, operation := range []string{"replace", "remove"} {
		t.Run(operation, func(t *testing.T) {
			dir := t.TempDir()
			db, config := filepath.Join(dir, "tracker.db"), filepath.Join(dir, "config.json")
			data := remoteRestartConfig(dir, "stored", "10ms", "true", 1, nil)
			writeServeConfig(t, filepath.Join(dir, "block"), "")
			var hold atomic.Bool
			held := make(chan struct{})
			t.Cleanup(cli.SetBeforeStoredReconcileHook(func(ctx context.Context) {
				if hold.Load() {
					close(held)
					<-ctx.Done()
				}
			}))
			client, _, stop := startStoredLoopService(t, db, config, data, cli.Deps{})
			seedRemoteRestart(t, client, 1)
			runLoopCLI(t, client, 0, "dispatcher", "add", "default", "build", "--command", "worker", "--runner", "builder", "--remote", "--poll", "10ms", "--idle", "5ms", "--max-idle", "10ms")
			waitFor(t, func() bool { return fileExists(filepath.Join(dir, "status-blocked")) })
			hold.Store(true)
			path := "/v1/workstreams/default/dispatchers/build"
			var body any = flow.DispatcherPatch{Assigned: new(true)}
			if operation == "remove" {
				path += "/remove"
				body = struct{}{}
			}
			var result flow.Result
			if err := client.Post(t.Context(), path, "change", body, &result); err != nil {
				t.Fatal(err)
			}
			select {
			case <-held:
			case <-time.After(10 * time.Second):
				t.Fatal("reconcile did not reach the hold")
			}
			if operation == "replace" {
				if len(result.Events) != 1 || result.Events[0].Type != flow.EvDispatcherUpdatePending {
					t.Fatalf("change = %+v", result)
				}
				runLoopCLI(t, client, 0, "dispatcher", "set", "default", "build", "--link-template", "https://example.com/pending/{task}")
				stop()
				hold.Store(false)
				client, log, _ := startStoredLoopService(t, db, config, data, cli.Deps{})
				waitFor(t, func() bool { return strings.Contains(log.String(), "resumed polling") })
				var board api.Board
				if err := client.Get(t.Context(), "/v1/board", &board); err != nil || len(board.Runs) != 1 || board.Runs[0].RemoteURL != "https://example.com/pending/T1" {
					t.Fatalf("pending template lost on restart: %+v %v", board.Runs, err)
				}
				var defs []api.DispatcherView
				if err := client.Get(t.Context(), "/v1/workstreams/default/dispatchers", &defs); err != nil || len(defs) != 1 || defs[0].Pending == nil || !defs[0].Pending.Spec.Assigned || defs[0].Pending.Spec.LinkTemplate != "https://example.com/pending/{task}" {
					t.Fatalf("pending update lost on restart: %+v %v", defs, err)
				}
				raw, err := os.ReadFile(filepath.Join(dir, "submits"))
				if err != nil || string(raw) != "R1\n" {
					t.Fatalf("pending restart duplicated submission: %q %v", raw, err)
				}
				if run := remoteRestartRun(t, client, "R1"); run.Closed {
					t.Fatalf("pending run closed on restart: %+v", run)
				}
				return
			}
			if len(result.Events) != 2 || result.Events[1].Type != flow.EvRunClosed || !strings.Contains(string(result.Events[1].Data), "remote task T1") {
				t.Fatalf("change result = %+v", result)
			}
			stop()
			hold.Store(false)
			client, log, _ := startStoredLoopService(t, db, config, data, cli.Deps{})
			if run := remoteRestartRun(t, client, "R1"); run.ClosedReason != flow.CloseReleased || !strings.Contains(run.LastNote, "remote task T1") {
				t.Fatalf("released run = %+v", run)
			}
			if strings.Contains(log.String(), "resumed polling") {
				t.Fatal(log.String())
			}
		})
	}
}

func TestServeRemoteDoesNotAdoptDifferentDispatcher(t *testing.T) {
	for _, mismatch := range []string{"actor", "origin", "local", "plan"} {
		t.Run(mismatch, func(t *testing.T) {
			dir := t.TempDir()
			db, config := filepath.Join(dir, "tracker.db"), filepath.Join(dir, "config.json")
			origin := "config"
			if mismatch == "origin" {
				origin = "stored"
			}
			client, _, stop := startStoredLoopService(t, db, config, remoteRestartConfig(dir, origin, "10ms", "true", 1, nil), cli.Deps{})
			seedRemoteRestart(t, client, 1)
			if origin == "stored" {
				runLoopCLI(t, client, 0, "dispatcher", "add", "default", "build", "--command", "worker", "--runner", "builder", "--remote", "--poll", "10ms", "--idle", "5ms", "--max-idle", "10ms")
			}
			waitFor(t, func() bool { return fileExists(filepath.Join(dir, "R1.token")) })
			stop()
			data := remoteRestartConfig(dir, "config", "10ms", "true", 1, nil)
			dispatcher := data["workstreams"].([]any)[0].(map[string]any)["dispatch"].([]any)[0].(map[string]any)
			switch mismatch {
			case "actor":
				dispatcher["actor"] = "other"
			case "local":
				dispatcher["remote"] = false
				delete(dispatcher, "poll")
			case "plan":
				dispatcher["stage"] = "plan"
			}
			client, log, _ := startStoredLoopService(t, db, config, data, cli.Deps{})
			waitFor(t, func() bool { return strings.Contains(log.String(), "no work (") })
			if run := remoteRestartRun(t, client, "R1"); run.Closed || run.LastNote != "" || strings.Contains(log.String(), "resumed polling") {
				t.Fatalf("mismatched run = %+v\n%s", run, log.String())
			}
		})
	}
}

func TestServeRemoteNonResumableDropsOnShutdown(t *testing.T) {
	for _, value := range []string{"", "false", `"true"`, "1"} {
		t.Run("value="+value, func(t *testing.T) {
			dir := t.TempDir()
			db, config := filepath.Join(dir, "tracker.db"), filepath.Join(dir, "config.json")
			writeServeConfig(t, filepath.Join(dir, "block"), "")
			client, _, stop := startStoredLoopService(t, db, config, remoteRestartConfig(dir, "config", "10ms", value, 1, nil), cli.Deps{})
			seedRemoteRestart(t, client, 1)
			waitFor(t, func() bool { return fileExists(filepath.Join(dir, "status-blocked")) })
			stop()
			client, _, _ = startStoredLoopService(t, db, config, remoteRestartConfig(dir, "stored", "10ms", value, 1, nil), cli.Deps{})
			if run := remoteRestartRun(t, client, "R1"); run.ClosedReason != flow.CloseReleased || !strings.Contains(run.LastNote, "stopped waiting for remote task T1") {
				t.Fatalf("unrecorded run = %+v", run)
			}
			for _, event := range remoteRestartEvents(t, client) {
				if event.Type == flow.EvRemoteTaskRecorded {
					t.Fatal("unrecorded task was persisted")
				}
			}
		})
	}
}

func TestServeRemotePlanNonResumableDropsOnShutdown(t *testing.T) {
	for _, refusal := range []string{"opt-out", "credential-task", "credential-argv", "directory-task", "directory-argv"} {
		t.Run(refusal, func(t *testing.T) {
			dir := t.TempDir()
			db, config := filepath.Join(dir, "tracker.db"), filepath.Join(dir, "config.json")
			data := remotePlanRestartConfig(dir, "")
			ref, private := "T1", ""
			if refusal != "opt-out" {
				status, err := json.Marshal([]string{"sh", "-ec", `
					test "$METRONOME_STAGE" = plan
					if [ -n "${3-}" ]; then private=$3; else private=$METRONOME_TASK; fi
					printf '%s' "$private" > "$1/private-ref"
					: > "$1/status-blocked"
					exec sleep 60`, "sh", dir, refusal})
				if err != nil {
					t.Fatal(err)
				}
				if strings.HasSuffix(refusal, "task") {
					ref = "[REDACTED]"
				}
				remoteRestartDispatcher(data)["command"] = []string{"sh", "-ec", `
					private=$3
					case "$1" in directory-*) private=${METRONOME_BRIEF%/*};; esac
					case "$1" in
						*-task) printf '{"task":"%s","status":%s],"resumable":true}\n' "$private" "$2";;
						*-argv) printf '{"task":"T1","status":%s,"%s"],"resumable":true}\n' "$2" "$private";;
					esac`, "sh", refusal, strings.TrimSuffix(string(status), "]"), "ghp_" + strings.Repeat("a", 36)}
			}
			client, log, stop := startStoredLoopService(t, db, config, data, cli.Deps{})
			seedRemotePlanRestart(t, client)
			if strings.HasPrefix(refusal, "credential-") {
				waitFor(t, func() bool {
					var run flow.Run
					return client.Get(t.Context(), "/v1/runs/R1", &run) == nil && run.Closed
				})
				private = "ghp_" + strings.Repeat("a", 36)
				if fileExists(filepath.Join(dir, "status-blocked")) || strings.Contains(log.String(), private) {
					t.Fatal("credential-bearing task was polled or logged")
				}
				for _, event := range remoteRestartEvents(t, client) {
					if event.Type == flow.EvRemoteTaskRecorded || strings.Contains(string(event.Data), private) {
						t.Fatal("credential-bearing task persisted")
					}
				}
				stop()
				return
			}
			waitFor(t, func() bool { return fileExists(filepath.Join(dir, "status-blocked")) })
			stop()
			if refusal != "opt-out" {
				value, err := os.ReadFile(filepath.Join(dir, "private-ref"))
				private = string(value)
				if err != nil || private == "" || !strings.Contains(log.String(), "remote task is not resumable") {
					t.Fatal("valid submit should poll but refuse persistence")
				}
			}
			client, _, _ = startStoredLoopService(t, db, config, remoteRestartConfig(dir, "stored", "10ms", "true", 1, nil), cli.Deps{})
			run := remoteRestartRun(t, client, "R1")
			if run.ClosedReason != flow.CloseReleased || !strings.Contains(run.LastNote, "stopped waiting for remote task "+ref) {
				t.Fatal("unrecorded planning run did not drop with the expected task reference")
			}
			if private != "" && (strings.Contains(log.String(), private) || strings.Contains(run.LastNote, private)) {
				t.Fatal("refused task data leaked into a diagnostic")
			}
			for _, event := range remoteRestartEvents(t, client) {
				if event.Type == flow.EvRemoteTaskRecorded || (private != "" && strings.Contains(string(event.Data), private)) {
					t.Fatal("refused task data was persisted")
				}
			}
		})
	}
}

func TestServeRemoteRefusedRunDirectoryStaysPrivate(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	for _, location := range []string{"task", "argv", "fallback-task", "fallback-argv"} {
		t.Run(location, func(t *testing.T) {
			dir := t.TempDir()
			db, config := filepath.Join(dir, "tracker.db"), filepath.Join(dir, "config.json")
			data := remoteRestartConfig(dir, "config", "10ms", "true", 1, nil)
			status, err := json.Marshal([]string{"sh", "-ec", `
				actual=${METRONOME_BRIEF%/*}
				case "$2" in fallback-*) actual=/tmp/metronome-run-fixture;; esac
				if [ "${2##*-}" = task ]; then test "$METRONOME_TASK" = "$actual"; else
					test "$METRONOME_TASK" = T1 && test "$3" = "$actual"
				fi
				printf '%s\n' "$actual" > "$1/status-blocked"
				exec sleep 60`, "sh", dir, location})
			if err != nil {
				t.Fatal(err)
			}
			dispatcher := data["workstreams"].([]any)[0].(map[string]any)["dispatch"].([]any)[0].(map[string]any)
			dispatcher["command"] = []string{"sh", "-ec", `
				actual=${METRONOME_BRIEF%/*}
				case "$1" in fallback-*) actual=/tmp/metronome-run-fixture;; esac
				if [ "${1##*-}" = task ]; then
					printf '{"task":"%s","status":%s],"resumable":true}\n' "$actual" "$2"
				else
					printf '{"task":"T1","status":%s,"%s"],"resumable":true}\n' "$2" "$actual"
				fi`, "sh", location, strings.TrimSuffix(string(status), "]")}
			client, log, stop := startStoredLoopService(t, db, config, data, cli.Deps{})
			seedRemoteRestart(t, client, 1)
			var actual string
			waitFor(t, func() bool {
				path, _ := os.ReadFile(filepath.Join(dir, "status-blocked"))
				actual = strings.TrimSpace(string(path))
				return actual != ""
			})
			stop()
			client, _, _ = startStoredLoopService(t, db, config, remoteRestartConfig(dir, "stored", "10ms", "true", 1, nil), cli.Deps{})
			wantRef := "T1"
			if strings.HasSuffix(location, "task") {
				wantRef = "[REDACTED]"
			}
			wantNote := "stopped waiting for remote task " + wantRef
			run := remoteRestartRun(t, client, "R1")
			if run.ClosedReason != flow.CloseReleased || !strings.Contains(run.LastNote, wantNote) || strings.Contains(run.LastNote, actual) {
				t.Errorf("unexpected refused run: %+v", run)
			}
			if output := log.String(); !strings.Contains(output, "remote task is not resumable") || strings.Contains(output, actual) {
				t.Errorf("unexpected service log: %s", output)
			}
			for _, event := range remoteRestartEvents(t, client) {
				if event.Type == flow.EvRemoteTaskRecorded || strings.Contains(string(event.Data), actual) {
					t.Errorf("unexpected event: %+v", event)
				}
			}
		})
	}
}

func TestServeRemoteMissingStatusCommandDoesNotExposeArgv(t *testing.T) {
	dir := t.TempDir()
	db, config := filepath.Join(dir, "tracker.db"), filepath.Join(dir, "config.json")
	const private = "private-status-executable"
	data := remoteRestartConfig(dir, "config", "10ms", "true", 1, []string{filepath.Join(dir, private), "private-status-arg"})
	client, log, _ := startStoredLoopService(t, db, config, data, cli.Deps{})
	seedRemoteRestart(t, client, 1)
	var board api.Board
	waitFor(t, func() bool {
		return client.Get(t.Context(), "/v1/board", &board) == nil && len(board.Loops) == 1 && strings.Contains(board.Loops[0].LastError, "status command could not be started")
	})
	for _, diagnostic := range []string{log.String(), board.Loops[0].LastError, remoteRestartRun(t, client, "R1").LastNote} {
		if !strings.Contains(diagnostic, "status command could not be started") || strings.Contains(diagnostic, "private-status-") {
			t.Fatalf("unexpected diagnostic: %s", diagnostic)
		}
	}
}

func TestServePendingRemoteCrashWithoutRecoveryRecord(t *testing.T) {
	for _, scenario := range []string{"non-resumable", "mid-submit"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			db, config := filepath.Join(dir, "tracker.db"), filepath.Join(dir, "config.json")
			status := []string{"sh", "-ec", `: > "$1/polling"; echo running`, "sh", dir}
			data := remoteRestartConfig(dir, "stored", "5ms", "false", 1, status)
			if scenario == "mid-submit" {
				data["commands"].([]any)[0].(map[string]any)["command"] = []string{"sh", "-ec", `printf '%s\n' "$METRONOME_RUN_ID" >> "$1/submits"
 : > "$1/platform-task"
 while [ ! -f "$1/submit-exit" ]; do sleep 0.01; done
 : > "$1/submit-ended"`, "sh", dir}
			}
			body, err := json.Marshal(data)
			if err != nil {
				t.Fatal(err)
			}
			writeServeConfig(t, config, string(body))
			argv := helper(t, "metronome", "serve", "--addr", "127.0.0.1:0", "--db", db, "--config", config, "--tick", "1h")
			cmd := exec.Command(argv[0], argv[1:]...)
			started := make(chan string, 1)
			var log runOutputBuffer
			cmd.Stdout, cmd.Stderr = serveOutput{&log, started}, &log
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			kill := sync.OnceFunc(func() {
				if err := cmd.Process.Kill(); err != nil {
					t.Error(err)
				}
				if err := cmd.Wait(); err == nil {
					t.Error("service did not crash")
				}
				if scenario == "mid-submit" {
					writeServeConfig(t, filepath.Join(dir, "submit-exit"), "")
					waitFor(t, func() bool { return fileExists(filepath.Join(dir, "submit-ended")) })
				}
			})
			t.Cleanup(kill)
			var client api.Client
			select {
			case address := <-started:
				client = api.Client{BaseURL: address, Actor: "owner"}
			case <-time.After(10 * time.Second):
				t.Fatal(log.String())
			}
			waitFor(t, func() bool { return client.Get(t.Context(), "/v1/board", new(api.Board)) == nil })
			seedRemoteRestart(t, client, 1)
			runLoopCLI(t, client, 0, "dispatcher", "add", "default", "build", "--command", "worker", "--runner", "builder", "--remote", "--poll", "5ms", "--idle", "5ms", "--max-idle", "10ms")
			marker := "polling"
			if scenario == "mid-submit" {
				marker = "platform-task"
			}
			waitFor(t, func() bool { return fileExists(filepath.Join(dir, marker)) })
			runLoopCLI(t, client, 0, "dispatcher", "set", "default", "build", "--runner", "next")
			var original []api.DispatcherView
			if err := client.Get(t.Context(), "/v1/workstreams/default/dispatchers", &original); err != nil {
				t.Fatal(err)
			}
			revision := original[0].Revision
			before := remoteRestartRun(t, client, "R1")
			if before.Closed || before.RemoteTask != "" || !time.Now().Before(before.LeaseUntil) {
				t.Fatalf("expected live lease without a recovery record: %+v", before)
			}
			for _, ev := range remoteRestartEvents(t, client) {
				if ev.Type == flow.EvRunClosed || ev.Type == flow.EvRemoteTaskRecorded {
					t.Fatalf("unexpected pre-crash event: %s", ev.Type)
				}
			}
			kill()
			storage, err := store.OpenSQLite(t.Context(), db)
			if err != nil {
				t.Fatal(err)
			}
			lease, _ := json.Marshal(map[string]any{"run_id": "R1", "lease_until": time.Now().Add(-time.Second)})
			_, err = storage.Append(t.Context(), []flow.Event{{ID: "crash-expiry-fixture", Type: flow.EvHeartbeat, Actor: "builder", At: time.Now(), Data: lease}})
			if err == nil {
				var events []flow.Event
				events, err = storage.Load(t.Context())
				for _, ev := range events {
					if ev.Type == flow.EvRunClosed || ev.Type == flow.EvRemoteTaskRecorded {
						t.Errorf("lease fixture synthesized closure or recovery before restart: %s", ev.Type)
					}
				}
			}
			if closeErr := storage.Close(); closeErr != nil {
				t.Fatal(closeErr)
			}
			if err != nil {
				t.Fatal(err)
			}
			client, restartedLog, _ := startStoredLoopService(t, db, config, data, cli.Deps{})
			t.Cleanup(func() {
				if t.Failed() {
					t.Log(log.String(), restartedLog.String())
				}
			})
			runLoopCLI(t, client, 0, "tick")
			waitFor(t, func() bool { return remoteRestartRun(t, client, "R1").Closed })
			run := remoteRestartRun(t, client, "R1")
			if run.ClosedReason != flow.CloseLeaseExpired {
				t.Fatalf("crash recovery: %+v", run)
			}
			var board api.Board
			if err := client.Get(t.Context(), "/v1/board", &board); err != nil {
				t.Fatal(err)
			}
			found := false
			for _, f := range board.Flags {
				if f.UnconfirmedRemote != nil && !f.Closed && f.Ask == flow.AskVerify && f.UnconfirmedRemote.RunID == "R1" && f.UnconfirmedRemote.Task == "" {
					found = true
				}
			}
			if !found {
				t.Fatalf("no durable unknown-task hold: %+v", board.Flags)
			}
			var result flow.Result
			err = client.Post(t.Context(), "/v1/claims", "", api.ClaimRequest{RunnerID: "other", SliceID: "I1.1"}, &result)
			if flow.CodeOf(err) != flow.CodeConflict {
				t.Fatalf("crashed task reclaimed: %v %+v", err, result)
			}
			var defs []api.DispatcherView
			waitFor(t, func() bool {
				return client.Get(t.Context(), "/v1/workstreams/default/dispatchers", &defs) == nil && len(defs) == 1 && defs[0].Pending == nil
			})
			if defs[0].Runner != "next" || defs[0].Revision == revision {
				t.Fatalf("not promoted: %+v", defs)
			}
			submits, err := os.ReadFile(filepath.Join(dir, "submits"))
			if err != nil || string(submits) != "R1\n" {
				t.Fatalf("duplicate submit after crash: %q %v", submits, err)
			}
			claims, records, closes := 0, 0, 0
			for _, ev := range remoteRestartEvents(t, client) {
				switch ev.Type {
				case flow.EvSliceClaimed:
					claims++
				case flow.EvRemoteTaskRecorded:
					records++
				case flow.EvRunClosed:
					closes++
				}
			}
			if claims != 1 || records != 0 || closes != 1 {
				t.Fatalf("claims=%d records=%d closes=%d", claims, records, closes)
			}
			if strings.Contains(restartedLog.String(), "resumed polling") {
				t.Fatal("unrecorded task adopted")
			}
		})
	}
}
