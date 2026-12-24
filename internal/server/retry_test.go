package server

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/mikedclarke/trackd/internal/store"
)

// issueEvents counts the audit events of one action on an issue, which is how
// a test tells a repeat that wrote nothing from one that wrote again.
func issueEvents(t *testing.T, st *store.Store, key, action string) int {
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

// A keyed append is written once however often it is sent: the repeat returns
// the issue as it stands and adds nothing.
func TestAppendTakesAnIdempotencyKey(t *testing.T) {
	e := newTestEnv(t)
	e.expect("POST", "/api/v1/issues", map[string]any{"title": "runbook"}, http.StatusCreated, nil)
	e.expect("POST", "/api/v1/issues", map[string]any{"title": "elsewhere"}, http.StatusCreated, nil)

	body := map[string]any{"append": "handoff notes", "idempotency_key": "append-1"}
	var first, replay store.Issue
	e.expect("POST", "/api/v1/issues/TSK-1/description", body, http.StatusOK, &first)
	e.expect("POST", "/api/v1/issues/TSK-1/description", body, http.StatusOK, &replay)
	if replay.Description != "handoff notes" {
		t.Errorf("description after the repeat = %q, want the text once", replay.Description)
	}
	if replay.Version != first.Version {
		t.Errorf("version after the repeat = %d, want %d", replay.Version, first.Version)
	}
	if n := issueEvents(t, e.store, "TSK-1", "issue.updated"); n != 1 {
		t.Errorf("issue.updated events = %d, want 1", n)
	}

	// The key names the write, not the text: a repeat with other text still
	// adds nothing.
	e.expect("POST", "/api/v1/issues/TSK-1/description", map[string]any{
		"append": "something else", "idempotency_key": "append-1",
	}, http.StatusOK, &replay)
	if replay.Description != "handoff notes" {
		t.Errorf("description after a repeat with other text = %q", replay.Description)
	}

	// Answering another issue's append would report a write that never happened.
	e.expectError("POST", "/api/v1/issues/TSK-2/description", body, http.StatusConflict, codeConflict)

	// So would answering another token that happens to pick the same key: its
	// text was never written, so it is told so and not handed a success.
	e.withToken(e.adminToken(), func() {
		e.expectError("POST", "/api/v1/issues/TSK-1/description", map[string]any{
			"append": "the owner's own note", "idempotency_key": "append-1",
		}, http.StatusConflict, codeConflict)
	})
	if got, _ := e.store.GetIssue("TSK-1"); got.Description != "handoff notes" {
		t.Errorf("description after another token reused the key = %q", got.Description)
	}

	// Without a key an append still adds each time it is sent.
	unkeyed := map[string]any{"append": "again"}
	e.expect("POST", "/api/v1/issues/TSK-1/description", unkeyed, http.StatusOK, nil)
	e.expect("POST", "/api/v1/issues/TSK-1/description", unkeyed, http.StatusOK, &replay)
	if got := strings.Count(replay.Description, "again"); got != 2 {
		t.Errorf("unkeyed appends kept = %d, want 2", got)
	}
}

func TestCommentEditTakesAnIdempotencyKey(t *testing.T) {
	e := newTestEnv(t)
	e.expect("POST", "/api/v1/issues", map[string]any{"title": "discussed"}, http.StatusCreated, nil)
	var one, two store.Comment
	e.expect("POST", "/api/v1/issues/TSK-1/comments", map[string]any{"body": "first draft"}, http.StatusCreated, &one)
	e.expect("POST", "/api/v1/issues/TSK-1/comments", map[string]any{"body": "another"}, http.StatusCreated, &two)

	path := fmt.Sprintf("/api/v1/comments/%d", one.ID)
	body := map[string]any{"body": "revised", "idempotency_key": "edit-1"}
	var first, replay store.Comment
	e.expect("PATCH", path, body, http.StatusOK, &first)
	e.expect("PATCH", path, body, http.StatusOK, &replay)
	if replay.Body != "revised" || replay.UpdatedAt != first.UpdatedAt {
		t.Errorf("repeat = %+v, want the comment as the first edit left it (%s)", replay, first.UpdatedAt)
	}
	if n := issueEvents(t, e.store, "TSK-1", "comment.updated"); n != 1 {
		t.Errorf("comment.updated events = %d, want 1", n)
	}

	// The same key on another comment is a conflict, not a silent success.
	e.expectError("PATCH", fmt.Sprintf("/api/v1/comments/%d", two.ID), body, http.StatusConflict, codeConflict)
}

// An update that carries a key and is sent again is answered as the success
// it already was, even though expected_version no longer matches: the version
// moved because of this very write.
func TestKeyedUpdateRepeatIsNotAVersionConflict(t *testing.T) {
	e := newTestEnv(t)
	e.label("ready")
	e.expect("POST", "/api/v1/issues", map[string]any{"title": "contested", "labels": []string{"ready"}}, http.StatusCreated, nil)

	body := map[string]any{
		"status": "Todo", "remove_labels": []string{"ready"},
		"expected_version": 0, "idempotency_key": "update-1",
	}
	var first, replay store.Issue
	e.expect("PATCH", "/api/v1/issues/TSK-1", body, http.StatusOK, &first)
	e.expect("PATCH", "/api/v1/issues/TSK-1", body, http.StatusOK, &replay)
	if first.Version != 1 || replay.Version != 1 || replay.Status != "Todo" {
		t.Errorf("first = v%d, repeat = v%d %s; want one write", first.Version, replay.Version, replay.Status)
	}
	if n := issueEvents(t, e.store, "TSK-1", "issue.updated"); n != 1 {
		t.Errorf("issue.updated events = %d, want 1", n)
	}

	// Another writer holding the stale version is still refused.
	e.expectError("PATCH", "/api/v1/issues/TSK-1", map[string]any{
		"status": "Done", "expected_version": 0, "idempotency_key": "update-2",
	}, http.StatusConflict, codeVersionConflict)

	// A batch item is the same update, so its key works the same way.
	batch := map[string]any{"updates": []map[string]any{{
		"key": "TSK-1", "title": "renamed", "expected_version": 1, "idempotency_key": "batch-1",
	}}}
	for attempt := 1; attempt <= 2; attempt++ {
		var out issueBatchResponse
		e.expect("PATCH", "/api/v1/issues", batch, http.StatusOK, &out)
		if len(out.Results) != 1 || !out.Results[0].OK || out.Results[0].Issue.Version != 2 {
			t.Fatalf("batch attempt %d = %+v, want one accepted item at version 2", attempt, out.Results)
		}
	}
}

// save_issue with append_description and other fields is one write: it lands
// whole or not at all, and expected_version guards all of it.
func TestMCPSaveIssueAppendAndPatchAreOneWrite(t *testing.T) {
	session, st := newMCPSession(t)
	var issue store.Issue
	callTool(t, session, "save_issue", map[string]any{"mode": "create", "title": "handoff"}, &issue)

	unchanged := func(when string) {
		t.Helper()
		got, err := st.GetIssue(issue.Key)
		if err != nil {
			t.Fatal(err)
		}
		if got.Description != "" || got.Version != 0 {
			t.Fatalf("%s: issue = %q at version %d, want it untouched", when, got.Description, got.Version)
		}
	}

	msg := callErr(t, session, "save_issue", map[string]any{
		"mode": "update", "key": issue.Key, "append_description": "notes", "status": "No Such Status",
	})
	if !strings.Contains(msg, "[invalid_ref]") {
		t.Errorf("bad status = %q, want [invalid_ref]", msg)
	}
	unchanged("after a refused status")

	msg = callErr(t, session, "save_issue", map[string]any{
		"mode": "update", "key": issue.Key, "append_description": "notes", "title": "renamed", "expected_version": 7,
	})
	if !strings.Contains(msg, "[version_conflict]") {
		t.Errorf("stale version = %q, want [version_conflict]", msg)
	}
	unchanged("after a stale expected_version")

	var updated store.Issue
	callTool(t, session, "save_issue", map[string]any{
		"mode": "update", "key": issue.Key, "append_description": "notes", "title": "renamed", "expected_version": 0,
	}, &updated)
	if updated.Description != "notes" || updated.Title != "renamed" || updated.Version != 1 {
		t.Errorf("updated = %q %q at version %d, want both changes in one version", updated.Title, updated.Description, updated.Version)
	}
	if n := issueEvents(t, st, issue.Key, "issue.updated"); n != 1 {
		t.Errorf("issue.updated events = %d, want 1", n)
	}

	// The key covers the whole update, append included.
	keyed := map[string]any{
		"mode": "update", "key": issue.Key, "append_description": "more", "status": "Todo",
		"expected_version": 1, "idempotency_key": "save-1",
	}
	callTool(t, session, "save_issue", keyed, &updated)
	if res := callTool(t, session, "save_issue", keyed, &updated); res.IsError {
		t.Fatalf("repeat of a keyed update failed: %v", res.Content)
	}
	if updated.Description != "notes\n\nmore" || updated.Version != 2 {
		t.Errorf("after the repeat = %q at version %d, want the text once at version 2", updated.Description, updated.Version)
	}

	msg = callErr(t, session, "save_issue", map[string]any{
		"mode": "update", "key": issue.Key, "append_description": "x", "description": "y",
	})
	if !strings.Contains(msg, "[validation]") {
		t.Errorf("append with description = %q, want [validation]", msg)
	}
}

// append_description on an update is part of that update: the version check,
// the key and the other fields cover it, so it lands whole or not at all.
func TestPatchAppendsToTheDescription(t *testing.T) {
	e := newTestEnv(t)
	e.expect("POST", "/api/v1/issues", map[string]any{"title": "runbook", "description": "step one"}, http.StatusCreated, nil)
	const path = "/api/v1/issues/TSK-1"
	check := func(when, description string, version int64) {
		t.Helper()
		got, err := e.store.GetIssue("TSK-1")
		if err != nil {
			t.Fatal(err)
		}
		if got.Description != description || got.Version != version {
			t.Fatalf("%s: description %q at version %d, want %q at %d", when, got.Description, got.Version, description, version)
		}
	}

	// An append on its own is a whole patch.
	e.expect("PATCH", path, map[string]any{"append_description": "step two", "expected_version": 0}, http.StatusOK, nil)
	check("append alone", "step one\n\nstep two", 1)

	e.expectError("PATCH", path, map[string]any{"append_description": "late", "expected_version": 0}, http.StatusConflict, codeVersionConflict)
	check("stale expected_version", "step one\n\nstep two", 1)

	e.expectError("PATCH", path, map[string]any{"append_description": "late", "status": "No Such Status"}, http.StatusUnprocessableEntity, codeInvalidRef)
	check("a refused field beside it", "step one\n\nstep two", 1)

	got := e.expectError("PATCH", path, map[string]any{"append_description": "x", "description": "y"}, http.StatusBadRequest, codeValidation)
	if want := "description cannot be combined with an append: one replaces the text, the other adds to it"; got.Error != want {
		t.Errorf("append with description = %q, want %q", got.Error, want)
	}
	e.expectError("PATCH", path, map[string]any{"append_description": ""}, http.StatusBadRequest, codeValidation)
	check("refused bodies", "step one\n\nstep two", 1)

	keyed := map[string]any{"append_description": "step three", "status": "Todo", "expected_version": 1, "idempotency_key": "append-1"}
	for range 2 {
		var issue store.Issue
		e.expect("PATCH", path, keyed, http.StatusOK, &issue)
		if issue.Status != "Todo" {
			t.Errorf("status = %q, want the other field written too", issue.Status)
		}
	}
	check("keyed append sent twice", "step one\n\nstep two\n\nstep three", 2)

	var batch issueBatchResponse
	e.expect("PATCH", "/api/v1/issues", map[string]any{"updates": []map[string]any{
		{"key": "TSK-1", "append_description": "late", "expected_version": 1},
		{"key": "TSK-1", "append_description": "step four", "expected_version": 2},
	}}, http.StatusOK, &batch)
	if stale, ok := batch.Results[0], batch.Results[1]; stale.OK || stale.Code != codeVersionConflict || !ok.OK {
		t.Errorf("batch = %+v, want a version conflict and then a success", batch.Results)
	}
	check("batch", "step one\n\nstep two\n\nstep three\n\nstep four", 3)
}
