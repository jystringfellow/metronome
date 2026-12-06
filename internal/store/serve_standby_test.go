package store_test

import (
	"context"
	"hash/fnv"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/store/pgtest"
)

// This external store test can observe the export_test attempt counter while
// exercising the real CLI. The process test separately checks child exit/readiness.
func TestServePostgresLegacyHolder(t *testing.T) {
	t.Run("marker-less replacement never attempts main", func(t *testing.T) {
		dsn := pgtest.URL(t)
		incumbent, err := store.OpenPostgresWriter(t.Context(), dsn, true)
		if err != nil {
			t.Fatal(err)
		}
		defer incumbent.Close()
		admin, err := pgx.Connect(t.Context(), dsn)
		if err != nil {
			t.Fatal("connect replacement holder")
		}
		defer admin.Close(context.Background())
		var schema string
		if err := admin.QueryRow(t.Context(), `SELECT current_schema()`).Scan(&schema); err != nil {
			t.Fatal(err)
		}
		key := func(prefix string) int64 {
			h := fnv.New64a()
			_, _ = h.Write([]byte(prefix + schema))
			return int64(h.Sum64())
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		address := ln.Addr().String()
		ln.Close()
		t.Setenv("METRONOME_TEST_DB", dsn)
		ctx, cancel := context.WithCancel(t.Context())
		done, exited := make(chan int, 1), make(chan struct{})
		go func() {
			defer close(exited)
			done <- cli.RunWithDeps(ctx, []string{"serve", "--standby", "--db-env", "METRONOME_TEST_DB", "--addr", address, "--tick", "1h"}, io.Discard, io.Discard, cli.Deps{})
		}()
		t.Cleanup(func() {
			cancel()
			select {
			case <-exited:
			case <-time.After(10 * time.Second):
				t.Error("standby CLI was not joined")
			}
		})
		readiness, stopReadiness := context.WithTimeout(t.Context(), 5*time.Second)
		defer stopReadiness()
		client := api.Client{BaseURL: "http://" + address, HTTP: &http.Client{Timeout: time.Second}}
		for {
			var body struct{ Status string }
			if err := client.Get(readiness, "/readyz", &body); err == nil && body.Status == "standby" {
				break
			}
			select {
			case <-exited:
				t.Fatal("CLI exited before 200 standby")
			case <-readiness.Done():
				t.Fatal("standby readiness deadline")
			case <-time.After(time.Millisecond):
			}
		}
		tx, err := admin.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(context.Background())
		if _, err := tx.Exec(t.Context(), `SELECT pg_advisory_xact_lock($1)`, key("metronome-gate-v1:")); err != nil {
			t.Fatal(err)
		}
		if err := incumbent.Release(); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(t.Context(), `SELECT pg_advisory_lock($1)`, key("metronome:")); err != nil {
			t.Fatal(err)
		}
		before := store.StandbyAttempts()
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
		select {
		case code := <-done:
			if code != 1 {
				t.Fatalf("marker-less replacement exit=%d", code)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("CLI did not reject replacement")
		}
		if delta := store.StandbyAttempts() - before; delta != 0 {
			t.Fatalf("attempted main %d times after marker-less replacement", delta)
		}
	})
}
