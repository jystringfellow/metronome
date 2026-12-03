package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

const flakeJobName = "test (macos-latest)"
const flakeWorkflow = ".github/workflows/ci.yml"

func flakeTime(second int) time.Time {
	return time.Date(2026, 12, 1, 12, 0, second, 0, time.UTC)
}

func testFlakeRun(id, sha, attempts int) flakeRun {
	return flakeRun{ID: int64(id), Name: "ci", Path: flakeWorkflow, HeadSHA: fmt.Sprintf("%040x", sha), Attempt: attempts, URL: fmt.Sprintf("https://example.com/acme/app/actions/runs/%d", id)}
}

func testFlakeJob(run, attempt, second int, conclusion string) flakeJob {
	return flakeJob{ID: int64(run*100 + attempt), Name: flakeJobName, Status: "completed", Conclusion: conclusion, Attempt: attempt, CompletedAt: flakeTime(second)}
}

func testFlakeJobs(run int, conclusions ...string) []flakeJob {
	var jobs []flakeJob
	for index, conclusion := range conclusions {
		if conclusion != "" {
			jobs = append(jobs, testFlakeJob(run, index+1, index+1, conclusion))
		}
	}
	return jobs
}

func flakeJSON(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(data)
}

func flakePage(field string, count int, rows any) string {
	return flakeJSON(map[string]any{"total_count": count, field: rows})
}

type flakeFake struct {
	t     *testing.T
	runs  []flakeRun
	jobs  map[int][]flakeJob
	data  map[string]string
	fails map[string]error
	calls [][]string
}

const flakeEndpoint = "repos/acme/app"
const flakeCreateResponse = `{"number":12,"node_id":"issue","html_url":"https://example.com/acme/app/issues/12","labels":[{"name":"metronome"}],"assignees":[{"login":"pat"}]}`

func newFlakeFake(t *testing.T) *flakeFake {
	fake := &flakeFake{t: t, data: map[string]string{}, fails: map[string]error{}, jobs: map[int][]flakeJob{}}
	for _, id := range []int{1, 2} {
		fake.runs = append(fake.runs, testFlakeRun(id, id, 2))
		copied := testFlakeJob(id, 1, 1, "success")
		copied.Name = "untouched"
		copiedAgain := copied
		copiedAgain.Attempt = 2
		fake.jobs[id] = append(testFlakeJobs(id, "failure", "success"), copied, copiedAgain)
	}
	return fake
}

func (f *flakeFake) run(_ context.Context, args ...string) ([]byte, error) {
	f.calls = append(f.calls, slices.Clone(args))
	var key, fallback string
	switch {
	case args[1] == "graphql":
		switch args[3] {
		case "query=" + flakeProjectQuery:
			key, fallback = "project", `{"data":{"repositoryOwner":{"projectV2":{"id":"board"}}}}`
		case "query=" + addFollowUpMutation:
			key, fallback = "add", `{"data":{"addProjectV2ItemById":{"item":{"id":"item"}}}}`
			if !slices.Equal(args[4:], []string{"-f", "project=board", "-f", "content=issue"}) {
				f.t.Fatalf("bad project add: %q", args)
			}
		default:
			f.t.Fatalf("unexpected GraphQL call: %q", args)
		}
	case args[1] == "--paginate":
		switch {
		case strings.HasPrefix(args[2], flakeEndpoint+"/actions/runs?"):
			key, fallback = "runs", flakePage("workflow_runs", len(f.runs), f.runs)
		case strings.HasSuffix(args[2], "/jobs?filter=all&per_page=100"):
			var id int
			if _, err := fmt.Sscanf(args[2], flakeEndpoint+"/actions/runs/%d/jobs", &id); err != nil {
				f.t.Fatal(err)
			}
			key, fallback = fmt.Sprintf("jobs%d", id), flakePage("jobs", len(f.jobs[id]), f.jobs[id])
		case strings.HasSuffix(args[2], "state=all"):
			key, fallback = "issues", `[]`
		default:
			f.t.Fatalf("unexpected pagination: %q", args)
		}
	case len(args) >= 4 && slices.Equal(args[1:4], []string{"-X", "POST", flakeEndpoint + "/issues"}):
		key, fallback = "create", flakeCreateResponse
	case args[1] == flakeEndpoint+"/labels/metronome":
		key = "label"
	case args[1] == flakeEndpoint+"/assignees/pat":
		key = "assignee"
	case len(args) == 3 && args[1] == "--allow-escape-sequences" && strings.HasSuffix(args[2], "/logs"):
		key = strings.TrimPrefix(args[2], flakeEndpoint+"/actions/jobs/")
	default:
		f.t.Fatalf("unexpected call: %q", args)
	}
	if err := f.fails[key]; err != nil {
		return nil, err
	}
	if data, ok := f.data[key]; ok {
		return []byte(data), nil
	}
	return []byte(fallback), nil
}

