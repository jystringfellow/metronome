package github

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

type FlakeOptions struct {
	Repo, Assignee string
	Project        *Project
	MinFlips       int
	Since          time.Time
	Exclude        []string
}

type FiledFlake struct {
	Key, Title, URL string
	Number, Commits int
}

type FlakeReport struct {
	Filed []FiledFlake
	Notes []string
}

type flakeRun struct {
	ID         int64
	Name, Path string
	HeadSHA    string `json:"head_sha"`
	Attempt    int    `json:"run_attempt"`
	URL        string `json:"html_url"`
}

type flakeJob struct {
	ID                       int64
	Name, Status, Conclusion string
	Attempt                  int       `json:"run_attempt"`
	CompletedAt              time.Time `json:"completed_at"`
}

type flakeTransition struct {
	run           flakeRun
	failure, pass flakeJob
}

type flakeIssue struct {
	Number      int
	State, Body string
	ClosedAt    time.Time        `json:"closed_at"`
	PullRequest *json.RawMessage `json:"pull_request"`
}

type flakeHistory struct {
	open   int
	closed flakeIssue
}

type flakeCandidate struct {
	key, title string
	evidence   []flakeTransition
	previous   int
}

const (
	flakeFileLimit   = 5
	flakeIntroPrefix = "Suspected flaky check"
)

var (
	flakeMarker          = regexp.MustCompile(`<!--\s*metronome:flake\s+([0-9a-f]{16})\s*-->`)
	flakeMarkerParagraph = regexp.MustCompile("^" + flakeMarker.String() + "$")
	flakeIntro           = regexp.MustCompile("^" + flakeIntroPrefix + " .+$")
	flakeRow             = regexp.MustCompile(`^- Commit [0-9a-f]{40}(?:[0-9a-f]{24})?, run [0-9]+ attempt [0-9]+ failed, attempt [0-9]+ passed at [0-9TZ:+-]+: \S.* — (?:failing tests: .+|no --- FAIL: lines in the log|failing tests unknown \(log unavailable\))$`)
	flakeMore            = regexp.MustCompile(`^- and [1-9][0-9]* more commits$`)
	flakePrevious        = regexp.MustCompile(`^Previously filed as [^\s]+#[1-9][0-9]*\.$`)
	flakeTest            = regexp.MustCompile(`(?m)^(?:\d{4}-\d\d-\d\dT[0-9:.]+Z )?\s*--- FAIL: (\S+) \(`)
	flakeEscapes         = regexp.MustCompile(`(?:\x1b[\]PX^_]|[\x{90}\x{98}\x{9d}-\x{9f}])[^\x07\x1b\x{9c}\r\n]*(?:\x07|\x1b\\|\x{9c})?|(?:\x1b\[|\x{9b})[0-?]*[ -/]*[@-~]|\x1b[ -/]*[0-~]|[\x1b\x{80}-\x{9f}]`)
)

func filedFlakeIntent(body string) string {
	parts := strings.Split(strings.TrimSpace(strings.ReplaceAll(body, "\r\n", "\n")), "\n\n")
	if (len(parts) != 3 && len(parts) != 4) || !flakeIntro.MatchString(parts[0]) ||
		(len(parts) == 4 && !flakePrevious.MatchString(parts[2])) ||
		!flakeMarkerParagraph.MatchString(parts[len(parts)-1]) ||
		len(flakeMarker.FindAllString(body, 2)) != 1 {
		return ""
	}
	lines := strings.Split(parts[1], "\n")
	if lines[0] != "Evidence:" || len(lines) < 2 || len(lines) > 12 {
		return ""
	}
	for index, line := range lines[1:] {
		if index == 10 {
			if !flakeMore.MatchString(line) {
				return ""
			}
		} else if !flakeRow.MatchString(line) {
			return ""
		}
	}
	return CapIntent(parts[0])
}

func flakeText(text string) string {
	text = strings.Map(func(char rune) rune {
		switch char {
		case '<':
			return '‹'
		case '>':
			return '›'
		case '`':
			return '\''
		case '@':
			return '＠'
		}
		if unicode.IsControl(char) {
			return ' '
		}
		return char
	}, text)
	return strings.Join(strings.Fields(text), " ")
}

func flakeCode(text string) string {
	return "`" + flakeText(text) + "`"
}

