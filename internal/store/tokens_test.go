package store

import (
	"database/sql"
	"errors"
	"testing"
)

// ErrInvalidToken means the token itself is no good. A lookup that could not
// be made is a different error, so a caller never blames a sound token for it.
func TestVerifyTokenTellsABadTokenFromAFault(t *testing.T) {
	s := openTestStore(t)
	good, err := s.CreateToken("alex", RoleAgent)
	if err != nil {
		t.Fatal(err)
	}
	revoked, err := s.CreateToken("old", RoleAgent)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeToken("old"); err != nil {
		t.Fatal(err)
	}
	for name, plaintext := range map[string]string{"unknown": "td_wrong", "empty": "", "revoked": revoked} {
		if _, err := s.VerifyToken(plaintext); !errors.Is(err, ErrInvalidToken) {
			t.Errorf("%s token = %v, want ErrInvalidToken", name, err)
		}
	}

	if _, err := s.db.Exec("ALTER TABLE tokens RENAME TO tokens_gone"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.VerifyToken(good); err == nil || errors.Is(err, ErrInvalidToken) {
		t.Errorf("lookup with no tokens table = %v, want the fault itself", err)
	}
}

func TestVerifyTokenReportsABusyDatabase(t *testing.T) {
	s := openTestStore(t)
	good, err := s.CreateToken("alex", RoleAgent)
	if err != nil {
		t.Fatal(err)
	}
	// Under the write-ahead log a reader never waits for a writer, so the
	// rollback journal is what lets another connection shut this one out.
	for _, pragma := range []string{"PRAGMA journal_mode=DELETE", "PRAGMA busy_timeout=50"} {
		if _, err := s.db.Exec(pragma); err != nil {
			t.Fatal(err)
		}
	}
	other, err := sql.Open("sqlite", "file:"+s.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	other.SetMaxOpenConns(1)
	if _, err := other.Exec("BEGIN EXCLUSIVE"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.VerifyToken(good); !errors.Is(err, ErrBusy) {
		t.Errorf("lookup on a locked database = %v, want ErrBusy", err)
	}
	if _, err := other.Exec("ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.VerifyToken(good); err != nil {
		t.Errorf("lookup once the lock is gone = %v", err)
	}
}