func (f *flakeFake) file(change func(*FlakeOptions)) (FlakeReport, error) {
	opts := FlakeOptions{Repo: "acme/app", Assignee: "pat", MinFlips: 2, Since: flakeTime(0).AddDate(0, 0, -7), Exclude: []string{"release"}}
	if change != nil {
		change(&opts)
	}
	return (GH{Run: f.run}).FileFlakes(context.Background(), opts)
}

func (f *flakeFake) posts() [][]string {
	var posts [][]string
	for _, call := range f.calls {
		if call[1] == "-X" && call[2] == "POST" {
			posts = append(posts, call)
		}
	}
	return posts
}

func (f *flakeFake) requireNoWrites() {
	f.t.Helper()
	for _, call := range f.calls {
		if call[1] == "-X" || strings.Contains(strings.Join(call, " "), "query=mutation") {
			f.t.Fatalf("unexpected write: %q", call)
		}
	}
}

func (f *flakeFake) body() string {
	f.t.Helper()
	posts := f.posts()
	if len(posts) != 1 {
		f.t.Fatalf("wanted one POST, got %d", len(posts))
	}
	for _, arg := range posts[0] {
		if body, ok := strings.CutPrefix(arg, "body="); ok {
			return body
		}
	}
	f.t.Fatal("missing body")
	return ""
}

func TestFileFlakesUsesAllAttemptsAndReadsBeforeWriting(t *testing.T) {
	fake := newFlakeFake(t)
	fake.data["runs"] = flakePage("workflow_runs", 2, fake.runs[:1]) + "\n" + flakePage("workflow_runs", 2, fake.runs[1:])
	fake.data["jobs1"] = flakePage("jobs", 4, fake.jobs[1][:1]) + flakePage("jobs", 4, fake.jobs[1][1:])
	fake.data["101/logs"] = "--- FAIL: TestA (0.01s)\n    --- FAIL: TestA/sub (0.00s)"
	fake.fails["201/logs"] = errors.New("log download blocked")
	report, err := fake.file(nil)
	if err != nil || len(report.Filed) != 1 || report.Filed[0].Commits != 2 {
		t.Fatal(report, err)
	}
	key := flakeKey(flakeWorkflow, flakeJobName)
	const intro = "Suspected flaky check `ci` / `test (macos-latest)`: a failed attempt passed on rerun of the same commit on 2 commits since 2026-11-24. Failing tests: `TestA`, `TestA/sub`."
	want := intro + `

Evidence:
- Commit 0000000000000000000000000000000000000002, run 2 attempt 1 failed, attempt 2 passed at 2026-12-01T12:00:02Z: https://example.com/acme/app/actions/runs/2/attempts/1 — failing tests unknown (log unavailable)
- Commit 0000000000000000000000000000000000000001, run 1 attempt 1 failed, attempt 2 passed at 2026-12-01T12:00:02Z: https://example.com/acme/app/actions/runs/1/attempts/1 — failing tests: ` + "`TestA`, `TestA/sub`" + `

<!-- metronome:flake ` + key + ` -->`
	if body := fake.body(); body != want || filedFlakeIntent(body) != intro {
		t.Fatalf("body:\n%s", body)
	}
	if !slices.Equal(fake.calls[len(fake.calls)-1], []string{"api", "-X", "POST", flakeEndpoint + "/issues", "-f", "title=Flaky check: ci / test (macos-latest)", "-f", "body=" + want, "-f", "labels[]=metronome", "-f", "assignees[]=pat"}) {
		t.Fatal(fake.calls)
	}
	for _, call := range fake.calls {
		if call[1] == "graphql" {
			t.Fatal(call)
		}
	}
}

