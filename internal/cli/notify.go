package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/githubapp"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/supervise"
	"golang.org/x/sys/unix"
)

const maxNotifyReport = 1 << 20

var (
	errNotifyWaits   = errors.New("could not read waits to notify")
	errNotifyInput   = errors.New("could not prepare notify input; waits still pending will be offered again")
	errNotifyCommand = errors.New("notify command failed; waits still pending will be offered again")
	errNotifyReport  = errors.New("invalid notify report; waits still pending will be offered again")
	errNotifyRecord  = errors.New("could not record notified waits; waits still pending will be offered again")
	errRuleMatches   = errors.New("could not read rule matches to notify")
	errRuleInput     = errors.New("could not prepare rule input; pending matches will be offered again")
	errRuleCommand   = errors.New("rule notify command failed; pending matches will be offered again")
	errRuleReport    = errors.New("invalid rule notify report; pending matches will be offered again")
	errRuleRecord    = errors.New("could not record rule notifications; pending matches will be offered again")
	errRuleDeadline  = errors.New("rule notify deadline exceeded; pending matches will be offered again")
	errRuleWait      = errors.New("wait delivery still running; rule matches will be offered again")
)

func notifyRound(ws string, config instance.Notify) func(context.Context, *app) error {
	path := "/v1/workstreams/" + ws + "/notify"
	var carry []string
	return func(ctx context.Context, local *app) error {
		var batch api.NotifyBatchResponse
		if err := local.client.Post(ctx, path+"/batch", "", api.NotifyBatchRequest{Carry: carry, Limit: config.BatchSize()}, &batch); err != nil {
			return errNotifyWaits
		}
		carry = nil
		if len(batch.Waits) == 0 {
			supervise.ReporterFrom(ctx).Summarize("no waits to notify")
			return nil
		}
		issued := make(map[string]bool, len(batch.Waits))
		pairs := make([]flow.NotifiedPair, 0, len(batch.Waits))
		for _, wait := range batch.Waits {
			pair := flow.NotifiedPair{Wait: wait.Wait, Person: wait.Person}
			issued[wait.ID] = true
			carry = append(carry, wait.ID)
			pairs = append(pairs, pair)
		}
		if err := runNotify(ctx, local.secretFileEnv(local.inheritedEnviron()), config.Command, batch, issued); err != nil {
			return err
		}
		commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := local.client.Post(commitCtx, path+"/record", "", api.NotifyRecordRequest{Waits: pairs}, nil); err != nil {
			return errNotifyRecord
		}
		carry = nil
		supervise.ReporterFrom(ctx).Summarize(fmt.Sprintf("notified %d wait(s)", len(pairs)))
		return nil
	}
}

func runNotify(ctx context.Context, base, args []string, batch api.NotifyBatchResponse, issued map[string]bool) error {
	return runDeliveryCommand(ctx, base, args, "METRONOME_WAITS", "waits.json", batch,
		[]string{"METRONOME_WORKSTREAM=" + batch.Workstream}, issued, deliveryErrors{errNotifyInput, errNotifyCommand, errNotifyReport})
}

type notifyGate struct {
	mu   sync.Mutex
	busy chan struct{}
}

func (g *notifyGate) wrap(round func(context.Context, *app) error) func(context.Context, *app) error {
	return func(ctx context.Context, local *app) error {
		g.mu.Lock()
		g.busy = make(chan struct{})
		g.mu.Unlock()
		defer func() {
			g.mu.Lock()
			close(g.busy)
			g.busy = nil
			g.mu.Unlock()
		}()
		return round(ctx, local)
	}
}

func (g *notifyGate) start(ctx context.Context, cmd *exec.Cmd) error {
	for {
		g.mu.Lock()
		busy := g.busy
		if busy == nil {
			err := cmd.Start()
			g.mu.Unlock()
			return err
		}
		g.mu.Unlock()
		select {
		case <-ctx.Done():
			return errRuleWait
		case <-busy:
		}
	}
}

