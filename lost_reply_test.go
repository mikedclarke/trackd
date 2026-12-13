package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mikedclarke/trackd/internal/client"
	"github.com/mikedclarke/trackd/internal/server"
	"github.com/mikedclarke/trackd/internal/store"
)

// lostReply runs the real server over a temporary store and loses the reply to
// the first request match accepts: the handler runs to the end, so the write
// is committed, and then the connection is cut before a byte goes back. That
// is the case a retry has to survive, and it needs the real client against the
// real server to show it does.
func lostReply(t *testing.T, match func(*http.Request) bool) (*client.Client, *store.Store, *atomic.Int32) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	token, err := st.CreateToken("builder", "agent")
	if err != nil {
		t.Fatal(err)
	}
	handler := server.New(st, "test").Handler()
	lost := &atomic.Int32{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !match(r) || !lost.CompareAndSwap(0, 1) {
			handler.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		if rec.Code >= 300 {
			t.Errorf("%s %s answered %d before its reply was lost; the test needs it to succeed", r.Method, r.URL.Path, rec.Code)
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		_ = conn.Close() // cutting the connection is the point; its error says nothing
	}))
	t.Cleanup(ts.Close)
	return client.New(ts.URL, token), st, lost
}

func isMethod(method string) func(*http.Request) bool {
	return func(r *http.Request) bool { return r.Method == method }
}

func countEvents(t *testing.T, st *store.Store, key, action string) int {
	t.Helper()
	issue, err := st.GetIssue(key)
	if err != nil {
		t.Fatal(err)
	}
	events, err := st.ListEvents("issue", issue.ID, 1000)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ev := range events {
		if ev.Action == action {
			n++
		}
	}
	return n
}

// An update guarded by expected_version succeeds, its reply is lost, and the
// client sends it again. The second attempt finds the version moved by the
// first: it must come back as the success it was, not as a conflict with the
// caller's own write.
func TestLostReplyUpdateWithExpectedVersion(t *testing.T) {
	c, st, lost := lostReply(t, isMethod(http.MethodPatch))
	created, err := c.CreateIssue(client.IssueCreate{Title: "contested"})
	if err != nil {
		t.Fatal(err)
	}
	status, version := "Todo", created.Version
	issue, err := c.UpdateIssue(created.Key, client.IssuePatch{Status: &status, ExpectedVersion: &version})
	if err != nil {
		t.Fatalf("update after a lost reply: %v", err)
	}
	if lost.Load() != 1 {
		t.Fatal("no reply was lost, so the test proved nothing")
	}
	if issue.Status != "Todo" || issue.Version != created.Version+1 {
		t.Errorf("issue = %s at version %d, want Todo at version %d", issue.Status, issue.Version, created.Version+1)
	}
	if n := countEvents(t, st, created.Key, "issue.updated"); n != 1 {
		t.Errorf("issue.updated events = %d, want 1", n)
	}
}

// A keyed append whose reply is lost is sent again by the client and must be
// in the description once.
func TestLostReplyKeyedAppend(t *testing.T) {
	c, st, lost := lostReply(t, func(r *http.Request) bool {
		return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/description")
	})
	created, err := c.CreateIssue(client.IssueCreate{Title: "runbook"})
	if err != nil {
		t.Fatal(err)
	}
	issue, err := c.AppendDescription(created.Key, client.DescriptionAppend{Text: "handoff notes", IdempotencyKey: "append-1"})
	if err != nil {
		t.Fatalf("append after a lost reply: %v", err)
	}
	if lost.Load() != 1 {
		t.Fatal("no reply was lost, so the test proved nothing")
	}
	if issue.Description != "handoff notes" {
		t.Errorf("description = %q, want the text once", issue.Description)
	}
	if n := countEvents(t, st, created.Key, "issue.updated"); n != 1 {
		t.Errorf("issue.updated events = %d, want 1", n)
	}
}

// A keyed comment edit whose reply is lost is sent again and must be recorded
// once.
func TestLostReplyKeyedCommentEdit(t *testing.T) {
	c, st, lost := lostReply(t, func(r *http.Request) bool {
		return r.Method == http.MethodPatch && strings.Contains(r.URL.Path, "/comments/")
	})
	created, err := c.CreateIssue(client.IssueCreate{Title: "discussed"})
	if err != nil {
		t.Fatal(err)
	}
	comment, err := c.AddComment(created.Key, client.CommentCreate{Body: "first draft"})
	if err != nil {
		t.Fatal(err)
	}
	edited, err := c.UpdateComment(comment.ID, client.CommentEdit{Body: "revised", IdempotencyKey: "edit-1"})
	if err != nil {
		t.Fatalf("edit after a lost reply: %v", err)
	}
	if lost.Load() != 1 {
		t.Fatal("no reply was lost, so the test proved nothing")
	}
	if edited.Body != "revised" {
		t.Errorf("comment = %q, want the edit", edited.Body)
	}
	if n := countEvents(t, st, created.Key, "comment.updated"); n != 1 {
		t.Errorf("comment.updated events = %d, want 1", n)
	}
}
