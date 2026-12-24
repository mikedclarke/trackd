package store

import (
	"bytes"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func countEvents(t *testing.T, s *Store, issue *Issue, action string) int {
	t.Helper()
	events, err := s.ListEvents("issue", issue.ID, 1000)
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

func TestAppendIdempotencyKey(t *testing.T) {
	s := openTestStore(t)
	issue := mustCreateIssue(t, s, IssueInput{Title: "Handoff"}, "pm")
	other := mustCreateIssue(t, s, IssueInput{Title: "Elsewhere"}, "pm")

	in := AppendInput{Text: "context from pm", IdempotencyKey: "append-1"}
	first, err := s.AppendDescription(issue.Key, in, "pm")
	if err != nil {
		t.Fatal(err)
	}
	replay, err := s.AppendDescription(issue.Key, in, "pm")
	if err != nil {
		t.Fatalf("repeat of a keyed append = %v", err)
	}
	if replay.Description != "context from pm" || replay.Version != first.Version {
		t.Errorf("repeat = %q at version %d, want the text once at version %d", replay.Description, replay.Version, first.Version)
	}
	if n := countEvents(t, s, issue, "issue.updated"); n != 1 {
		t.Errorf("issue.updated events = %d, want 1", n)
	}

	if _, err := s.AppendDescription(other.Key, in, "pm"); !errors.Is(err, ErrConflict) {
		t.Errorf("key reused on another issue = %v, want ErrConflict", err)
	}
	if got, _ := s.GetIssue(other.Key); got.Description != "" {
		t.Errorf("the refused append wrote %q", got.Description)
	}

	// The same key from another writer is not a repeat. Dropping it in silence
	// would lose that writer's text while telling them it was saved.
	if _, err := s.AppendDescription(issue.Key, AppendInput{Text: "a different note", IdempotencyKey: "append-1"}, "engineer"); !errors.Is(err, ErrConflict) {
		t.Errorf("key reused by another writer on the same issue = %v, want ErrConflict", err)
	}

	// A later write by someone else does not stop the repeat being recognised,
	// and the repeat returns the issue as it stands now.
	if _, err := s.AppendDescription(issue.Key, AppendInput{Text: "result from engineer"}, "engineer"); err != nil {
		t.Fatal(err)
	}
	replay, err = s.AppendDescription(issue.Key, in, "pm")
	if err != nil {
		t.Fatal(err)
	}
	if replay.Description != "context from pm\n\nresult from engineer" {
		t.Errorf("repeat after another write = %q", replay.Description)
	}
}

// An append carried in a patch is written with the patch or not at all.
func TestUpdateIssueAppendIsOneTransaction(t *testing.T) {
	s := openTestStore(t)
	issue := mustCreateIssue(t, s, IssueInput{Title: "Handoff"}, "pm")
	untouched := func(when string) {
		t.Helper()
		got, err := s.GetIssue(issue.Key)
		if err != nil {
			t.Fatal(err)
		}
		if got.Description != "" || got.Version != 0 {
			t.Fatalf("%s: issue = %q at version %d, want it untouched", when, got.Description, got.Version)
		}
	}

	if _, err := s.UpdateIssue(issue.Key, IssuePatch{Append: "notes", Status: strptr("No Such Status")}, "pm"); !errors.Is(err, ErrInvalidRef) {
		t.Fatalf("append with a bad status = %v, want ErrInvalidRef", err)
	}
	untouched("after a refused status")

	stale := int64(7)
	if _, err := s.UpdateIssue(issue.Key, IssuePatch{Append: "notes", ExpectedVersion: &stale}, "pm"); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("append with a stale version = %v, want ErrVersionConflict", err)
	}
	untouched("after a stale expected version")

	if _, err := s.UpdateIssue(issue.Key, IssuePatch{Append: "notes", Description: strptr("other")}, "pm"); err == nil {
		t.Fatal("append combined with description was accepted")
	}
	if _, err := s.UpdateIssue(issue.Key, IssuePatch{Append: "  \n"}, "pm"); err == nil {
		t.Fatal("blank append was accepted")
	}
	untouched("after two refused patches")

	current := int64(0)
	updated, err := s.UpdateIssue(issue.Key, IssuePatch{Append: "notes", Title: strptr("Renamed"), ExpectedVersion: &current}, "pm")
	if err != nil {
		t.Fatal(err)
	}
	if updated.Description != "notes" || updated.Title != "Renamed" || updated.Version != 1 {
		t.Errorf("updated = %q %q at version %d, want both changes in one version", updated.Title, updated.Description, updated.Version)
	}
	if n := countEvents(t, s, updated, "issue.updated"); n != 1 {
		t.Errorf("issue.updated events = %d, want 1", n)
	}
}

func TestUpdateIssueIdempotencyKey(t *testing.T) {
	s := openTestStore(t)
	issue := mustCreateIssue(t, s, IssueInput{Title: "Contested"}, "pm")
	other := mustCreateIssue(t, s, IssueInput{Title: "Elsewhere"}, "pm")

	version := int64(0)
	patch := IssuePatch{Status: strptr("Todo"), ExpectedVersion: &version, IdempotencyKey: "update-1"}
	if _, err := s.UpdateIssue(issue.Key, patch, "pm"); err != nil {
		t.Fatal(err)
	}
	// The version has moved, and it moved because of this write: the repeat is
	// the success it already was.
	replay, err := s.UpdateIssue(issue.Key, patch, "pm")
	if err != nil {
		t.Fatalf("repeat of a keyed update = %v", err)
	}
	if replay.Version != 1 || replay.Status != "Todo" {
		t.Errorf("repeat = %s at version %d, want Todo at version 1", replay.Status, replay.Version)
	}
	if n := countEvents(t, s, issue, "issue.updated"); n != 1 {
		t.Errorf("issue.updated events = %d, want 1", n)
	}

	// The same stale version under a new key is another writer, and is refused.
	if _, err := s.UpdateIssue(issue.Key, IssuePatch{Status: strptr("Done"), ExpectedVersion: &version, IdempotencyKey: "update-2"}, "pm"); !errors.Is(err, ErrVersionConflict) {
		t.Errorf("stale version under a new key = %v, want ErrVersionConflict", err)
	}
	if _, err := s.UpdateIssue(other.Key, patch, "pm"); !errors.Is(err, ErrConflict) || errors.Is(err, ErrVersionConflict) {
		t.Errorf("key reused on another issue = %v, want a plain ErrConflict", err)
	}

	// A patch that changed nothing recorded nothing, so its key is still free.
	if _, err := s.UpdateIssue(issue.Key, IssuePatch{Status: strptr("Todo"), IdempotencyKey: "update-3"}, "pm"); err != nil {
		t.Fatal(err)
	}
	done, err := s.UpdateIssue(issue.Key, IssuePatch{Status: strptr("Done"), IdempotencyKey: "update-3"}, "pm")
	if err != nil || done.Status != "Done" {
		t.Errorf("update under a key a no-op had carried = %v, %v; want it applied", done, err)
	}
}

func TestUpdateCommentIdempotencyKey(t *testing.T) {
	s := openTestStore(t)
	issue := mustCreateIssue(t, s, IssueInput{Title: "Discussed"}, "pm")
	one, _, err := s.AddComment(issue.Key, CommentInput{Body: "first draft"}, "pm")
	if err != nil {
		t.Fatal(err)
	}
	two, _, err := s.AddComment(issue.Key, CommentInput{Body: "another"}, "pm")
	if err != nil {
		t.Fatal(err)
	}

	edit := CommentEdit{Body: "revised", IdempotencyKey: "edit-1"}
	first, err := s.UpdateComment(one.ID, edit, "pm")
	if err != nil {
		t.Fatal(err)
	}
	replay, err := s.UpdateComment(one.ID, edit, "pm")
	if err != nil {
		t.Fatalf("repeat of a keyed edit = %v", err)
	}
	if replay.Body != "revised" || replay.UpdatedAt != first.UpdatedAt {
		t.Errorf("repeat = %+v, want the comment as the first edit left it", replay)
	}
	if n := countEvents(t, s, issue, "comment.updated"); n != 1 {
		t.Errorf("comment.updated events = %d, want 1", n)
	}
	if _, err := s.UpdateComment(two.ID, edit, "pm"); !errors.Is(err, ErrConflict) {
		t.Errorf("key reused on another comment = %v, want ErrConflict", err)
	}
	if got, _ := s.GetComment(two.ID); got.Body != "another" {
		t.Errorf("the refused edit wrote %q", got.Body)
	}
	if _, err := s.UpdateComment(one.ID, CommentEdit{Body: "someone else's wording", IdempotencyKey: "edit-1"}, "owner"); !errors.Is(err, ErrConflict) {
		t.Errorf("key reused by another writer on the same comment = %v, want ErrConflict", err)
	}
	if got, _ := s.GetComment(one.ID); got.Body != "revised" {
		t.Errorf("the refused edit by another writer wrote %q", got.Body)
	}
	// An issue update cannot be answered by a comment edit's key, or the
	// other way round.
	if _, err := s.UpdateIssue(issue.Key, IssuePatch{Status: strptr("Todo"), IdempotencyKey: "edit-1"}, "pm"); !errors.Is(err, ErrConflict) {
		t.Errorf("a comment edit's key on an issue update = %v, want ErrConflict", err)
	}
}

// The keys live on the events, so they have to survive an export and import:
// a repeat sent to the restored database is still recognised.
func TestExportKeepsEventIdempotencyKeys(t *testing.T) {
	src := openTestStore(t)
	populate(t, src)
	if _, err := src.AppendDescription("TSK-1", AppendInput{Text: "appended once", IdempotencyKey: "append-a"}, "pm"); err != nil {
		t.Fatal(err)
	}
	comments, err := src.ListComments("TSK-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.UpdateComment(comments[0].ID, CommentEdit{Body: "edited once", IdempotencyKey: "edit-a"}, "engineer"); err != nil {
		t.Fatal(err)
	}

	var first bytes.Buffer
	if err := src.ExportDump(&first); err != nil {
		t.Fatal(err)
	}
	keyed, total := 0, 0
	for _, line := range strings.Split(first.String(), "\n") {
		if !strings.HasPrefix(line, `{"record":"event"`) {
			continue
		}
		total++
		if strings.Contains(line, `"idempotency_key"`) {
			keyed++
		}
	}
	if keyed != 2 || total <= keyed {
		t.Fatalf("event records carrying a key = %d of %d, want exactly the 2 keyed writes", keyed, total)
	}

	dst, err := Open(filepath.Join(t.TempDir(), "restored.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if verified, err := dst.ImportDump(bytes.NewReader(first.Bytes()), false); err != nil || !verified {
		t.Fatalf("import = verified %v, %v", verified, err)
	}
	var second bytes.Buffer
	if err := dst.ExportDump(&second); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first.Bytes(), second.Bytes()) {
		t.Fatal("round-trip export is not byte-identical")
	}

	before, err := dst.GetIssue("TSK-1")
	if err != nil {
		t.Fatal(err)
	}
	after, err := dst.AppendDescription("TSK-1", AppendInput{Text: "appended once", IdempotencyKey: "append-a"}, "pm")
	if err != nil {
		t.Fatal(err)
	}
	if after.Description != before.Description || after.Version != before.Version {
		t.Errorf("a repeat sent to the restored database appended again: %q", after.Description)
	}
}

// A key on a create or a comment belongs to the writer who used it. Another
// writer's write under the same key is refused, never answered with the first
// writer's row as if it had been stored.
func TestCreateAndCommentKeysBelongToTheirWriter(t *testing.T) {
	s := openTestStore(t)
	const want = `idempotency key "daily" was already used by another writer`

	issue, _, err := s.CreateIssue(IssueInput{Title: "From Alex", IdempotencyKey: "daily"}, "Alex")
	if err != nil {
		t.Fatal(err)
	}
	if got, created, err := s.CreateIssue(IssueInput{Title: "From Sam", IdempotencyKey: "daily"}, "Sam"); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), want) {
		t.Errorf("create under another writer's key = %+v, created %v, %v; want the conflict", got, created, err)
	}
	// Someone else working on the issue does not make the key theirs.
	if _, err := s.UpdateIssue(issue.Key, IssuePatch{Status: strptr("Todo")}, "Sam"); err != nil {
		t.Fatal(err)
	}
	again, created, err := s.CreateIssue(IssueInput{Title: "Other words", IdempotencyKey: "daily"}, "Alex")
	if err != nil || created || again.Key != issue.Key || again.Title != "From Alex" {
		t.Errorf("repeat by the same writer = %+v, created %v, %v; want the stored issue", again, created, err)
	}
	if n, err := s.CountIssues(IssueFilter{}); err != nil || n != 1 {
		t.Errorf("issues = %d, %v, want 1", n, err)
	}

	comment, _, err := s.AddComment(issue.Key, CommentInput{Body: "from Alex", IdempotencyKey: "daily"}, "Alex")
	if err != nil {
		t.Fatal(err)
	}
	if got, created, err := s.AddComment(issue.Key, CommentInput{Body: "from Sam", IdempotencyKey: "daily"}, "Sam"); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), want) {
		t.Errorf("comment under another writer's key = %+v, created %v, %v; want the conflict", got, created, err)
	}
	replay, created, err := s.AddComment(issue.Key, CommentInput{Body: "other words", IdempotencyKey: "daily"}, "Alex")
	if err != nil || created || replay.ID != comment.ID || replay.Body != "from Alex" {
		t.Errorf("repeat by the same writer = %+v, created %v, %v; want the stored comment", replay, created, err)
	}
	if comments, err := s.ListComments(issue.Key); err != nil || len(comments) != 1 {
		t.Errorf("comments = %+v, %v, want 1", comments, err)
	}
}
