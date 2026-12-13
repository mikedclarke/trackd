package store

import (
	"bytes"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestReadOnlyTokenRole(t *testing.T) {
	s := openTestStore(t)
	plaintext, err := s.CreateToken("dashboard", RoleReadOnly)
	if err != nil {
		t.Fatalf("minting a read-only token: %v", err)
	}
	tok, err := s.VerifyToken(plaintext)
	if err != nil || tok.Role != RoleReadOnly {
		t.Fatalf("verify = %+v, %v", tok, err)
	}
	// A web session carries the role too, which is what the board reads.
	if err := s.CreateUISession("cookie-value", tok.ID, time.Hour); err != nil {
		t.Fatal(err)
	}
	session, err := s.UISession("cookie-value")
	if err != nil || session.TokenRole != RoleReadOnly {
		t.Fatalf("session = %+v, %v", session, err)
	}
	for _, role := range []string{"readonly", "read_only", "viewer", ""} {
		if _, err := s.CreateToken("other-"+role, role); err == nil {
			t.Errorf("role %q accepted", role)
		}
	}

	// The role survives an export and import.
	var dump bytes.Buffer
	if err := s.ExportDump(&dump); err != nil {
		t.Fatal(err)
	}
	dst, err := Open(filepath.Join(t.TempDir(), "restored.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if _, err := dst.ImportDump(bytes.NewReader(dump.Bytes()), false); err != nil {
		t.Fatal(err)
	}
	if tok, err := dst.VerifyToken(plaintext); err != nil || tok.Role != RoleReadOnly {
		t.Errorf("restored token = %+v, %v", tok, err)
	}
}

// The role lives behind a CHECK constraint, so allowing a new one rebuilds the
// tokens table. A database from before the rebuild refuses the role; after
// migrating it keeps every token and every web session that points at one.
func TestMigrateTokensToAllowReadOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v6.db")
	migs, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	const before = 6 // the schema the migration under test starts from
	db, err := sql.Open("sqlite", dataSourceName(path, false))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	for _, m := range migs[:before] {
		if _, err := db.Exec(m.sql); err != nil {
			t.Fatalf("%s: %v", m.name, err)
		}
	}
	ts := "2026-08-01T09:00:00.000Z"
	for _, st := range []struct {
		query string
		args  []any
	}{
		{"PRAGMA user_version=6", nil},
		{"INSERT INTO tokens (id, name, hash, role, created_at, last_used_at) VALUES (1, 'owner', ?, 'admin', ?, ?)", []any{hashToken("td_owner"), ts, ts}},
		{"INSERT INTO tokens (id, name, hash, role, created_at, revoked_at) VALUES (2, 'builder', ?, 'agent', ?, ?)", []any{hashToken("td_builder"), ts, ts}},
		{"INSERT INTO ui_sessions (id, token_id, created_at, expires_at) VALUES (?, 1, ?, '2999-01-01T00:00:00.000Z')", []any{hashToken("cookie-value"), ts}},
	} {
		if _, err := db.Exec(st.query, st.args...); err != nil {
			t.Fatalf("%s: %v", st.query, err)
		}
	}
	if _, err := db.Exec("INSERT INTO tokens (name, hash, role, created_at) VALUES ('dashboard', 'x', 'read-only', ?)", ts); err == nil {
		t.Fatal("the schema before the migration accepted a read-only token; the test proves nothing")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := OpenWith(path, Options{SnapshotDir: t.TempDir()})
	if err != nil {
		t.Fatalf("migrating: %v", err)
	}
	defer s.Close()
	tokens, err := s.ListTokens()
	if err != nil {
		t.Fatal(err)
	}
	if len(tokens) != 2 || tokens[0].Name != "owner" || tokens[0].Role != RoleAdmin || tokens[0].LastUsedAt == "" ||
		tokens[1].Name != "builder" || tokens[1].Role != RoleAgent || tokens[1].RevokedAt == "" {
		t.Errorf("tokens after the migration = %+v", tokens)
	}
	if tok, err := s.VerifyToken("td_owner"); err != nil || tok.ID != 1 {
		t.Errorf("the admin token no longer verifies: %+v, %v", tok, err)
	}
	if _, err := s.VerifyToken("td_builder"); err == nil {
		t.Error("a revoked token verifies after the migration")
	}
	if session, err := s.UISession("cookie-value"); err != nil || session.TokenName != "owner" {
		t.Errorf("the web session lost its token: %+v, %v", session, err)
	}
	if _, err := s.CreateToken("owner", RoleAgent); err == nil {
		t.Error("the rebuilt table lost the unique token name")
	}
	if _, err := s.CreateToken("dashboard", RoleReadOnly); err != nil {
		t.Errorf("read-only token after the migration: %v", err)
	}
}