func flakeKey(workflow, job string) string {
	sum := sha256.Sum256([]byte(workflow + "\n" + job))
	return fmt.Sprintf("%x", sum[:8])
}

func flakePages[Row any](data []byte, field string, limit int) ([]Row, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	total := -1
	var rows []Row
	for {
		var page map[string]json.RawMessage
		if err := decoder.Decode(&page); err == io.EOF {
			break
		} else if err != nil {
			return nil, err
		}
		var count *int
		if err := json.Unmarshal(page["total_count"], &count); err != nil || count == nil || *count < 0 {
			return nil, fmt.Errorf("missing or invalid total_count")
		}
		if limit > 0 && *count >= limit {
			return nil, fmt.Errorf("total_count %d reaches the GitHub listing limit; narrow --days", *count)
		}
		if total >= 0 && total != *count {
			return nil, fmt.Errorf("total_count changed between pages")
		}
		total = *count
		var chunk []Row
		if err := json.Unmarshal(page[field], &chunk); err != nil || chunk == nil {
			return nil, fmt.Errorf("missing or invalid %s", field)
		}
		rows = append(rows, chunk...)
	}
	if total < 0 {
		return nil, fmt.Errorf("no pages returned")
	}
	if len(rows) != total {
		return nil, fmt.Errorf("got %d rows, expected %d from total_count", len(rows), total)
	}
	return rows, nil
}

func (g GH) flakeIssues(ctx context.Context, repo string) (map[string]flakeHistory, error) {
	data, err := g.call(ctx, repo, "api", "--paginate", "repos/"+repo+"/issues?direction=asc&per_page=100&sort=created&state=all")
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	history := map[string]flakeHistory{}
	for page := 0; ; page++ {
		var issues []flakeIssue
		if err := decoder.Decode(&issues); err == io.EOF && page > 0 {
			return history, nil
		} else if err != nil {
			return nil, err
		}
		if issues == nil {
			return nil, fmt.Errorf("null issue page")
		}
		for _, issue := range issues {
			if issue.Number <= 0 {
				return nil, fmt.Errorf("missing issue number")
			}
			if issue.PullRequest != nil {
				continue
			}
			for _, marker := range flakeMarker.FindAllStringSubmatch(issue.Body, -1) {
				key := marker[1]
				entry := history[key]
				switch issue.State {
				case "open":
					if entry.open == 0 || issue.Number < entry.open {
						entry.open = issue.Number
					}
				case "closed":
					if issue.ClosedAt.IsZero() {
						return nil, fmt.Errorf("marked issue %s#%d is missing closed_at", repo, issue.Number)
					}
					if issue.ClosedAt.After(entry.closed.ClosedAt) || (issue.ClosedAt.Equal(entry.closed.ClosedAt) && issue.Number > entry.closed.Number) {
						entry.closed = issue
					}
				default:
					return nil, fmt.Errorf("marked issue %s#%d has invalid state %q", repo, issue.Number, issue.State)
				}
				history[key] = entry
			}
		}
	}
}