func TestFlakeNamesStripEscapeSequences(t *testing.T) {
	const log = "2026-12-01T12:00:00.0000000Z \x1b[31m--- FAIL: TestA (0.01s)\x1b[0m\n" +
		"\x1b]8;;https://example.com\x07--- FAIL: TestB (0s)\x1b]8;;\x07\n" +
		"\u009b1m--- FAIL: TestC\u0085 (0s)\u009dtitle\u009c\n" +
		"\x1b]0;title\r\n--- FAIL: TestD (0s)\n" +
		"x --- FAIL: TestNotAnchored (0s)\n--- FAIL: TestNoDuration\n"
	if names := flakeNames([]byte(log)); !slices.Equal(names, []string{"TestA", "TestB", "TestC", "TestD"}) {
		t.Fatal(names)
	}
	fake := newFlakeFake(t)
	fake.data["101/logs"] = log
	if _, err := fake.file(nil); err != nil {
		t.Fatal(err)
	}
	if body := fake.body(); !strings.Contains(body, "— failing tests: `TestA`, `TestB`, `TestC`, `TestD`\n") {
		t.Fatal(body)
	}
}

func TestFileFlakesPreservesTruncatedCheckNames(t *testing.T) {
	for _, test := range []struct {
		name, workflow, job, want string
	}{
		{"workflow", "my workflow " + strings.Repeat("a", 470), flakeJobName, "Suspected flaky check `my workflow`…"},
		{"workflow without spaces", strings.Repeat("界", 500), flakeJobName, "Suspected flaky check `" + strings.Repeat("界", 475) + "`…"},
		{"job", "ci", "my job " + strings.Repeat("界", 462) + " next", "Suspected flaky check `ci` / `my job " + strings.Repeat("界", 461) + "`…"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := newFlakeFake(t)
			for index := range fake.runs {
				fake.runs[index].Name = test.workflow
				for job := range fake.jobs[index+1][:2] {
					fake.jobs[index+1][job].Name = test.job
				}
			}
			if _, err := fake.file(nil); err != nil {
				t.Fatal(err)
			}
			body := fake.body()
			if intent := filedFlakeIntent(body); intent != test.want || len([]rune(intent)) > 500 {
				t.Fatalf("got intent %q, want %q", intent, test.want)
			}
			for _, line := range strings.Split(body, "\n") {
				if strings.Count(line, "`")%2 != 0 {
					t.Fatal("unbalanced code span:", line)
				}
			}
		})
	}
}

func TestFileFlakesCapsFilingPerRound(t *testing.T) {
	fake := newFlakeFake(t)
	fake.runs = append(fake.runs, testFlakeRun(3, 3, 2))
	clear(fake.jobs)
	var keys []string
	names := map[string]string{}
	for index := range 7 {
		name := fmt.Sprintf("job %d", index)
		key := flakeKey(flakeWorkflow, name)
		keys = append(keys, key)
		names[key] = name
	}
	slices.Sort(keys)
	keys = append(slices.Clone(keys[6:]), keys[:6]...)
	logKeys := map[string]string{}
	for index, key := range keys {
		runs := 2
		if index == 0 {
			runs++
		}
		for run := 1; run <= runs; run++ {
			failed, passed := testFlakeJob(run, 1, 1, "failure"), testFlakeJob(run, 2, 2, "success")
			failed.Name, passed.Name = names[key], names[key]
			failed.ID, passed.ID = failed.ID+int64(index*1000), passed.ID+int64(index*1000)
			fake.jobs[run] = append(fake.jobs[run], failed, passed)
			logKeys[fmt.Sprintf("%s/actions/jobs/%d/logs", flakeEndpoint, failed.ID)] = key
		}
	}
	report, err := fake.file(nil)
	posts := fake.posts()
	if err != nil || len(report.Filed) != 5 || len(posts) != 5 || len(report.Notes) != 2 {
		t.Fatal(report, err)
	}
	for index, issue := range report.Filed {
		wantCommits := 2
		if index == 0 {
			wantCommits = 3
		}
		if issue.Key != keys[index] || issue.Commits != wantCommits || !slices.Contains(posts[index], "title="+issue.Title) {
			t.Fatal(index, issue)
		}
	}
	for index, key := range keys[5:] {
		if !strings.Contains(report.Notes[index], "Flaky check: ci / "+names[key]+" ("+key+") held back") {
			t.Fatal(report.Notes)
		}
	}
	posted, logs := false, 0
	for _, call := range fake.calls {
		if call[1] == "-X" && call[2] == "POST" {
			posted = true
			continue
		}
		if posted {
			t.Fatal("read after POST:", call)
		}
		if call[1] == "--allow-escape-sequences" {
			logs++
			if !slices.Contains(keys[:5], logKeys[call[2]]) {
				t.Fatal("read log for a held check:", call)
			}
		}
	}
	if logs != 11 {
		t.Fatalf("read %d logs, want 11", logs)
	}
}