func notifyRulesRound(ws string, config instance.Notify, gate *notifyGate) func(context.Context, *app) error {
	path := "/v1/workstreams/" + ws + "/notify/rules"
	var carry []string
	return func(ctx context.Context, local *app) error {
		timeout := max(config.Interval(), time.Minute)
		if local.notifyRulesTimeout > 0 {
			timeout = local.notifyRulesTimeout
		}
		roundCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		var batch api.RuleBatchResponse
		if err := local.client.Post(roundCtx, path+"/batch", "", api.RuleBatchRequest{Carry: carry, Limit: config.BatchSize()}, &batch); err != nil {
			return errRuleMatches
		}
		carry = nil
		if len(batch.Matches) == 0 {
			supervise.ReporterFrom(ctx).Summarize("no rule matches to notify")
			return nil
		}
		issued := make(map[string]bool, len(batch.Matches))
		pairs := make([]flow.RuleMatchRecord, 0, len(batch.Matches))
		for _, match := range batch.Matches {
			issued[match.ID] = true
			carry = append(carry, match.ID)
			pairs = append(pairs, flow.RuleMatchRecord{Match: match.Match, Person: match.Person})
		}
		payload := struct {
			Workstream string          `json:"workstream"`
			Waits      []flow.RulePair `json:"waits"`
		}{ws, batch.Matches}
		err := runDeliveryWithStart(roundCtx, local.secretFileEnv(local.inheritedEnviron()), config.Command, "METRONOME_WAITS", "waits.json", payload,
			[]string{"METRONOME_WORKSTREAM=" + ws, "METRONOME_NOTIFY_PHASE=rules"}, issued,
			deliveryErrors{errRuleInput, errRuleCommand, errRuleReport}, gate.start)
		if err != nil {
			if !errors.Is(err, errRuleWait) && errors.Is(roundCtx.Err(), context.DeadlineExceeded) {
				return errRuleDeadline
			}
			return err
		}
		commitCtx, cancelCommit := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancelCommit()
		var result api.RuleRecordResponse
		if err := local.client.Post(commitCtx, path+"/record", "", api.RuleRecordRequest{Matches: pairs}, &result); err != nil {
			return errRuleRecord
		}
		carry = nil
		supervise.ReporterFrom(ctx).Summarize(fmt.Sprintf("notified %d rule match(es), %d skipped", result.Recorded, result.Skipped))
		return nil
	}
}

type deliveryErrors struct {
	input, command, report error
}

func runDeliveryCommand(ctx context.Context, base, args []string, envName, fileName string, payload any, extraEnv []string, issued map[string]bool, errs deliveryErrors) error {
	return runDeliveryWithStart(ctx, base, args, envName, fileName, payload, extraEnv, issued, errs, nil)
}

func runDeliveryWithStart(ctx context.Context, base, args []string, envName, fileName string, payload any, extraEnv []string, issued map[string]bool, errs deliveryErrors, start func(context.Context, *exec.Cmd) error) error {
	return runReportWithStart(ctx, base, args, envName, fileName, payload, extraEnv, errs, func(body []byte) bool {
		return validDeliveredReport(body, issued)
	}, start)
}

func runReportCommand(ctx context.Context, base, args []string, envName, fileName string, payload any, extraEnv []string, errs deliveryErrors, accept func([]byte) bool) error {
	return runReportWithStart(ctx, base, args, envName, fileName, payload, extraEnv, errs, accept, nil)
}

func runReportWithStart(ctx context.Context, base, args []string, envName, fileName string, payload any, extraEnv []string, errs deliveryErrors, accept func([]byte) bool, start func(context.Context, *exec.Cmd) error, noticeState ...*noticeStateFile) error {
	dir, err := os.MkdirTemp("", "metronome-notify-*")
	if err != nil {
		return errs.input
	}
	defer os.RemoveAll(dir)
	if len(noticeState) != 0 {
		fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return errs.input
		}
		defer unix.Close(fd)
		statePath := filepath.Join(dir, "state")
		if os.WriteFile(statePath, []byte(noticeState[0].initial), 0600) != nil {
			return errs.input
		}
		extraEnv = append(extraEnv, "METRONOME_NOTICE_STATE="+statePath)
		defer func() {
			if noticeState[0].delivered {
				noticeState[0].read(fd)
			}
		}()
	}
	file := filepath.Join(dir, fileName)
	data, err := json.Marshal(payload)
	if err != nil || os.WriteFile(file, data, 0600) != nil {
		return errs.input
	}
	cmd := loopCommand(ctx, args, "notify")
	env := githubapp.WithoutCredentials(withoutMetronomeCredentials(base))
	env = slices.DeleteFunc(env, func(entry string) bool {
		return strings.HasPrefix(entry, "METRONOME_CREDENTIALS=") || strings.HasPrefix(entry, "METRONOME_NOTICE_STATE=")
	})
	cmd.Env = append(append(env, extraEnv...), envName+"="+file)
	cmd.WaitDelay = 5 * time.Second
	report := &notifyReport{kill: cmd.Cancel}
	cmd.Stdout = report
	if start == nil {
		err = cmd.Run()
	} else {
		err = start(ctx, cmd)
		if errors.Is(err, errRuleWait) {
			return err
		}
		if err == nil {
			err = cmd.Wait()
		}
	}
	if report.overflow {
		return errs.report
	}
	if err != nil {
		return errs.command
	}
	if !accept(report.buf.Bytes()) {
		return errs.report
	}
	if len(noticeState) != 0 {
		noticeState[0].delivered = true
	}
	return nil
}