func (g GH) flakeTransitions(ctx context.Context, opts FlakeOptions, report *FlakeReport) (map[string][]flakeTransition, error) {
	params := url.Values{"created": {">=" + opts.Since.Format(time.DateOnly)}, "per_page": {"100"}}
	base := "repos/" + opts.Repo + "/actions/runs"
	data, err := g.call(ctx, opts.Repo, "api", "--paginate", base+"?"+params.Encode())
	if err != nil {
		return nil, fmt.Errorf("list workflow runs: %w", err)
	}
	runs, err := flakePages[flakeRun](data, "workflow_runs", 1000)
	if err != nil {
		return nil, fmt.Errorf("list workflow runs: %w", err)
	}
	transitions := map[string][]flakeTransition{}
	for _, run := range runs {
		workflow, _, _ := strings.Cut(run.Path, "@")
		basename := path.Base(workflow)
		if run.Attempt < 2 || slices.ContainsFunc(opts.Exclude, func(excluded string) bool {
			return run.Name == excluded || basename == excluded || basename == excluded+".yml" || basename == excluded+".yaml"
		}) {
			continue
		}
		if run.ID <= 0 || workflow == "" || !headSHA.MatchString(run.HeadSHA) {
			return nil, fmt.Errorf("workflow run %d has missing or invalid id, path or head_sha", run.ID)
		}
		data, err := g.call(ctx, opts.Repo, "api", "--paginate", fmt.Sprintf("%s/%d/jobs?filter=all&per_page=100", base, run.ID))
		if err != nil {
			return nil, fmt.Errorf("list jobs for run %d: %w", run.ID, err)
		}
		jobs, err := flakePages[flakeJob](data, "jobs", 0)
		if err != nil {
			return nil, fmt.Errorf("list jobs for run %d: %w", run.ID, err)
		}
		byName := map[string][]flakeJob{}
		for _, job := range jobs {
			byName[job.Name] = append(byName[job.Name], job)
		}
		for _, name := range slices.Sorted(maps.Keys(byName)) {
			key := flakeKey(workflow, name)
			jobs := byName[name]
			slices.SortFunc(jobs, func(left, right flakeJob) int { return cmp.Compare(left.Attempt, right.Attempt) })
			duplicate := false
			for index := 1; index < len(jobs); index++ {
				if jobs[index].Attempt == jobs[index-1].Attempt {
					report.Notes = append(report.Notes, fmt.Sprintf("run %d attempt %d has more than one job named %s; skipped", run.ID, jobs[index].Attempt, flakeText(name)))
					duplicate = true
					break
				}
			}
			if duplicate {
				continue
			}
			var failure flakeJob
			pending := false
			for _, job := range jobs {
				if job.Attempt < 1 || job.Status != "completed" || job.CompletedAt.IsZero() {
					continue
				}
				switch job.Conclusion {
				case "failure", "timed_out":
					if job.CompletedAt.After(failure.CompletedAt) {
						failure, pending = job, true
					}
				case "success":
					if pending && job.CompletedAt.After(failure.CompletedAt) {
						transitions[key] = append(transitions[key], flakeTransition{run, failure, job})
						pending = false
					}
				}
			}
		}
	}
	return transitions, nil
}

func flakePlain(log []byte) string {
	return flakeEscapes.ReplaceAllString(strings.ToValidUTF8(string(log), "�"), "")
}

func flakeNames(log []byte) []string {
	var names []string
	seen := map[string]bool{}
	for _, match := range flakeTest.FindAllStringSubmatch(flakePlain(log), -1) {
		runes := []rune(flakeText(match[1]))
		name := string(runes[:min(len(runes), 200)])
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
		if len(names) == 20 {
			break
		}
	}
	return names
}

func (g GH) flakeBody(ctx context.Context, opts FlakeOptions, key string, evidence []flakeTransition, previous int) string {
	rows := []string{"Evidence:"}
	var tests []string
	for _, transition := range evidence[:min(10, len(evidence))] {
		failed, passed, run := transition.failure, transition.pass, transition.run
		log, err := g.call(ctx, opts.Repo, "api", "--allow-escape-sequences", fmt.Sprintf("repos/%s/actions/jobs/%d/logs", opts.Repo, failed.ID))
		state := "failing tests unknown (log unavailable)"
		if err == nil {
			state = "no --- FAIL: lines in the log"
			if names := flakeNames(log); len(names) > 0 {
				for index, name := range names {
					name = flakeCode(name)
					names[index] = name
					if len(tests) < 20 && !slices.Contains(tests, name) {
						tests = append(tests, name)
					}
				}
				state = "failing tests: " + strings.Join(names, ", ")
			}
		}
		rows = append(rows, fmt.Sprintf("- Commit %s, run %d attempt %d failed, attempt %d passed at %s: %s/attempts/%d — %s",
			run.HeadSHA, run.ID, failed.Attempt, passed.Attempt, passed.CompletedAt.UTC().Format(time.RFC3339), flakeText(run.URL), failed.Attempt, state))
	}
	if len(evidence) > 10 {
		rows = append(rows, fmt.Sprintf("- and %d more commits", len(evidence)-10))
	}
	failing := "unknown"
	if len(tests) > 0 {
		failing = strings.Join(tests, ", ")
	}
	latest := evidence[0]
	summary := fmt.Sprintf(flakeIntroPrefix+" %s / %s: a failed attempt passed on rerun of the same commit on %d commits since %s. Failing tests: %s.",
		flakeCode(latest.run.Name), flakeCode(latest.pass.Name), len(evidence), opts.Since.Format(time.DateOnly), failing)
	intro := CapIntent(summary)
	if intro == flakeIntroPrefix+"…" {
		intro = string([]rune(summary)[:499]) + "…"
	}
	if strings.Count(intro, "`")%2 != 0 {
		opening := strings.LastIndexByte(intro, '`')
		runes := []rune(strings.TrimSuffix(intro, "…"))
		capped := strings.TrimSpace(string(runes[:min(len(runes), 498)]))
		if len(capped) > opening+1 {
			intro = capped + "`…"
		} else {
			intro = strings.TrimSpace(intro[:opening]) + "…"
		}
	}
	parts := []string{intro, strings.Join(rows, "\n")}
	if previous > 0 {
		parts = append(parts, fmt.Sprintf("Previously filed as %s#%d.", opts.Repo, previous))
	}
	return strings.Join(append(parts, "<!-- metronome:flake "+key+" -->"), "\n\n")
}