func TestFileFlakesIgnoresNonTransitions(t *testing.T) {
	for _, test := range []struct {
		name string
		jobs []flakeJob
		min  int
	}{
		{"one commit", testFlakeJobs(1, "failure", "success"), 2},
		{"older success", []flakeJob{testFlakeJob(1, 1, 2, "failure"), testFlakeJob(1, 2, 1, "success")}, 1},
		{"equal success", []flakeJob{testFlakeJob(1, 1, 2, "failure"), testFlakeJob(1, 2, 2, "success")}, 1},
		{"unrelated conclusions", testFlakeJobs(1, "cancelled", "skipped", "neutral", "action_required", "success"), 1},
		{"missing attempt", testFlakeJobs(1, "failure", ""), 1},
		{"copied green", []flakeJob{testFlakeJob(1, 1, 1, "success"), testFlakeJob(1, 2, 1, "success")}, 1},
		{"repeated green", testFlakeJobs(1, "success", "success"), 1},
		{"three on one commit", testFlakeJobs(1, "failure", "success", "timed_out", "success", "failure", "success"), 2},
		{"duplicate job", append(testFlakeJobs(1, "failure", "success"), testFlakeJob(1, 2, 3, "success")), 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := newFlakeFake(t)
			fake.runs = []flakeRun{testFlakeRun(1, 1, 6)}
			fake.jobs[1] = test.jobs
			report, err := fake.file(func(opts *FlakeOptions) { opts.MinFlips = test.min })
			if err != nil || len(report.Filed) != 0 || (test.name == "duplicate job" && !strings.Contains(strings.Join(report.Notes, "\n"), "more than one job named")) {
				t.Fatal(report, err)
			}
			fake.requireNoWrites()
		})
	}
	t.Run("different runs on the same SHA", func(t *testing.T) {
		fake := newFlakeFake(t)
		fake.runs[1].HeadSHA = fake.runs[0].HeadSHA
		fake.jobs[1] = testFlakeJobs(1, "failure", "")
		fake.jobs[2] = testFlakeJobs(2, "", "success")
		if _, err := fake.file(func(opts *FlakeOptions) { opts.MinFlips = 1 }); err != nil {
			t.Fatal(err)
		}
		fake.requireNoWrites()
	})
}