type noticeStateFile struct {
	initial   string
	delivered bool
	value     *string
	local     *app
	refusal   error
}

func (state *noticeStateFile) read(dir int) {
	state.refusal = errTeamNoticeState
	fd, err := unix.Openat(dir, "state", unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return
	}
	file := os.NewFile(uintptr(fd), "state")
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return
	}
	data, err := io.ReadAll(io.LimitReader(file, flow.MaxTeamNoticeState+1))
	if err != nil || !flow.ValidTeamNoticeState(string(data)) || state.local.holds(data) {
		return
	}
	value := string(data)
	if value != state.initial {
		state.value = &value
	}
	state.refusal = nil
}

type notifyReport struct {
	buf      bytes.Buffer
	kill     func() error
	overflow bool
}

func (r *notifyReport) Write(data []byte) (int, error) {
	if len(data) > maxNotifyReport-r.buf.Len() {
		r.overflow = true
		_ = r.kill()
		return 0, errNotifyReport
	}
	return r.buf.Write(data)
}

func validDeliveredReport(body []byte, issued map[string]bool) bool {
	if !utf8.Valid(body) {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	match := func(want json.Token) bool {
		token, err := dec.Token()
		return err == nil && token == want
	}
	if !match(json.Delim('{')) || !match("delivered") || !match(json.Delim('[')) {
		return false
	}
	seen := make(map[string]bool, len(issued))
	for dec.More() {
		token, err := dec.Token()
		id, ok := token.(string)
		if err != nil || !ok || seen[id] {
			return false
		}
		if _, ok := issued[id]; !ok {
			return false
		}
		seen[id] = true
	}
	if len(seen) != len(issued) || !match(json.Delim(']')) || !match(json.Delim('}')) {
		return false
	}
	_, err := dec.Token()
	return err == io.EOF
}

func parseThreadReport(body []byte, issued map[string]bool) (map[string]string, bool) {
	if !utf8.Valid(body) {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	match := func(want json.Token) bool {
		token, err := dec.Token()
		return err == nil && token == want
	}
	if !match(json.Delim('{')) || !match("delivered") || !match(json.Delim('[')) {
		return nil, false
	}
	seen := make(map[string]bool, len(issued))
	threads := make(map[string]string)
	for dec.More() {
		if !match(json.Delim('{')) {
			return nil, false
		}
		var id *string
		var thread string
		for dec.More() {
			field, err := dec.Token()
			if err != nil {
				return nil, false
			}
			switch field {
			case "id":
				if id != nil || dec.Decode(&id) != nil || id == nil {
					return nil, false
				}
			case "thread":
				var raw json.RawMessage
				if thread != "" || dec.Decode(&raw) != nil {
					return nil, false
				}
				var ok bool
				if thread, ok = flow.DecodeTeamThread(raw); !ok {
					return nil, false
				}
			default:
				return nil, false
			}
		}
		if !match(json.Delim('}')) || id == nil || seen[*id] {
			return nil, false
		}
		if _, ok := issued[*id]; !ok {
			return nil, false
		}
		seen[*id] = true
		if thread != "" {
			threads[*id] = thread
		}
	}
	if len(seen) != len(issued) || !match(json.Delim(']')) || !match(json.Delim('}')) {
		return nil, false
	}
	_, err := dec.Token()
	if err != io.EOF {
		return nil, false
	}
	return threads, true
}