const flakeProjectQuery = `query($owner:String!,$number:Int!){repositoryOwner(login:$owner){... on ProjectV2Owner{projectV2(number:$number){id}}}}`

func (g GH) flakePreflight(ctx context.Context, opts FlakeOptions) (string, error) {
	base := "repos/" + opts.Repo
	if _, err := g.call(ctx, opts.Repo, "api", base+"/labels/metronome"); err != nil {
		if strings.Contains(err.Error(), "HTTP 404") {
			return "", fmt.Errorf("label metronome does not exist in %s; create it", opts.Repo)
		}
		return "", fmt.Errorf("check label metronome in %s: %w", opts.Repo, err)
	}
	if _, err := g.call(ctx, opts.Repo, "api", base+"/assignees/"+opts.Assignee); err != nil {
		if strings.Contains(err.Error(), "HTTP 404") {
			return "", fmt.Errorf("%s cannot be assigned issues in %s", opts.Assignee, opts.Repo)
		}
		return "", fmt.Errorf("check assignee %s in %s: %w", opts.Assignee, opts.Repo, err)
	}
	if opts.Project == nil {
		return "", nil
	}
	project := *opts.Project
	data, err := g.call(ctx, project.Owner, "api", "graphql", "-f", "query="+flakeProjectQuery, "-f", "owner="+project.Owner, "-F", fmt.Sprintf("number=%d", project.Number))
	if err != nil {
		return "", fmt.Errorf("project %s/%d not readable: %w", project.Owner, project.Number, err)
	}
	var response struct {
		Errors []struct{ Message string }
		Data   struct {
			RepositoryOwner struct{ ProjectV2 struct{ ID string } }
		}
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return "", fmt.Errorf("project %s/%d not readable: %w", project.Owner, project.Number, err)
	}
	id := response.Data.RepositoryOwner.ProjectV2.ID
	if len(response.Errors) > 0 {
		return "", fmt.Errorf("project %s/%d not readable: %s", project.Owner, project.Number, response.Errors[0].Message)
	}
	if strings.TrimSpace(id) == "" {
		return "", fmt.Errorf("project %s/%d not found or not readable", project.Owner, project.Number)
	}
	return id, nil
}