func TestFileFlakeRecurrences(t *testing.T) {
	marker := "<!-- metronome:flake " + flakeKey(flakeWorkflow, flakeJobName) + " -->"
	closed := func(number, second int) flakeIssue {
		return flakeIssue{Number: number, State: "closed", ClosedAt: flakeTime(second), Body: marker}
	}
	pull := json.RawMessage(`{}`)
	for _, test := range []struct {
		name         string
		conclusions  []string
		issues       []flakeIssue
		wantPrevious string
		open         bool
	}{
		{"cutoff before SHA dedup", []string{"failure", "success", "timed_out", "success"}, []flakeIssue{closed(4, 3), closed(8, 1)}, "acme/app#4", false},
		{"second green is not a transition", []string{"failure", "success", "success"}, []flakeIssue{closed(4, 2)}, "", false},
		{"exactly closed_at", []string{"failure", "success"}, []flakeIssue{closed(4, 2)}, "", false},
		{"one second after", []string{"failure", "success"}, []flakeIssue{closed(4, 1)}, "acme/app#4", false},
		{"open marked issue", []string{"failure", "success"}, []flakeIssue{{Number: 4, State: "open", Body: marker}}, "", true},
		{"ignore marked pull request", []string{"failure", "success"}, []flakeIssue{{Number: 4, State: "open", Body: marker, PullRequest: &pull}}, "file", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := newFlakeFake(t)
			fake.runs[0].Attempt = len(test.conclusions)
			fake.jobs[1] = testFlakeJobs(1, test.conclusions...)
			fake.jobs[2] = []flakeJob{testFlakeJob(2, 1, 4, "failure"), testFlakeJob(2, 2, 5, "success")}
			fake.data["issues"] = "[]\n" + flakeJSON(test.issues)
			fake.fails["201/logs"] = errors.New("unavailable")
			report, err := fake.file(nil)
			if err != nil {
				t.Fatal(err)
			}
			if test.wantPrevious == "" {
				fake.requireNoWrites()
				if test.open && !strings.Contains(strings.Join(report.Notes, "\n"), "acme/app#4 is open") {
					t.Fatal(report)
				}
				return
			}
			body := fake.body()
			if len(report.Filed) != 1 || report.Filed[0].Commits != 2 || filedFlakeIntent(body) == "" || !strings.Contains(body, "no --- FAIL: lines in the log") {
				t.Fatal(report, body)
			}
			if test.wantPrevious != "file" && !strings.Contains(body, "Previously filed as "+test.wantPrevious+".") {
				t.Fatal(body)
			}
		})
	}
}

func TestFileFlakesFailsClosedBeforeWriting(t *testing.T) {
	marker := "<!-- metronome:flake " + flakeKey(flakeWorkflow, flakeJobName) + " -->"
	for _, test := range []struct{ endpoint, data, failure, want string }{
		{"label", "", "gh: Not Found (HTTP 404)", "label metronome"},
		{"assignee", "", "gh: Not Found (HTTP 404)", "pat cannot be assigned"},
		{"project", `{"errors":[{"message":"denied"}]}`, "", "project acme/3"},
		{"project", `{"data":{"repositoryOwner":{"projectV2":null}}}`, "", "project acme/3"},
		{"project", `{"data":{"repositoryOwner":{"projectV2":{"id":""}}}}`, "", "project acme/3"},
		{"runs", `{"total_count":1000,"workflow_runs":[]}`, "", "narrow --days"},
		{"runs", `{"total_count":1,"workflow_runs":[]}`, "", "expected 1"},
		{"runs", `{"total_count":0,"workflow_runs":[]} {"total_count":1,"workflow_runs":[]}`, "", "total_count changed"},
		{"runs", `{"total_count":0,"workflow_runs":[]} {`, "", "list workflow runs"},
		{"jobs2", `{"total_count":0,"jobs":[]} {`, "", "list jobs for run 2"},
		{"jobs2", `{"total_count":0,"jobs":[]} {"total_count":1,"jobs":[]}`, "", "total_count changed"},
		{"jobs2", `{"total_count":1,"jobs":[]}`, "", "expected 1"},
		{"issues", "", "denied", "list existing flaky issues"},
		{"issues", `[] [`, "", "list existing flaky issues"},
		{"issues", `[] null`, "", "null issue page"},
		{"issues", `[{}]`, "", "missing issue number"},
		{"issues", flakeJSON([]flakeIssue{{Number: 4, State: "closed", Body: marker}}), "", "missing closed_at"},
	} {
		t.Run(test.endpoint+"/"+test.want, func(t *testing.T) {
			fake := newFlakeFake(t)
			fake.data[test.endpoint] = test.data
			if test.failure != "" {
				fake.fails[test.endpoint] = errors.New(test.failure)
			}
			_, err := fake.file(func(opts *FlakeOptions) { opts.Project = &Project{Owner: "acme", Number: 3} })
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatal(err)
			}
			fake.requireNoWrites()
		})
	}
}

