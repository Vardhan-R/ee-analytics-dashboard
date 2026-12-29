// Package testdb provisions a disposable PostgreSQL database per test.
//
// Tests never touch the operator database: they connect to the server's
// maintenance database (EE_TEST_DATABASE_URL, default
// postgresql://127.0.0.1:5432/postgres), create a database whose name starts
// with "ee_test_", apply migrations and drop it afterwards. Only databases
// with that prefix are ever dropped.
package testdb

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"ee-analytics/internal/storage"
)

const prefix = "ee_test_"

// AdminURL is the maintenance connection used to create and drop test databases.
func AdminURL() string {
	if v := strings.TrimSpace(os.Getenv("EE_TEST_DATABASE_URL")); v != "" {
		return v
	}
	return "postgresql://127.0.0.1:5432/postgres"
}

// New returns a migrated store on a fresh database, dropped when the test ends.
// Without a reachable server the test is skipped (or fails when EE_TEST_REQUIRE_DB=1).
func New(t testing.TB) *storage.Store {
	t.Helper()
	st, _ := NewWithURL(t)
	return st
}

// NewWithURL is New plus the connection URL of the disposable database.
func NewWithURL(t testing.TB) (*storage.Store, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	adminCfg, err := pgx.ParseConfig(AdminURL())
	if err != nil {
		t.Fatalf("testdb: bad EE_TEST_DATABASE_URL: %v", err)
	}
	admin, err := pgx.ConnectConfig(ctx, adminCfg)
	if err != nil {
		msg := fmt.Sprintf("testdb: PostgreSQL not reachable at %s:%d (%v); database-backed tests NOT executed", adminCfg.Host, adminCfg.Port, err)
		if os.Getenv("EE_TEST_REQUIRE_DB") == "1" {
			t.Fatal(msg)
		}
		t.Skip(msg)
	}
	buf := make([]byte, 6)
	_, _ = rand.Read(buf)
	name := prefix + hex.EncodeToString(buf)
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		admin.Close(ctx)
		t.Fatalf("testdb: create %s: %v", name, err)
	}
	admin.Close(ctx)

	cfg := adminCfg.Copy()
	cfg.Database = name
	dsn := fmt.Sprintf("postgresql://%s:%d/%s", cfg.Host, cfg.Port, name)
	if cfg.User != "" {
		dsn += "?user=" + cfg.User
	}
	if cfg.Password != "" {
		t.Setenv("PGPASSWORD", cfg.Password)
	}
	st, err := storage.Open(ctx, dsn)
	if err != nil {
		drop(name)
		t.Fatalf("testdb: open %s: %v", name, err)
	}
	if _, _, err := st.Migrate(ctx); err != nil {
		st.Close()
		drop(name)
		t.Fatalf("testdb: migrate: %v", err)
	}
	t.Cleanup(func() {
		st.Close()
		drop(name)
	})
	return st, dsn
}

func drop(name string) {
	if !strings.HasPrefix(name, prefix) {
		return // never drop anything that is not a disposable test database
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cfg, err := pgx.ParseConfig(AdminURL())
	if err != nil {
		return
	}
	admin, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return
	}
	defer admin.Close(ctx)
	_, _ = admin.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
}
