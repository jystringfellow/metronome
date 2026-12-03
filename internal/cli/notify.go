package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/githubapp"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/supervise"
)

const maxNotifyReport = 1 << 20

var (
	errNotifyWaits   = errors.New("could not read waits to notify")
	errNotifyInput   = errors.New("could not prepare notify input; waits still pending will be offered again")
	errNotifyCommand = errors.New("notify command failed; waits still pending will be offered again")
	errNotifyReport  = errors.New("invalid notify report; waits still pending will be offered again")
	errNotifyRecord  = errors.New("could not record notified waits; waits still pending will be offered again")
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
		if err := runNotify(ctx, config.Command, batch, issued); err != nil {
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

func runNotify(ctx context.Context, args []string, batch api.NotifyBatchResponse, issued map[string]bool) error {
	return runDeliveryCommand(ctx, args, "METRONOME_WAITS", "waits.json", batch,
		[]string{"METRONOME_WORKSTREAM=" + batch.Workstream}, issued, deliveryErrors{errNotifyInput, errNotifyCommand, errNotifyReport})
}

type deliveryErrors struct {
	input, command, report error
}

func runDeliveryCommand(ctx context.Context, args []string, envName, fileName string, payload any, extraEnv []string, issued map[string]bool, errs deliveryErrors) error {
	return runReportCommand(ctx, args, envName, fileName, payload, extraEnv, errs, func(body []byte) bool {
		return validDeliveredReport(body, issued)
	})
}

func runReportCommand(ctx context.Context, args []string, envName, fileName string, payload any, extraEnv []string, errs deliveryErrors, accept func([]byte) bool) error {
	dir, err := os.MkdirTemp("", "metronome-notify-*")
	if err != nil {
		return errs.input
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, fileName)
	data, err := json.Marshal(payload)
	if err != nil || os.WriteFile(file, data, 0600) != nil {
		return errs.input
	}
	cmd := loopCommand(ctx, args, true)
	env := githubapp.WithoutCredentials(withoutMetronomeCredentials(os.Environ()))
	env = slices.DeleteFunc(env, func(entry string) bool {
		return strings.HasPrefix(entry, "METRONOME_CREDENTIALS=")
	})
	cmd.Env = append(append(env, extraEnv...), envName+"="+file)
	cmd.WaitDelay = 5 * time.Second
	report := &notifyReport{kill: cmd.Cancel}
	cmd.Stdout = report
	err = cmd.Run()
	if report.overflow {
		return errs.report
	}
	if err != nil {
		return errs.command
	}
	if !accept(report.buf.Bytes()) {
		return errs.report
	}
	return nil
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