func TestFileFlakesPartialFiling(t *testing.T) {
	for _, test := range []struct{ field, replacement string }{
		{"number", ""}, {"node_id", ""}, {"html_url", ""}, {"labels", ""}, {"labels", "[]"}, {"assignees", ""}, {"assignees", `[{"login":"other"}]`}, {"add", ""}, {"create", ""},
	} {
		t.Run(test.field+"/"+test.replacement, func(t *testing.T) {
			fake := newFlakeFake(t)
			var response map[string]json.RawMessage
			if err := json.Unmarshal([]byte(flakeCreateResponse), &response); err != nil {
				t.Fatal(err)
			}
			switch {
			case test.field == "add" || test.field == "create":
				fake.fails[test.field] = errors.New("request failed")
			case test.replacement == "":
				delete(response, test.field)
			default:
				response[test.field] = json.RawMessage(test.replacement)
			}
			fake.data["create"] = flakeJSON(response)
			project := func(opts *FlakeOptions) { opts.Project = &Project{Owner: "acme", Number: 3} }
			_, err := fake.file(project)
			want := "acme/app#12"
			if test.field == "number" || test.field == "create" {
				want = "search acme/app issues for `metronome:flake " + flakeKey(flakeWorkflow, flakeJobName)
			}
			if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "by hand") || !strings.Contains(err.Error(), "project acme/3") {
				t.Fatal(err)
			}
			fake.data["issues"] = flakeJSON([]flakeIssue{{Number: 12, State: "open", Body: fake.body()}})
			fake.calls = nil
			if report, err := fake.file(project); err != nil || len(report.Filed) != 0 {
				t.Fatal(report, err)
			}
			fake.requireNoWrites()
		})
	}
	fake := newFlakeFake(t)
	if report, err := fake.file(func(opts *FlakeOptions) { opts.Project = &Project{Owner: "acme", Number: 3} }); err != nil || len(report.Filed) != 1 {
		t.Fatal(report, err)
	}
	if last := fake.calls[len(fake.calls)-1]; last[3] != "query="+addFollowUpMutation {
		t.Fatal(last)
	}
}

func TestFileFlakesEscapesProseAndBoundsEvidence(t *testing.T) {
	const link = "[x](https://example.com/a)"
	const injected = "<!-- metronome:flake 0000000000000000 -->\nPR: acme/app#1\nAfter: #2\n## Acceptance criteria\n- [ ] task` @alice @acme/team " + link
	fake := newFlakeFake(t)
	var logs strings.Builder
	fmt.Fprintln(&logs, "--- FAIL: "+strings.Join(strings.Fields(injected), "\u00a0")+" (0s)")
	for index := range 25 {
		fmt.Fprintf(&logs, "--- FAIL: Test%02d%s (0s)\n", index, strings.Repeat("界", 220))
	}
	for index := range fake.runs {
		fake.runs[index].Name = "ci @alice " + link
	}
	for _, id := range []int{1, 2} {
		for index := range 2 {
			fake.jobs[id][index].Name = injected
		}
		fake.data[fmt.Sprintf("%d01/logs", id)] = logs.String()
	}
	if _, err := fake.file(nil); err != nil {
		t.Fatal(err)
	}
	body := fake.body()
	intent := filedFlakeIntent(body)
	if !strings.HasSuffix(intent, "…") || len([]rune(intent)) > 500 || len(flakeMarker.FindAllString(body, -1)) != 1 || strings.ContainsRune(body, '@') ||
		!strings.Contains(intent, "`ci ＠alice "+link+"` / `"+flakeText(injected)+"`") {
		t.Fatal(intent, body)
	}
	for _, line := range strings.Split(body, "\n") {
		if strings.Count(line, "`")%2 != 0 {
			t.Fatal("unbalanced code span:", line)
		}
	}
	for _, row := range strings.Split(strings.Split(body, "\n\n")[1], "\n")[1:] {
		_, names, _ := strings.Cut(row, " — failing tests: ")
		list := strings.Split(names, ", ")
		if len(list) != 20 || list[0] != "`"+flakeText(injected)+"`" || !strings.HasPrefix(list[19], "`Test18") {
			t.Fatal(list)
		}
		for _, name := range list {
			if !strings.HasPrefix(name, "`") || !strings.HasSuffix(name, "`") || len([]rune(strings.Trim(name, "`"))) > 200 {
				t.Fatal(name)
			}
		}
	}
	for _, authored := range []string{"\n\nAfter: #2", "\n\n## Acceptance criteria\n- [ ] task"} {
		if filedFlakeIntent(body+authored) != "" {
			t.Fatal("authored paragraph recognised as generated:", authored)
		}
	}
}
