package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/githubapp"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/supervise"
)

// claimAuthorExitCode is reserved for the built-in GitHub publisher's terminal
// author verification failure, across the publisher subprocess boundary.
const claimAuthorExitCode = 78

type publisherStoppedError struct{ message string }

func (e *publisherStoppedError) Error() string { return e.message }

func (a *app) publish(ctx context.Context, args []string) error {
	separator := slices.Index(args, "--")
	if separator < 0 || separator == len(args)-1 {
		return usagef("give -- CMD [ARGS...]")
	}
	fs := newFlags("publish")
	ws := fs.String("workstream", "", "")
	owner := fs.String("github-owner", "", "")
	permissions := fs.String("github-permissions", "", "")
	name := fs.String("name", "", "")
	every := fs.Duration("every", 0, "")
	limit := fs.Int("batch", 100, "")
	lifecycle := fs.Bool("slice-lifecycle", false, "")
	if err := parse(fs, args[:separator], 0); err != nil {
		return err
	}
	if *owner != "" && !githubapp.ValidOwner(*owner) {
		return usagef("invalid --github-owner")
	}
	if !instance.ValidGitHubPermissions(*permissions) {
		return usagef("invalid --github-permissions; use read or write")
	}
	if *ws == "" || *name == "" {
		return usagef("--workstream and --name are required")
	}
	if *every < 0 || *limit < 1 || *limit > 1000 || a.requestID != "" {
		return usagef("invalid --every, --batch or --request-id")
	}
	notice := &publishNotice{}
	round := func(ctx context.Context) error {
		path := "/v1/workstreams/" + url.PathEscape(*ws) + "/publishers/" + url.PathEscape(*name)
		return a.publishRoute(ctx, path, *owner, *permissions, *limit, args[separator+1:], publishOptions{notice: notice, sliceLifecycle: *lifecycle})
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *every == 0 {
		return round(ctx)
	}
	ticker := time.NewTicker(*every)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := round(ctx); err != nil && ctx.Err() == nil {
			var stopped *publisherStoppedError
			if errors.As(err, &stopped) {
				return err
			}
			fmt.Fprintf(a.errOut, "publish: %s\n", a.redact(err.Error()))
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
	return nil
}

func (a *app) publishOnce(ctx context.Context, ws, name, owner, permissions string, limit int, args []string, notice *publishNotice) error {
	path := "/v1/workstreams/" + url.PathEscape(ws) + "/publishers/" + url.PathEscape(name)
	return a.publishRoute(ctx, path, owner, permissions, limit, args, publishOptions{notice: notice})
}

type publishOptions struct {
	repo              string
	provider          string
	env               []string
	bearer            string
	notice            *publishNotice
	sliceLifecycle    bool
	checkHealthConfig bool
	healthConfig      string
	round             string
	resultState       *json.RawMessage
}

var invalidStateNotice = regexp.MustCompile(`^AB#[1-9][0-9]*: invalid State `)
var sliceNotice = regexp.MustCompile(`^(?:AB#[1-9][0-9]*: )?slice [^:]+:`)

type publisherHealth struct {
	HasPending  bool             `json:"has_pending"`
	Config      string           `json:"config"`
	TrackedRefs map[string]int64 `json:"tracked_refs"`
	Issues      []struct {
		Key     string `json:"key"`
		Code    string `json:"code"`
		Summary string `json:"summary"`
	} `json:"issues"`
	IssuesOverflow int `json:"issues_overflow"`
}

func readPublisherHealth(state json.RawMessage) publisherHealth {
	var envelope struct {
		Health publisherHealth `json:"metronome_health"`
	}
	if json.Unmarshal(state, &envelope) != nil {
		return publisherHealth{}
	}
	return envelope.Health
}

func (health publisherHealth) needsHousekeeping(options publishOptions, departed map[string]int64) bool {
	if health.HasPending || (options.checkHealthConfig && health.Config != "" && health.Config != options.healthConfig) {
		return true
	}
	for ref, seq := range departed {
		if tracked, ok := health.TrackedRefs[ref]; ok && seq > tracked {
			return true
		}
	}
	return false
}

type publishNotice struct {
	first    string
	count    int
	surfaced bool
}

func (notice *publishNotice) add(lines []string) {
	if notice.surfaced {
		*notice = publishNotice{}
	}
	if notice.first == "" {
		runes := []rune(strings.TrimSpace(lines[0]))
		if len(runes) > 210 {
			notice.first = string(runes[:210]) + "…"
		} else {
			notice.first = string(runes)
		}
	}
	notice.count += len(lines)
}

func (a *app) publishRoute(ctx context.Context, path, owner, permissions string, limit int, args []string, options publishOptions) error {
	published := 0
	options.round = rand.Text()
	var state json.RawMessage
	options.resultState = &state
	first := true
	notice := options.notice
	if notice == nil {
		notice = &publishNotice{}
	}
	for {
		var batch api.PublishBatch
		batchPath := fmt.Sprintf("%s/batch?limit=%d", path, limit)
		if options.sliceLifecycle {
			batchPath += "&slice_lifecycle=1"
		}
		if err := a.client.Get(ctx, batchPath, &batch); err != nil {
			return err
		}
		state = batch.State
		if len(batch.Transitions) == 0 && (!first || !readPublisherHealth(state).needsHousekeeping(options, batch.AdoptedAway)) {
			break
		}
		first = false
		lines, committed, err := a.publishBatch(ctx, path, batch, owner, permissions, args, options)
		if committed && len(lines) != 0 {
			notice.add(lines)
		}
		if err != nil {
			return err
		}
		published += len(batch.Transitions)
		if !batch.More || len(batch.Transitions) == 0 {
			break
		}
	}
	summary := "nothing to publish"
	if published == 1 {
		summary = "published 1 transition"
	} else if published > 1 {
		summary = fmt.Sprintf("published %d transitions", published)
	}
	if notice.first != "" && (!notice.surfaced || published == 0) {
		text := notice.first
		if notice.count > 1 {
			text += fmt.Sprintf(" (+%d more)", notice.count-1)
		}
		summary = text + "; " + summary
		notice.surfaced = true
	} else if published > 0 {
		*notice = publishNotice{}
	}
	health := readPublisherHealth(state)
	if len(health.Issues) > 0 || health.IssuesOverflow > 0 {
		text := "publisher issues"
		shown := min(len(health.Issues), 3)
		previews := make([]string, 0, shown)
		for _, issue := range health.Issues[:shown] {
			code, detail := strings.TrimSpace(issue.Code), strings.TrimSpace(issue.Summary)
			parts := []string{detail}
			found := false
			for _, token := range strings.FieldsFunc(detail, func(r rune) bool { return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_') }) {
				if token == code {
					found = true
				}
			}
			if code != "" && !found {
				parts = append([]string{code}, parts...)
			}
			parts = slices.DeleteFunc(parts, func(part string) bool { return part == "" })
			preview := "publisher issues"
			if len(parts) != 0 {
				preview = a.redact(strings.Join(parts, ": "))
			}
			if options.bearer != "" {
				preview = strings.ReplaceAll(preview, options.bearer, "[redacted]")
			}
			budget := (210 - 2*(shown-1)) / shown
			if runes := []rune(preview); len(runes) > budget {
				preview = string(runes[:budget-1]) + "…"
			}
			previews = append(previews, preview)
		}
		if len(previews) > 0 {
			text = strings.Join(previews, "; ")
		}
		if more := len(health.Issues) - shown + max(0, health.IssuesOverflow); more > 0 {
			text += fmt.Sprintf(" (+%d more)", more)
		}
		summary = text + "; " + summary
	}
	supervise.ReporterFrom(ctx).Summarize(summary)
	return nil
}

func (a *app) builtinPublisher(args []string, options publishOptions) bool {
	if options.provider == "github" {
		return true
	}
	var rest []string
	switch {
	case len(a.self) > 0 && len(args) >= len(a.self) && slices.Equal(args[:len(a.self)], a.self):
		rest = args[len(a.self):]
	case len(a.self) == 1 && len(args) > 0:
		path, err := exec.LookPath(args[0])
		if err != nil {
			return false
		}
		command, commandErr := os.Stat(path)
		self, selfErr := os.Stat(a.self[0])
		if commandErr != nil || selfErr != nil || !os.SameFile(command, self) {
			return false
		}
		rest = args[1:]
	default:
		return false
	}
	global := newFlags("metronome")
	global.String("server", "", "")
	global.String("as", "", "")
	global.String("request-id", "", "")
	if global.Parse(rest) != nil {
		return false
	}
	rest = global.Args()
	return len(rest) >= 2 && rest[0] == "github" && rest[1] == "publish"
}

func (a *app) publishBatch(ctx context.Context, path string, batch api.PublishBatch, owner, permissions string, args []string, options publishOptions) (resultNotices []string, resultCommitted bool, resultErr error) {
	dir, err := os.MkdirTemp("", "metronome-publisher-*")
	if err != nil {
		return nil, false, err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "state.json")
	initial := batch.State
	if initial == nil {
		initial = json.RawMessage("null")
	}
	if err := os.WriteFile(file, initial, 0600); err != nil {
		return nil, false, err
	}
	var departedPath string
	if len(batch.AdoptedAway) > 0 {
		departedPath = filepath.Join(dir, "adopted-away.json")
		data, err := json.Marshal(batch.AdoptedAway)
		if err != nil {
			return nil, false, err
		}
		if err := os.WriteFile(departedPath, data, 0600); err != nil {
			return nil, false, err
		}
	}
	cmd := loopCommand(ctx, args, options.provider)
	redact := func(value string) string {
		if options.bearer != "" {
			value = strings.ReplaceAll(value, options.bearer, "[redacted]")
		}
		return a.redact(value)
	}
	stdout := &redactingOutput{writer: a.out, redact: redact}
	stderr := &redactingOutput{writer: a.errOut, redact: redact}
	var notices []string
	stderr.onLine = func(line string) {
		if invalidStateNotice.MatchString(line) || sliceNotice.MatchString(line) {
			notices = append(notices, line)
		}
	}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	kind := githubKind(permissions)
	if permissions == "" && a.builtinPublisher(args, options) {
		kind = githubapp.Full
	}
	// Comment publishers scoped by the stored pair call only its repository API,
	// even when intake ranks work using a project owned by someone else.
	// Only a configured owner selects per-repository mode; an owner inferred from the
	// stored pair is always a literal owner, even one named "repo".
	repoMode := githubapp.IsRepoOwner(owner)
	if options.provider == "github" && owner == "" && options.repo != "" &&
		(len(commandOwners(args)) == 0 || slices.Contains(args, "--claim=comment")) {
		owner, _, _ = strings.Cut(options.repo, "/")
	}
	var targets []string
	if repoMode {
		for _, transition := range batch.Transitions {
			targets = append(targets, transitionRepos(transition)...)
		}
	}
	var missing, unchecked []string
	extra := []string{"METRONOME_WORKSTREAM=" + batch.Workstream, "METRONOME_PUBLISHER=" + batch.Publisher, "METRONOME_PUBLISHER_STATE=" + file, "METRONOME_PUBLISHER_REPO=" + options.repo}
	if repoMode {
		cmd.Env, missing, unchecked, err = a.ownerChildEnv(ctx, owner, kind, args, options.provider, targets, extra...)
	} else {
		cmd.Env, err = a.providerChildEnv(ctx, owner, kind, args, options.provider, extra...)
	}
	if err != nil {
		return nil, false, fmt.Errorf("%w; cursor stays at %d", err, batch.Cursor)
	}
	notes := notInstalledNotes(targets, missing, unchecked)
	if repoMode {
		a.reportOwnerNotes(ctx, owner, notes)
	}
	held := -1
	var input bytes.Buffer
	enc := json.NewEncoder(&input)
	offered := 0
	for index, transition := range batch.Transitions {
		if slices.ContainsFunc(transitionRepos(transition), func(repo string) bool { return ownerMissing(repo, missing) }) {
			held = index
			break
		}
		if err := enc.Encode(transition); err != nil {
			return nil, false, err
		}
		offered++
	}
	cmd.Stdin = &input
	if held >= 0 && offered == 0 {
		return nil, false, heldTransitionsError(notes, len(batch.Transitions), batch.Cursor)
	}
	cmd.Env = append(cmd.Env, options.env...)
	cmd.Env = slices.DeleteFunc(cmd.Env, func(entry string) bool {
		return strings.HasPrefix(entry, "METRONOME_PUBLISHER_CONFIG=") || strings.HasPrefix(entry, "METRONOME_PUBLISH_ROUND=")
	})
	cmd.Env = append(cmd.Env, "METRONOME_PUBLISHER_ADOPTED_AWAY="+departedPath)
	cmd.Env = append(cmd.Env, "METRONOME_PUBLISH_ROUND="+options.round)
	if options.checkHealthConfig {
		cmd.Env = append(cmd.Env, "METRONOME_PUBLISHER_CONFIG="+options.healthConfig)
	}
	cmd.WaitDelay = 5 * time.Second
	runErr := cmd.Run()
	var exit *exec.ExitError
	terminal := errors.As(runErr, &exit) && exit.ExitCode() == claimAuthorExitCode && a.builtinPublisher(args, options)
	if terminal {
		// Persist any valid earlier state before reporting the stop, even if saving
		// that state fails. No local bookkeeping error should retry a remote POST.
		defer func() { resultErr = errors.Join(stopClaimPublisher(ctx, batch.Cursor), resultErr) }()
	}
	flushOut, flushErr := stdout.flush(), stderr.flush()
	if runErr == nil {
		runErr = errors.Join(flushOut, flushErr)
	}
	state, err := os.ReadFile(file)
	var compact bytes.Buffer
	if err == nil && (len(state) > flow.MaxPublisherState || json.Compact(&compact, state) != nil) {
		err = fmt.Errorf("invalid publisher state")
	}
	if a.holds(state) {
		err = fmt.Errorf("publisher state contains the GitHub App token")
	}
	if stateContainsBearer(state, options.bearer) {
		return notices, false, fmt.Errorf("publisher state contains the configured bearer token; cursor stays at %d", batch.Cursor)
	}
	req := api.PublisherAdvanceRequest{After: batch.Cursor, Seq: batch.Cursor}
	if err == nil && !bytes.Equal(compact.Bytes(), initial) {
		req.State = compact.Bytes()
	}
	if runErr == nil && err == nil && len(batch.Transitions) > 0 {
		req.Seq = batch.Transitions[len(batch.Transitions)-1].Seq
		if held == 0 {
			req.Seq = batch.Cursor
		} else if held > 0 {
			req.Seq = batch.Transitions[held-1].Seq
		}
	}
	committed := false
	if req.Seq != req.After || req.State != nil {
		commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if advanceErr := a.client.Post(commitCtx, path+"/advance", "", req, nil); advanceErr != nil {
			return notices, false, advanceErr
		}
		committed = true
		if req.State != nil && options.resultState != nil {
			*options.resultState = bytes.Clone(req.State)
		}
	}
	if terminal {
		return notices, committed, err
	}
	if runErr != nil {
		var exit *exec.ExitError
		if errors.As(runErr, &exit) {
			return notices, committed, fmt.Errorf("command exited %d; cursor stays at %d; the same transitions will be offered again", exit.ExitCode(), batch.Cursor)
		}
		return notices, committed, fmt.Errorf("command failed: %w; cursor stays at %d; the same transitions will be offered again", runErr, batch.Cursor)
	}
	if err != nil {
		return notices, committed, fmt.Errorf("%w; cursor stays at %d", err, batch.Cursor)
	}
	if held >= 0 {
		return notices, committed, heldTransitionsError(notes, len(batch.Transitions)-offered, req.Seq)
	}
	if len(batch.Transitions) != 0 {
		fmt.Fprintf(a.out, "published %d transition(s) through seq %d\n", len(batch.Transitions), req.Seq)
	}
	return notices, committed, nil
}

var githubItemRef = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9_.-]+)#[1-9][0-9]*$`)

func transitionRepos(transition flow.Transition) []string {
	var repos []string
	if match := githubItemRef.FindStringSubmatch(transition.Ref); match != nil {
		repos = append(repos, match[1])
	}
	if transition.PR != nil && transition.PR.Repo != "" && !slices.ContainsFunc(repos, func(repo string) bool { return strings.EqualFold(repo, transition.PR.Repo) }) {
		repos = append(repos, transition.PR.Repo)
	}
	return repos
}

func heldTransitionsError(notes []string, held int, cursor int64) error {
	// The count and cursor lead: loop health truncates last_error at 300 runes, and
	// the notes are the part that can be cut. Standard error names every target.
	status := fmt.Sprintf("%d transition(s) stay pending; cursor at %d", held, cursor)
	if len(notes) == 0 {
		return errors.New(status)
	}
	return fmt.Errorf("%s; %s", status, strings.Join(boundedOwnerNotes(notes), "; "))
}

func stopClaimPublisher(ctx context.Context, cursor int64) error {
	err := &publisherStoppedError{message: fmt.Sprintf("GitHub claim comment author verification failed; publisher stopped; cursor stays at %d; correct credentials/claim identity and clean up any wrongly authored held claim before deliberately restarting", cursor)}
	supervise.ReporterFrom(ctx).Stopped(err)
	return err
}

func stateContainsBearer(state []byte, bearer string) bool {
	if bearer == "" {
		return false
	}
	if bytes.Contains(state, []byte(bearer)) {
		return true
	}
	decoder := json.NewDecoder(bytes.NewReader(state))
	for {
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		if text, ok := token.(string); ok && strings.Contains(text, bearer) {
			return true
		}
	}
}
