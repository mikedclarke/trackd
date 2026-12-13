package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/mikedclarke/trackd/internal/client"
	"github.com/mikedclarke/trackd/internal/server"
	"github.com/mikedclarke/trackd/internal/store"
)

// A read-only token against the real server: reads work, and a write is a 403
// forbidden that the CLI turns into exit 4.
func TestReadOnlyRefusalExitsFour(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if _, _, err := st.CreateIssue(store.IssueInput{Title: "on the board"}, "seed"); err != nil {
		t.Fatal(err)
	}
	token, err := st.CreateToken("dashboard", store.RoleReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(server.New(st, "test").Handler())
	t.Cleanup(ts.Close)
	t.Setenv("TRACKD_URL", ts.URL)
	t.Setenv("TRACKD_TOKEN", token)

	captureStdout(t, func() {
		if err := issueShow([]string{"TSK-1"}); err != nil {
			t.Errorf("issue show as a read-only token = %v", err)
		}
	})
	for name, run := range map[string]func() error{
		"issue update":  func() error { return issueUpdate([]string{"TSK-1", "--status", "Done"}) },
		"issue comment": func() error { return issueComment([]string{"TSK-1", "--body", "hello"}) },
		"issue append":  func() error { return issueAppend([]string{"TSK-1", "--text", "notes"}) },
		"issue create":  func() error { return issueCreate([]string{"--title", "new"}) },
		"label add":     func() error { return cmdLabel([]string{"add", "blocked"}) },
	} {
		var err error
		captureStdout(t, func() { err = run() })
		var apiErr *client.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden || apiErr.Code != "forbidden" {
			t.Errorf("%s as a read-only token = %v, want 403 forbidden", name, err)
			continue
		}
		if code := exitCode(err); code != 4 {
			t.Errorf("%s: exit code = %d, want 4", name, code)
		}
		if obj := errorObject(err); obj["code"] != "forbidden" || obj["exit"] != 4 {
			t.Errorf("%s: --json error = %v", name, obj)
		}
	}
	if issue, err := st.GetIssue("TSK-1"); err != nil || issue.Version != 0 || issue.Status != "Triage" {
		t.Errorf("the issue changed under a read-only token: %+v, %v", issue, err)
	}
}
