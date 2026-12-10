package store_test

import (
	"context"
	"hash/fnv"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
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

// A pod started with --standby against a schema written before the skill
// tables existed waits as a ready standby, then creates them when it takes over.
func TestServePostgresStandbyBehindSchema(t *testing.T) {
	dsn := pgtest.URL(t)
	admin, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal("connect admin")
	}
	defer admin.Close(context.Background())
	ddl, err := os.ReadFile(filepath.Join("testdata", "postgres", "v3-sessions.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(t.Context(), string(ddl)); err != nil {
		t.Fatal(err)
	}
	var schema string
	if err := admin.QueryRow(t.Context(), `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	key := func(prefix string) int64 {
		h := fnv.New64a()
		_, _ = h.Write([]byte(prefix + schema))
		return int64(h.Sum64())
	}
	if _, err := admin.Exec(t.Context(), `SELECT pg_advisory_lock_shared($1), pg_advisory_lock($2)`, key("metronome-handoff-v1:"), key("metronome:")); err != nil {
		t.Fatal(err)
	}
	skillTables := func() int {
		var n int
		if err := admin.QueryRow(t.Context(), `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=current_schema() AND c.relname IN ('skill_blobs','skill_verified_pins')`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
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
	var out strings.Builder
	go func() {
		defer close(exited)
		done <- cli.RunWithDeps(ctx, []string{"serve", "--standby", "--standby-hold", "100ms", "--db-env", "METRONOME_TEST_DB", "--addr", address, "--tick", "1h"}, &out, io.Discard, cli.Deps{})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-exited:
		case <-time.After(10 * time.Second):
			t.Error("standby CLI was not joined")
		}
	})
	client := api.Client{BaseURL: "http://" + address, HTTP: &http.Client{Timeout: 2 * time.Second}}
	waitStatus := func(want string) {
		t.Helper()
		deadline, stop := context.WithTimeout(t.Context(), 10*time.Second)
		defer stop()
		for {
			var body struct{ Status string }
			if err := client.Get(deadline, "/readyz", &body); err == nil && body.Status == want {
				return
			}
			select {
			case code := <-done:
				t.Fatalf("CLI exited %d before %s", code, want)
			case <-deadline.Done():
				t.Fatalf("readiness deadline for %s", want)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	waitStatus("standby")
	var views []any
	if err := client.Get(t.Context(), "/v1/workstreams", &views); err == nil {
		t.Fatal("a behind standby served a request")
	}
	if n := skillTables(); n != 0 {
		t.Fatalf("a waiting standby created %d skill tables", n)
	}
	if _, err := admin.Exec(t.Context(), `SELECT pg_advisory_unlock_all()`); err != nil {
		t.Fatal(err)
	}
	waitStatus("ready")
	if n := skillTables(); n != 2 {
		t.Fatalf("takeover created %d of 2 skill tables", n)
	}
	if err := client.Get(t.Context(), "/v1/workstreams", &views); err != nil {
		t.Fatalf("the new writer did not serve: %v", err)
	}
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("standby exit=%d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("CLI did not stop")
	}
}