func (g GH) FileFlakes(ctx context.Context, opts FlakeOptions) (FlakeReport, error) {
	var report FlakeReport
	projectID, err := g.flakePreflight(ctx, opts)
	if err != nil {
		return report, err
	}
	transitions, err := g.flakeTransitions(ctx, opts, &report)
	if err != nil {
		return report, err
	}
	history, err := g.flakeIssues(ctx, opts.Repo)
	if err != nil {
		return report, fmt.Errorf("list existing flaky issues in %s: %w", opts.Repo, err)
	}
	var candidates []flakeCandidate
	for _, key := range slices.Sorted(maps.Keys(transitions)) {
		ordered, previous := transitions[key], history[key]
		slices.SortStableFunc(ordered, func(left, right flakeTransition) int {
			if order := left.pass.CompletedAt.Compare(right.pass.CompletedAt); order != 0 {
				return order
			}
			return cmp.Compare(left.run.ID, right.run.ID)
		})
		latest := ordered[len(ordered)-1]
		title := followUpTitle("Flaky check: " + flakeText(latest.run.Name) + " / " + flakeText(latest.pass.Name))
		if previous.open > 0 {
			report.Notes = append(report.Notes, fmt.Sprintf("%s#%d is open for flaky check %s (%s); not filed", opts.Repo, previous.open, title, key))
			continue
		}
		var evidence []flakeTransition
		seen := map[string]bool{}
		for _, transition := range ordered {
			if transition.pass.CompletedAt.After(previous.closed.ClosedAt) && !seen[transition.run.HeadSHA] {
				evidence = append(evidence, transition)
				seen[transition.run.HeadSHA] = true
			}
		}
		if len(evidence) == 0 || len(evidence) < opts.MinFlips {
			continue
		}
		slices.Reverse(evidence)
		candidates = append(candidates, flakeCandidate{key, title, evidence, previous.closed.Number})
	}
	slices.SortFunc(candidates, func(left, right flakeCandidate) int {
		if order := cmp.Compare(len(right.evidence), len(left.evidence)); order != 0 {
			return order
		}
		return cmp.Compare(left.key, right.key)
	})
	count := min(flakeFileLimit, len(candidates))
	selected := candidates[:count]
	for _, candidate := range candidates[count:] {
		report.Notes = append(report.Notes, fmt.Sprintf("flaky check %s (%s) held back: at most %d issues are filed per round; it is reconsidered next round",
			candidate.title, candidate.key, flakeFileLimit))
	}
	bodies := make([]string, 0, len(selected))
	for _, candidate := range selected {
		bodies = append(bodies, g.flakeBody(ctx, opts, candidate.key, candidate.evidence, candidate.previous))
	}
	for index, candidate := range selected {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		issue, node, err := g.createFlake(ctx, opts, candidate, bodies[index])
		if issue.Number > 0 {
			report.Filed = append(report.Filed, issue)
		}
		if err != nil {
			return report, err
		}
		if opts.Project != nil {
			if _, err := g.addFollowUpToProject(ctx, opts.Project.Owner, projectID, node); err != nil {
				return report, fmt.Errorf("%s#%d (%s) was filed for %s but adding it to project %s/%d failed: %w; add it by hand",
					opts.Repo, issue.Number, issue.URL, issue.Key, opts.Project.Owner, opts.Project.Number, err)
			}
		}
	}
	return report, nil
}

func (g GH) createFlake(ctx context.Context, opts FlakeOptions, candidate flakeCandidate, body string) (FiledFlake, string, error) {
	repair := fmt.Sprintf("give it the metronome label and assignee %s", opts.Assignee)
	if opts.Project != nil {
		repair += fmt.Sprintf(" and add it to project %s/%d", opts.Project.Owner, opts.Project.Number)
	}
	repair += " by hand"
	data, err := g.call(ctx, opts.Repo, "api", "-X", "POST", "repos/"+opts.Repo+"/issues", "-f", "title="+candidate.title,
		"-f", "body="+body, "-f", "labels[]=metronome", "-f", "assignees[]="+opts.Assignee)
	var response struct {
		Number    int
		NodeID    string `json:"node_id"`
		URL       string `json:"html_url"`
		Labels    []struct{ Name string }
		Assignees []struct{ Login string }
	}
	if err == nil {
		err = json.Unmarshal(data, &response)
	}
	if response.Number <= 0 {
		if err == nil {
			err = fmt.Errorf("response has no issue number")
		}
		return FiledFlake{}, "", fmt.Errorf("create request for flaky check %s returned no usable issue number: %w; an issue may exist: search %s issues for `metronome:flake %s` and %s", candidate.key, err, opts.Repo, candidate.key, repair)
	}
	issue := FiledFlake{candidate.key, candidate.title, response.URL, response.Number, len(candidate.evidence)}
	problem := ""
	switch {
	case err != nil:
		problem = "could not read the create response: " + err.Error()
	case strings.TrimSpace(response.NodeID) == "" || strings.TrimSpace(response.URL) == "":
		problem = "response lacks node_id or html_url"
	case !slices.ContainsFunc(response.Labels, func(label struct{ Name string }) bool { return strings.EqualFold(label.Name, "metronome") }):
		problem = "response does not confirm the metronome label"
	case !slices.ContainsFunc(response.Assignees, func(assignee struct{ Login string }) bool { return strings.EqualFold(assignee.Login, opts.Assignee) }):
		problem = "response does not confirm assignee " + opts.Assignee
	}
	if problem != "" {
		return issue, "", fmt.Errorf("%s#%d was filed for flaky check %s but %s; %s; later rounds will not refile this key while the marked issue is open", opts.Repo, issue.Number, issue.Key, problem, repair)
	}
	return issue, response.NodeID, nil
}
