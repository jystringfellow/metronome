package pgtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func URL(t testing.TB) string {
	t.Helper()
	raw := os.Getenv("METRONOME_TEST_POSTGRES_URL")
	if raw == "" {
		t.Skip("METRONOME_TEST_POSTGRES_URL is not set; skipping the PostgreSQL run")
	}
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") {
		t.Fatal("invalid PostgreSQL test URL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, raw)
	if err != nil {
		t.Fatal("cannot connect to PostgreSQL test database")
	}
	defer conn.Close(context.Background())
	random := make([]byte, 12)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	schema := "metronome_test_" + hex.EncodeToString(random)
	identifier := pgx.Identifier{schema}.Sanitize()
	if _, err := conn.Exec(ctx, "CREATE SCHEMA "+identifier); err != nil {
		t.Fatal("cannot create PostgreSQL test schema")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cleanup, err := pgx.Connect(ctx, raw)
		if err != nil {
			t.Error("cannot reconnect to clean up PostgreSQL test schema")
			return
		}
		defer cleanup.Close(ctx)
		if _, err := cleanup.Exec(ctx, "DROP SCHEMA "+identifier+" CASCADE"); err != nil {
			t.Error("cannot drop PostgreSQL test schema")
		}
	})
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

func Role(t testing.TB, dsn string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("cannot connect to create PostgreSQL test role")
	}
	defer conn.Close(context.Background())
	var random [24]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	name := "metronome_role_" + hex.EncodeToString(random[:8])
	password := hex.EncodeToString(random[8:])
	role := pgx.Identifier{name}.Sanitize()
	var schema string
	if err := conn.QueryRow(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, "CREATE ROLE "+role+" LOGIN PASSWORD '"+password+"'"); err != nil {
		t.Fatal("cannot create PostgreSQL test role")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		admin, err := pgx.Connect(ctx, dsn)
		if err != nil {
			t.Error("cannot reconnect to drop PostgreSQL test role")
			return
		}
		defer admin.Close(ctx)
		if _, err := admin.Exec(ctx, "DROP OWNED BY "+role+"; DROP ROLE "+role); err != nil {
			t.Error("cannot drop PostgreSQL test role")
		}
	})
	if _, err := conn.Exec(ctx, "GRANT USAGE, CREATE ON SCHEMA "+pgx.Identifier{schema}.Sanitize()+" TO "+role+"; GRANT SELECT, INSERT ON ALL TABLES IN SCHEMA "+pgx.Identifier{schema}.Sanitize()+" TO "+role); err != nil {
		t.Fatal("cannot grant PostgreSQL test role schema access")
	}
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatal("invalid PostgreSQL test URL")
	}
	parsed.User = url.UserPassword(name, password)
	return parsed.String()
}

// TakeoverWriter queues a session for main before terminating its incumbent.
// Observing the queued lock removes the reconnect race without taking the gate
// in the opposite order to a reconnecting writer (main, then gate).
func TakeoverWriter(t testing.TB, dsn string, main int64, pid int32) *pgx.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
	defer cancel()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("cannot connect takeover observer")
	}
	defer admin.Close(context.Background())
	successor, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("cannot connect replacement holder")
	}
	lockCtx, stopLock := context.WithCancel(ctx)
	finished := make(chan struct{})
	var lockErr error
	go func() {
		defer close(finished)
		_, lockErr = successor.Exec(lockCtx, `SELECT pg_advisory_lock($1)`, main)
	}()
	t.Cleanup(func() {
		stopLock()
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			t.Error("replacement lock wait did not stop")
			return
		}
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_ = successor.Close(cleanup)
	})
	for {
		var queued bool
		err := admin.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND database=(SELECT oid FROM pg_database WHERE datname=current_database()) AND pid=$1 AND NOT granted AND mode='ExclusiveLock' AND objsubid=1 AND classid::bigint=$2 AND objid::bigint=$3)`, int32(successor.PgConn().PID()), int64(uint32(uint64(main)>>32)), int64(uint32(uint64(main)))).Scan(&queued)
		if err != nil {
			t.Fatal("cannot observe replacement lock queue")
		}
		if queued {
			break
		}
		select {
		case <-finished:
			t.Fatal("replacement acquired before incumbent termination")
		case <-ctx.Done():
			t.Fatal("replacement never queued for main")
		case <-time.After(time.Millisecond):
		}
	}
	var terminated bool
	if err := admin.QueryRow(ctx, `SELECT pg_terminate_backend($1,5000)`, pid).Scan(&terminated); err != nil || !terminated {
		t.Fatal("cannot terminate incumbent lock session")
	}
	select {
	case <-finished:
		if lockErr != nil {
			t.Fatal("replacement did not inherit main")
		}
	case <-ctx.Done():
		t.Fatal("replacement takeover deadline")
	}
	return successor
}

// BoardSessionPrivileges sets table privileges for a non-owner test role without
// widening Role's default SELECT/INSERT grants on other tables.
func BoardSessionPrivileges(t testing.TB, adminURL, roleURL string, privileges ...string) {
	t.Helper()
	parsed, err := url.Parse(roleURL)
	if err != nil || parsed.User == nil {
		t.Fatal("invalid test role URL")
	}
	role := pgx.Identifier{parsed.User.Username()}.Sanitize()
	conn, err := pgx.Connect(t.Context(), adminURL)
	if err != nil {
		t.Fatal("cannot connect privilege administrator")
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(t.Context(), `REVOKE ALL ON board_sessions FROM `+role); err != nil {
		t.Fatal("cannot revoke board session privileges")
	}
	for _, privilege := range privileges {
		switch privilege {
		case "SELECT", "INSERT", "UPDATE", "DELETE":
		default:
			t.Fatal("invalid board session privilege")
		}
		if _, err := conn.Exec(t.Context(), `GRANT `+privilege+` ON board_sessions TO `+role); err != nil {
			t.Fatal("cannot grant board session privilege")
		}
	}
}
