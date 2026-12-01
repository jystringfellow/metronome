//go:build unix

package cli_test

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
)

func TestPublisherInterruptedRoundSavesState(t *testing.T) {
	for _, mode := range []struct {
		name     string
		flags    []string
		signal   string
		exitCode int
	}{
		{"one-shot", nil, "TERM", 1},
		{"periodic", []string{"--every", "1ms"}, "INT", 0},
	} {
		t.Run(mode.name, func(t *testing.T) {
			testPublisherInterrupt(t, mode.flags, mode.signal, mode.exitCode)
		})
	}
}

func testPublisherInterrupt(t *testing.T, flags []string, signalName string, wantExit int) {
	t.Helper()
	testSignals := make(chan os.Signal, 1)
	signal.Notify(testSignals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(testSignals)
	e := newEnv(t)
	e.ok("pat", "intake", "--workstream", "default", "--", "echo", `{"items":[{"ref":"ACME-1","title":"first","owner":"pat"}]}`)
	e.ok("pat", "plan", "start")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	transport := &http.Client{Transport: publisherTransport{underlying: e.http.Transport}}
	var output, stderr bytes.Buffer
	fifo := filepath.Join(e.dir, "wait")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	args := append([]string{"--server", "http://example.com", "--as", "pat", "publish", "--workstream", "default", "--name", "board"}, flags...)
	args = append(args, "--", "sh", "-c", `cat >/dev/null; echo '{"saved":true}' > "$METRONOME_PUBLISHER_STATE"; kill -s "$1" "$PPID"; read line < "$2"`, "sh", signalName, fifo)
	if code := cli.RunWithHTTP(ctx, args, &output, &stderr, transport); code != wantExit || ctx.Err() != nil {
		t.Fatal(code, ctx.Err(), output.String(), stderr.String())
	}
	var batch api.PublishBatch
	client := api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: e.http}
	if err := client.Get(t.Context(), "/v1/workstreams/default/publishers/board/batch", &batch); err != nil || batch.Cursor != 0 || string(batch.State) != `{"saved":true}` || len(batch.Transitions) != 1 {
		t.Fatal(batch, err)
	}
}
