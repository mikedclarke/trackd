package store

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// statusByName is COLLATE NOCASE, so a status named in any case resolves to
// its stored spelling on both create and update.
func TestStatusCaseInsensitive(t *testing.T) {
	s := openTestStore(t)
	issue := mustCreateIssue(t, s, IssueInput{Title: "Cased", Status: "in progress"}, "pm")
	if issue.Status != "In Progress" {
		t.Fatalf("create status = %q, want In Progress", issue.Status)
	}
	done := "DONE"
	updated, err := s.UpdateIssue(issue.Key, IssuePatch{Status: &done}, "pm")
	if err != nil {
		t.Fatal(err)
	}
	if updated.Status != "Done" {
		t.Fatalf("update status = %q, want Done", updated.Status)
	}
}

// S7
func TestCreateIssueIdempotency(t *testing.T) {
	s := openTestStore(t)
	first, created, err := s.CreateIssue(IssueInput{Title: "Only once", IdempotencyKey: "abc"}, "pm")
	if err != nil || !created {
		t.Fatalf("first create = %+v, created %v, %v", first, created, err)
	}
	again, created, err := s.CreateIssue(IssueInput{Title: "Different title", IdempotencyKey: "abc"}, "pm")
	if err != nil {
		t.Fatal(err)
	}
	if created {
		t.Error("replay reported created = true")
	}
	if again.Key != first.Key || again.Title != first.Title {
		t.Errorf("replay = %+v, want the original %+v", again, first)
	}
	events, err := s.ListEvents("issue", first.ID, 0)
	if err != nil || len(events) != 1 {
		t.Fatalf("replay recorded %d events, want 1: %v", len(events), err)
	}
	if _, _, err := s.CreateIssue(IssueInput{Title: "Fresh"}, "pm"); err != nil {
		t.Fatalf("a create without a key must still work: %v", err)
	}
}

// S7
func TestCreateIssueDerivedFields(t *testing.T) {
	s := openTestStore(t)
	if err := s.SetSetting("base_url", "https://trackd.example"); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		priority int
		want     string
	}{{0, "No priority"}, {1, "Urgent"}, {2, "High"}, {3, "Medium"}, {4, "Low"}}
	for _, tc := range cases {
		issue := mustCreateIssue(t, s, IssueInput{Title: "p", Priority: tc.priority}, "")
		if issue.PriorityLabel != tc.want {
			t.Errorf("priority %d label = %q, want %q", tc.priority, issue.PriorityLabel, tc.want)
		}
		if issue.URL != "https://trackd.example/ui/issue/"+issue.Key {
			t.Errorf("url = %q", issue.URL)
		}
		if issue.Labels == nil {
			t.Error("labels nil on a fresh issue")
		}
	}
	if err := s.SetSetting("base_url", ""); err != nil {
		t.Fatal(err)
	}
	issue := mustCreateIssue(t, s, IssueInput{Title: "no base url"}, "")
	if issue.URL != "" {
		t.Errorf("url = %q with an empty base_url", issue.URL)
	}
}

// S7
func TestCreateIssueRejections(t *testing.T) {
	s := openTestStore(t)
	if _, _, err := s.CreateIssue(IssueInput{Title: "unknown label", Labels: []string{"nope"}}, ""); !errors.Is(err, ErrInvalidRef) {
		t.Errorf("unknown label = %v, want ErrInvalidRef", err)
	}
	if _, _, err := s.CreateIssue(IssueInput{Title: "bad date", DueDate: "next tuesday"}, ""); err == nil {
		t.Error("malformed due date accepted")
	}
	if _, _, err := s.CreateIssue(IssueInput{Title: "no project", Project: "ghost"}, ""); !errors.Is(err, ErrInvalidRef) {
		t.Errorf("unknown project = %v, want ErrInvalidRef", err)
	}
	if _, _, err := s.CreateIssue(IssueInput{Title: "no parent", Parent: "TSK-404"}, ""); !errors.Is(err, ErrInvalidRef) {
		t.Errorf("unknown parent = %v, want ErrInvalidRef", err)
	}
}

// S8
func TestUpdateIssueVersioning(t *testing.T) {
	s := openTestStore(t)
	issue := mustCreateIssue(t, s, IssueInput{Title: "Versioned"}, "pm")
	if issue.Version != 0 {
		t.Fatalf("new issue version = %d, want 0", issue.Version)
	}
	title := "Renamed"
	updated, err := s.UpdateIssue(issue.Key, IssuePatch{Title: &title}, "pm")
	if err != nil || updated.Version != 1 {
		t.Fatalf("update = %+v, %v", updated, err)
	}
	stale := int64(0)
	_, err = s.UpdateIssue(issue.Key, IssuePatch{Title: &title, ExpectedVersion: &stale}, "seo")
	if !errors.Is(err, ErrVersionConflict) {
		t.Errorf("stale expected_version = %v, want ErrVersionConflict", err)
	}
	if !errors.Is(err, ErrConflict) {
		t.Errorf("version conflict must also match ErrConflict: %v", err)
	}
	current := int64(1)
	if _, err := s.UpdateIssue(issue.Key, IssuePatch{Title: &title, ExpectedVersion: &current}, "seo"); err != nil {
		t.Errorf("matching expected_version rejected: %v", err)
	}
}

// S8
func TestUpdateIssueDescriptionIsAppendOnly(t *testing.T) {
	s := openTestStore(t)
	issue := mustCreateIssue(t, s, IssueInput{Title: "Notes"}, "pm")

	first := "the original brief"
	if _, err := s.UpdateIssue(issue.Key, IssuePatch{Description: &first}, "pm"); err != nil {
		t.Fatalf("setting the first description: %v", err)
	}
	overwrite := "wiped"
	_, err := s.UpdateIssue(issue.Key, IssuePatch{Description: &overwrite}, "seo")
	if !errors.Is(err, ErrDescriptionReplace) || !errors.Is(err, ErrConflict) {
		t.Fatalf("silent overwrite = %v, want ErrDescriptionReplace and ErrConflict", err)
	}
	if !strings.Contains(err.Error(), "description replace refused: use append or replace_description") {
		t.Errorf("message = %q", err.Error())
	}
	replaced, err := s.UpdateIssue(issue.Key, IssuePatch{Description: &overwrite, ReplaceDescription: true}, "seo")
	if err != nil || replaced.Description != "wiped" {
		t.Fatalf("explicit replace = %+v, %v", replaced, err)
	}
}

// S8
func TestUpdateIssueStatusTimestamps(t *testing.T) {
	s := openTestStore(t)
	issue := mustCreateIssue(t, s, IssueInput{Title: "Lifecycle"}, "pm")
	set := func(status string) *Issue {
		t.Helper()
		out, err := s.UpdateIssue(issue.Key, IssuePatch{Status: &status}, "pm")
		if err != nil {
			t.Fatalf("status %s: %v", status, err)
		}
		return out
	}
	started := set("In Progress")
	if started.StartedAt == "" {
		t.Fatal("started_at not stamped")
	}
	done := set("Done")
	if done.CompletedAt == "" || done.StartedAt != started.StartedAt {
		t.Fatalf("completed = %+v", done)
	}
	reopened := set("Todo")
	if reopened.CompletedAt != "" {
		t.Error("completed_at survived leaving a completed status")
	}
	if reopened.StartedAt != started.StartedAt {
		t.Error("started_at is meant to be sticky")
	}
	canceled := set("Canceled")
	if canceled.CanceledAt == "" {
		t.Fatal("canceled_at not stamped")
	}
	if back := set("Todo"); back.CanceledAt != "" {
		t.Error("canceled_at survived leaving a canceled status")
	}
}

// S8
func TestUpdateIssueLabelRules(t *testing.T) {
	s := openTestStore(t)
	if err := s.SetSetting("label_groups", `[["ready","blocked"]]`); err != nil {
		t.Fatal(err)
	}
	mustLabel(t, s, "ready", "blocked", "seo")
	issue := mustCreateIssue(t, s, IssueInput{Title: "Routing", Labels: []string{"seo"}}, "pm")

	replace := []string{"seo"}
	if _, err := s.UpdateIssue(issue.Key, IssuePatch{Labels: &replace, AddLabels: []string{"ready"}}, "pm"); err == nil {
		t.Error("labels and add_labels together were accepted")
	}
	ready, err := s.UpdateIssue(issue.Key, IssuePatch{AddLabels: []string{"ready"}}, "pm")
	if err != nil {
		t.Fatal(err)
	}
	if len(ready.Labels) != 2 {
		t.Fatalf("labels = %v", ready.Labels)
	}
	// The exclusive group swaps rather than accumulating.
	blocked, err := s.UpdateIssue(issue.Key, IssuePatch{AddLabels: []string{"blocked"}}, "pm")
	if err != nil {
		t.Fatal(err)
	}
	if containsFold(blocked.Labels, "ready") || !containsFold(blocked.Labels, "blocked") {
		t.Errorf("labels = %v, want ready swapped out", blocked.Labels)
	}
	removed, err := s.UpdateIssue(issue.Key, IssuePatch{RemoveLabels: []string{"BLOCKED"}}, "pm")
	if err != nil {
		t.Fatal(err)
	}
	if len(removed.Labels) != 1 || removed.Labels[0] != "seo" {
		t.Errorf("labels after remove = %v", removed.Labels)
	}
	both := []string{"ready", "blocked"}
	if _, err := s.UpdateIssue(issue.Key, IssuePatch{Labels: &both}, "pm"); !errors.Is(err, ErrConflict) {
		t.Errorf("replace with two members of one group = %v, want ErrConflict", err)
	}
	if _, err := s.UpdateIssue(issue.Key, IssuePatch{AddLabels: []string{"invented"}}, "pm"); !errors.Is(err, ErrInvalidRef) {
		t.Errorf("unknown label = %v, want ErrInvalidRef", err)
	}
	empty := []string{}
	cleared, err := s.UpdateIssue(issue.Key, IssuePatch{Labels: &empty}, "pm")
	if err != nil || len(cleared.Labels) != 0 {
		t.Fatalf("clearing labels = %+v, %v", cleared, err)
	}
}

// S8
func TestUpdateIssueParentCycles(t *testing.T) {
	s := openTestStore(t)
	a := mustCreateIssue(t, s, IssueInput{Title: "A"}, "")
	b := mustCreateIssue(t, s, IssueInput{Title: "B"}, "")
	c := mustCreateIssue(t, s, IssueInput{Title: "C"}, "")
	if _, err := s.UpdateIssue(b.Key, IssuePatch{Parent: &a.Key}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateIssue(c.Key, IssuePatch{Parent: &b.Key}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateIssue(a.Key, IssuePatch{Parent: &c.Key}, ""); !errors.Is(err, ErrInvalidRef) {
		t.Errorf("cycle a->b->c->a = %v, want ErrInvalidRef", err)
	}
	if _, err := s.UpdateIssue(a.Key, IssuePatch{Parent: &a.Key}, ""); !errors.Is(err, ErrInvalidRef) {
		t.Errorf("self-parent = %v, want ErrInvalidRef", err)
	}
	if _, err := s.UpdateIssue(a.Key, IssuePatch{DueDate: strptr("someday")}, ""); err == nil {
		t.Error("malformed due date accepted on update")
	}
	if _, err := s.UpdateIssue("TSK-404", IssuePatch{Title: strptr("x")}, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing issue = %v, want ErrNotFound", err)
	}
}

func strptr(s string) *string { return &s }

// S9
func TestAppendDescription(t *testing.T) {
	s := openTestStore(t)
	issue := mustCreateIssue(t, s, IssueInput{Title: "Handoff"}, "pm")
	first, err := s.AppendDescription(issue.Key, AppendInput{Text: "context from pm"}, "pm")
	if err != nil {
		t.Fatal(err)
	}
	if first.Description != "context from pm" {
		t.Errorf("first append = %q, want no leading separator", first.Description)
	}
	second, err := s.AppendDescription(issue.Key, AppendInput{Text: "result from engineer"}, "engineer")
	if err != nil {
		t.Fatal(err)
	}
	if second.Description != "context from pm\n\nresult from engineer" {
		t.Errorf("second append = %q", second.Description)
	}
	if second.Version != 2 {
		t.Errorf("version = %d after two appends, want 2", second.Version)
	}
	if _, err := s.AppendDescription(issue.Key, AppendInput{Text: "   "}, ""); err == nil {
		t.Error("empty append accepted")
	}
	if _, err := s.AppendDescription("TSK-404", AppendInput{Text: "x"}, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("append to a missing issue = %v, want ErrNotFound", err)
	}
	events, err := s.ListEvents("issue", issue.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if events[0].Action != "issue.updated" || events[0].Before == nil || events[0].After == nil {
		t.Errorf("append event = %+v", events[0])
	}
}

// S10
func TestCommentThreadsAndEdits(t *testing.T) {
	s := openTestStore(t)
	issue := mustCreateIssue(t, s, IssueInput{Title: "Discussion"}, "pm")
	other := mustCreateIssue(t, s, IssueInput{Title: "Elsewhere"}, "pm")
	stale := "2020-01-01T00:00:00.000Z"
	touch := func(key string) {
		t.Helper()
		if _, err := s.db.Exec("UPDATE issues SET updated_at = ? WHERE key = ?", stale, key); err != nil {
			t.Fatal(err)
		}
	}

	touch(issue.Key)
	root, created, err := s.AddComment(issue.Key, CommentInput{Body: "first"}, "pm")
	if err != nil || !created {
		t.Fatalf("comment = %+v, %v, %v", root, created, err)
	}
	moved, err := s.GetIssue(issue.Key)
	if err != nil {
		t.Fatal(err)
	}
	if moved.UpdatedAt == stale {
		t.Error("a comment must move the issue's updated_at")
	}
	if moved.Version != issue.Version {
		t.Errorf("a comment must not bump version: %d", moved.Version)
	}

	reply, _, err := s.AddComment(issue.Key, CommentInput{Body: "reply", ParentID: root.ID}, "engineer")
	if err != nil || reply.ParentID != root.ID {
		t.Fatalf("reply = %+v, %v", reply, err)
	}
	if _, _, err := s.AddComment(other.Key, CommentInput{Body: "wrong thread", ParentID: root.ID}, ""); !errors.Is(err, ErrInvalidRef) {
		t.Errorf("cross-issue parent = %v, want ErrInvalidRef", err)
	}
	if _, _, err := s.AddComment(issue.Key, CommentInput{Body: "ghost parent", ParentID: 9999}, ""); !errors.Is(err, ErrInvalidRef) {
		t.Errorf("missing parent = %v, want ErrInvalidRef", err)
	}

	once, created, err := s.AddComment(issue.Key, CommentInput{Body: "only once", IdempotencyKey: "k1"}, "pm")
	if err != nil || !created {
		t.Fatal(err)
	}
	replay, created, err := s.AddComment(issue.Key, CommentInput{Body: "different body", IdempotencyKey: "k1"}, "pm")
	if err != nil {
		t.Fatal(err)
	}
	if created || replay.ID != once.ID || replay.Body != once.Body {
		t.Errorf("replay = %+v, created %v", replay, created)
	}

	touch(issue.Key)
	edited, err := s.UpdateComment(root.ID, CommentEdit{Body: "first, corrected"}, "pm")
	if err != nil || edited.Body != "first, corrected" {
		t.Fatalf("edit = %+v, %v", edited, err)
	}
	after, err := s.GetIssue(issue.Key)
	if err != nil {
		t.Fatal(err)
	}
	if after.UpdatedAt == stale {
		t.Error("a comment edit must move the issue's updated_at")
	}
	if _, err := s.UpdateComment(9999, CommentEdit{Body: "x"}, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing comment = %v, want ErrNotFound", err)
	}
	if _, err := s.UpdateComment(root.ID, CommentEdit{Body: "  "}, ""); err == nil {
		t.Error("empty edit accepted")
	}
	events, err := s.ListEvents("issue", issue.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if events[0].Action != "comment.updated" || events[0].Before == nil {
		t.Errorf("edit event = %+v", events[0])
	}
	comments, err := s.ListComments(issue.Key)
	if err != nil || len(comments) != 3 {
		t.Fatalf("comments = %+v, %v", comments, err)
	}
}

// S10
func TestRelationsTouchBothIssues(t *testing.T) {
	s := openTestStore(t)
	a := mustCreateIssue(t, s, IssueInput{Title: "A"}, "")
	b := mustCreateIssue(t, s, IssueInput{Title: "B"}, "")
	stale := "2020-01-01T00:00:00.000Z"
	if _, err := s.db.Exec("UPDATE issues SET updated_at = ?", stale); err != nil {
		t.Fatal(err)
	}
	if err := s.AddRelation(a.Key, b.Key, "blocks", "pm"); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{a.Key, b.Key} {
		got, err := s.GetIssue(key)
		if err != nil {
			t.Fatal(err)
		}
		if got.UpdatedAt == stale {
			t.Errorf("%s updated_at untouched by a relation", key)
		}
	}
	if _, err := s.db.Exec("UPDATE issues SET updated_at = ?", stale); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RemoveRelation(a.Key, b.Key, "blocks", "pm"); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{a.Key, b.Key} {
		got, err := s.GetIssue(key)
		if err != nil {
			t.Fatal(err)
		}
		if got.UpdatedAt == stale {
			t.Errorf("%s updated_at untouched by a relation removal", key)
		}
	}
}

// S11
func TestListIssuesFilterMatrix(t *testing.T) {
	s := openTestStore(t)
	mustLabel(t, s, "ready", "seo")
	if _, err := s.CreateProject(ProjectInput{Name: "Rebuild"}, ""); err != nil {
		t.Fatal(err)
	}
	one := mustCreateIssue(t, s, IssueInput{Title: "Fix header", Status: "Todo", Project: "rebuild", Priority: 3, Labels: []string{"ready"}}, "")
	two := mustCreateIssue(t, s, IssueInput{Title: "50% off banner", Status: "Todo", Priority: 1, Labels: []string{"seo"}}, "")
	three := mustCreateIssue(t, s, IssueInput{Title: "Audit", Status: "In Progress"}, "")
	if _, _, err := s.AddComment(three.Key, CommentInput{Body: "found a redirect chain"}, "seo"); err != nil {
		t.Fatal(err)
	}
	done := "Done"
	if _, err := s.UpdateIssue(two.Key, IssuePatch{Status: &done}, ""); err != nil {
		t.Fatal(err)
	}
	archived := true
	if _, err := s.UpdateIssue(one.Key, IssuePatch{Archived: &archived}, ""); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		f    IssueFilter
		want []string
	}{
		{"default hides archived", IssueFilter{}, []string{two.Key, three.Key}},
		{"archived included", IssueFilter{Archived: "true"}, []string{one.Key, two.Key, three.Key}},
		{"archived only", IssueFilter{Archived: "only"}, []string{one.Key}},
		{"exclude label", IssueFilter{ExcludeLabels: []string{"seo"}}, []string{three.Key}},
		{"comment body search", IssueFilter{Query: "redirect chain"}, []string{three.Key}},
		{"literal percent", IssueFilter{Query: "%"}, []string{two.Key}},
		{"completed since", IssueFilter{CompletedSince: "2000-01-01T00:00:00.000Z"}, []string{two.Key}},
		{"two status types", IssueFilter{StatusTypes: []string{"started", "completed"}}, []string{two.Key, three.Key}},
	}
	for _, tc := range cases {
		got, err := s.ListIssues(tc.f)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		keys := map[string]bool{}
		for _, issue := range got {
			keys[issue.Key] = true
			if issue.Labels == nil {
				t.Errorf("%s: %s has nil labels", tc.name, issue.Key)
			}
		}
		if len(keys) != len(tc.want) {
			t.Errorf("%s: got %d issues %v, want %v", tc.name, len(got), keys, tc.want)
			continue
		}
		for _, want := range tc.want {
			if !keys[want] {
				t.Errorf("%s: %s missing from %v", tc.name, want, keys)
			}
		}
	}

	byPriority, err := s.ListIssues(IssueFilter{OrderBy: "priority", Archived: "true"})
	if err != nil {
		t.Fatal(err)
	}
	// Urgent first, then Medium, then "no priority" last.
	wantOrder := []string{two.Key, one.Key, three.Key}
	for i, key := range wantOrder {
		if byPriority[i].Key != key {
			t.Errorf("priority order = %s at %d, want %s", byPriority[i].Key, i, key)
		}
	}
	byCreated, err := s.ListIssues(IssueFilter{OrderBy: "created", Archived: "true"})
	if err != nil {
		t.Fatal(err)
	}
	if byCreated[0].Key != one.Key {
		t.Errorf("created order starts at %s, want %s", byCreated[0].Key, one.Key)
	}
	if _, err := s.ListIssues(IssueFilter{OrderBy: "sideways"}); err == nil {
		t.Error("unknown order_by accepted")
	}
	if _, err := s.ListIssues(IssueFilter{Archived: "maybe"}); err == nil {
		t.Error("unknown archived value accepted")
	}
}

// S11: the page limit is capped, and one query loads every issue's labels.
func TestListIssuesLimits(t *testing.T) {
	s := openTestStore(t)
	mustLabel(t, s, "bulk")
	for range 12 {
		mustCreateIssue(t, s, IssueInput{Title: "bulk", Labels: []string{"bulk"}}, "")
	}
	page, err := s.ListIssues(IssueFilter{Limit: 5})
	if err != nil || len(page) != 5 {
		t.Fatalf("limit 5 = %d issues, %v", len(page), err)
	}
	for _, issue := range page {
		if len(issue.Labels) != 1 || issue.Labels[0] != "bulk" {
			t.Fatalf("labels = %v", issue.Labels)
		}
	}
	offset, err := s.ListIssues(IssueFilter{Limit: 5, Offset: 10})
	if err != nil || len(offset) != 2 {
		t.Fatalf("offset page = %d issues, %v", len(offset), err)
	}
	capped, err := s.ListIssues(IssueFilter{Limit: 5000})
	if err != nil || len(capped) != 12 {
		t.Fatalf("oversized limit = %d issues, %v", len(capped), err)
	}
	empty, err := s.ListIssues(IssueFilter{Query: "nothing matches this"})
	if err != nil {
		t.Fatal(err)
	}
	if empty == nil || len(empty) != 0 {
		t.Errorf("empty page = %v, want a non-nil empty slice", empty)
	}

	// The count ignores the page and matches the same filter the list does.
	for _, tc := range []struct {
		f    IssueFilter
		want int
	}{
		{IssueFilter{Limit: 5, Offset: 10}, 12},
		{IssueFilter{Labels: []string{"bulk"}}, 12},
		{IssueFilter{Query: "nothing matches this"}, 0},
		{IssueFilter{Archived: "only"}, 0},
	} {
		if n, err := s.CountIssues(tc.f); err != nil || n != tc.want {
			t.Errorf("CountIssues(%+v) = %d, %v; want %d", tc.f, n, err, tc.want)
		}
	}
	if _, err := s.CountIssues(IssueFilter{Labels: []string{"no-such-label"}}); !errors.Is(err, ErrInvalidRef) {
		t.Errorf("CountIssues with an unknown label = %v, want ErrInvalidRef", err)
	}
}

func TestCreateIssueStampsPhaseTimestamps(t *testing.T) {
	s := openTestStore(t)
	done, _, err := s.CreateIssue(IssueInput{Title: "born done", Status: "Done"}, "t")
	if err != nil {
		t.Fatal(err)
	}
	if done.CompletedAt == "" || done.StartedAt != "" || done.CanceledAt != "" {
		t.Fatalf("created into Done: completed=%q started=%q canceled=%q", done.CompletedAt, done.StartedAt, done.CanceledAt)
	}
	active, _, err := s.CreateIssue(IssueInput{Title: "born active", Status: "In Progress"}, "t")
	if err != nil {
		t.Fatal(err)
	}
	if active.StartedAt == "" || active.CompletedAt != "" {
		t.Fatalf("created into In Progress: started=%q completed=%q", active.StartedAt, active.CompletedAt)
	}
}

// A patch that leaves the issue as it was is not a write: same version, no
// event. A key is matched regardless of case.
func TestUpdateIssueNoChangeAndKeyCase(t *testing.T) {
	s := openTestStore(t)
	mustLabel(t, s, "ready", "blocked")
	issue := mustCreateIssue(t, s, IssueInput{Title: "Same", Status: "Todo", Priority: 2, Labels: []string{"ready"}}, "seo")
	events, err := s.ListEvents("issue", issue.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	baseline := len(events)

	priority := 2
	status := "todo"
	got, err := s.UpdateIssue(issue.Key, IssuePatch{Priority: &priority, Status: &status, AddLabels: []string{"ready"}, RemoveLabels: []string{"blocked"}}, "seo")
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != issue.Version || got.UpdatedAt != issue.UpdatedAt {
		t.Errorf("no-op patch bumped the issue: version %d -> %d, updated %s -> %s", issue.Version, got.Version, issue.UpdatedAt, got.UpdatedAt)
	}
	events, err = s.ListEvents("issue", issue.ID, 0)
	if err != nil || len(events) != baseline {
		t.Errorf("no-op patch recorded an event: %d -> %d (%v)", baseline, len(events), err)
	}

	// The same patch with one real change is a write.
	priority = 3
	got, err = s.UpdateIssue(strings.ToLower(issue.Key), IssuePatch{Priority: &priority}, "seo")
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != issue.Version+1 || got.Priority != 3 || got.Key != issue.Key {
		t.Errorf("real patch by lowercase key = %+v", got)
	}
	if _, err := s.GetIssue(strings.ToLower(issue.Key)); err != nil {
		t.Errorf("GetIssue by lowercase key: %v", err)
	}
}

// The timestamp filters compare instants, however the caller writes them, and
// a value that is not a timestamp is an error rather than an empty page.
func TestIssueTimestampFilters(t *testing.T) {
	s := openTestStore(t)
	done := mustCreateIssue(t, s, IssueInput{Title: "Shipped", Status: "Done"}, "pm")
	mustCreateIssue(t, s, IssueInput{Title: "Open"}, "pm")
	at, err := time.Parse(time.RFC3339Nano, done.CompletedAt)
	if err != nil {
		t.Fatal(err)
	}
	earlier, later := at.Add(-30*time.Minute), at.Add(30*time.Minute)
	east, west := time.FixedZone("", 5*3600), time.FixedZone("", -5*3600)
	const millis = "2006-01-02T15:04:05.000Z07:00"
	for _, tc := range []struct {
		cutoff        string
		updated, done int
	}{
		{earlier.UTC().Format(time.RFC3339), 2, 1},
		{earlier.In(east).Format(time.RFC3339), 2, 1},
		{earlier.In(west).Format(time.RFC3339), 2, 1},
		{earlier.In(east).Format(millis), 2, 1},
		{earlier.UTC().Format("2006-01-02"), 2, 1},
		{later.UTC().Format(millis), 0, 0},
		{later.In(east).Format(time.RFC3339), 0, 0},
		{later.In(west).Format(time.RFC3339), 0, 0},
		{later.In(west).Format(millis), 0, 0},
	} {
		updated, err := s.ListIssues(IssueFilter{UpdatedSince: tc.cutoff})
		if err != nil || len(updated) != tc.updated {
			t.Errorf("updated_since %s = %d issues (%v), want %d", tc.cutoff, len(updated), err, tc.updated)
		}
		completed, err := s.ListIssues(IssueFilter{CompletedSince: tc.cutoff})
		if err != nil || len(completed) != tc.done {
			t.Errorf("completed_since %s = %d issues (%v), want %d", tc.cutoff, len(completed), err, tc.done)
		}
	}
	for _, bad := range []string{"yesterday", "2026-13-01"} {
		if _, err := s.ListIssues(IssueFilter{UpdatedSince: bad}); err == nil || !strings.Contains(err.Error(), "updated_since") {
			t.Errorf("updated_since %q = %v, want an error naming the field", bad, err)
		}
		if _, err := s.ListIssues(IssueFilter{CompletedSince: bad}); err == nil || !strings.Contains(err.Error(), "completed_since") {
			t.Errorf("completed_since %q = %v, want an error naming the field", bad, err)
		}
	}
}

// A comment body and an issue description are capped, on every write path,
// so one oversized write cannot bloat the database and every page that loads
// it. The refusal is a plain validation error that names both sizes.
func TestTextLengthLimit(t *testing.T) {
	limit := MaxTextLength
	over := strings.Repeat("x", limit+1)
	s := openTestStore(t)
	issue := mustCreateIssue(t, s, IssueInput{Title: "Target"}, "pm")
	c, _, err := s.AddComment(issue.Key, CommentInput{Body: "short"}, "pm")
	if err != nil {
		t.Fatal(err)
	}
	project, err := s.CreateProject(ProjectInput{Name: "Rebuild"}, "Alex")
	if err != nil {
		t.Fatal(err)
	}
	milestone, err := s.CreateMilestone(MilestoneInput{Project: project.Slug, Name: "Launch"}, "Alex")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name  string
		write func() error
	}{
		{"create project", func() error {
			_, err := s.CreateProject(ProjectInput{Name: "Big", Description: over}, "Alex")
			return err
		}},
		{"update project", func() error {
			_, err := s.UpdateProject(project.Slug, ProjectPatch{Description: &over}, "Alex")
			return err
		}},
		{"create milestone", func() error {
			_, err := s.CreateMilestone(MilestoneInput{Project: project.Slug, Name: "Big", Description: over}, "Alex")
			return err
		}},
		{"update milestone", func() error {
			_, err := s.UpdateMilestone(milestone.ID, MilestonePatch{Description: &over}, "Alex")
			return err
		}},
		{"create description", func() error {
			_, _, err := s.CreateIssue(IssueInput{Title: "Big", Description: over}, "pm")
			return err
		}},
		{"replace description", func() error {
			_, err := s.UpdateIssue(issue.Key, IssuePatch{Description: &over, ReplaceDescription: true}, "pm")
			return err
		}},
		{"append past the limit", func() error {
			_, err := s.AppendDescription(issue.Key, AppendInput{Text: strings.Repeat("y", limit)}, "pm")
			return err
		}},
		{"add comment", func() error {
			_, _, err := s.AddComment(issue.Key, CommentInput{Body: over}, "pm")
			return err
		}},
		{"edit comment", func() error {
			_, err := s.UpdateComment(c.ID, CommentEdit{Body: over}, "pm")
			return err
		}},
	}
	if _, err := s.AppendDescription(issue.Key, AppendInput{Text: "already here"}, "pm"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.write()
			if err == nil {
				t.Fatal("an oversized write was stored")
			}
			if errors.Is(err, ErrInvalidRef) || errors.Is(err, ErrConflict) || errors.Is(err, ErrNotFound) {
				t.Errorf("error %v carries a sentinel; want a plain validation error", err)
			}
			if !strings.Contains(err.Error(), "262144") || !strings.Contains(err.Error(), " bytes") {
				t.Errorf("error %q does not name the limit", err)
			}
		})
	}
	if got, err := s.GetIssue(issue.Key); err != nil || got.Description != "already here" {
		t.Errorf("description after the refusals = %d bytes, %v", len(got.Description), err)
	}
	if got, err := s.GetComment(c.ID); err != nil || got.Body != "short" {
		t.Errorf("comment after the refusals = %d bytes, %v", len(got.Body), err)
	}
	if n, err := s.CountIssues(IssueFilter{}); err != nil || n != 1 {
		t.Errorf("issues = %d, %v; the oversized create was stored", n, err)
	}

	// Exactly at the limit is fine.
	at := strings.Repeat("z", limit)
	if _, _, err := s.AddComment(issue.Key, CommentInput{Body: at}, "pm"); err != nil {
		t.Errorf("a comment at the limit was refused: %v", err)
	}
	if _, _, err := s.CreateIssue(IssueInput{Title: "At the limit", Description: at}, "pm"); err != nil {
		t.Errorf("a description at the limit was refused: %v", err)
	}
	if _, err := s.UpdateProject(project.Slug, ProjectPatch{Description: &at}, "Alex"); err != nil {
		t.Errorf("a project description at the limit was refused: %v", err)
	}
	if _, err := s.UpdateMilestone(milestone.ID, MilestonePatch{Description: &at}, "Alex"); err != nil {
		t.Errorf("a milestone description at the limit was refused: %v", err)
	}
}

// A comment key names the comment, not the request text: a replay on the same
// issue returns the stored comment whatever the body, but a replay on another
// issue would lose that issue's comment, so it is a conflict.
func TestAddCommentIdempotencyKey(t *testing.T) {
	s := openTestStore(t)
	a := mustCreateIssue(t, s, IssueInput{Title: "A"}, "pm")
	b := mustCreateIssue(t, s, IssueInput{Title: "B"}, "pm")
	first, created, err := s.AddComment(a.Key, CommentInput{Body: "status: fine", IdempotencyKey: "daily"}, "pm")
	if err != nil || !created {
		t.Fatalf("first comment = %+v, created %v, %v", first, created, err)
	}
	cases := []struct {
		name     string
		issue    string
		body     string
		conflict bool
	}{
		{"same issue, same body", a.Key, "status: fine", false},
		{"same issue, other body", a.Key, "status: changed", false},
		{"same issue, key in lower case", strings.ToLower(a.Key), "status: fine", false},
		{"other issue", b.Key, "status: blocked", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, created, err := s.AddComment(tc.issue, CommentInput{Body: tc.body, IdempotencyKey: "daily"}, "pm")
			if tc.conflict {
				if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), `idempotency key "daily" was already used on another issue`) {
					t.Fatalf("replay on another issue = %v, want the conflict", err)
				}
				return
			}
			if err != nil || created {
				t.Fatalf("replay = created %v, %v; want the stored comment", created, err)
			}
			if got.ID != first.ID || got.Body != first.Body {
				t.Errorf("replay returned %+v, want the stored %+v", got, first)
			}
		})
	}
	for _, key := range []string{a.Key, b.Key} {
		comments, err := s.ListComments(key)
		if err != nil {
			t.Fatal(err)
		}
		want := 0
		if key == a.Key {
			want = 1
		}
		if len(comments) != want {
			t.Errorf("%s has %d comments, want %d", key, len(comments), want)
		}
	}
}

// A label name and an assignee are names: short and on one line. No command
// can remove a label, so a document pasted in as one would stay for good.
func TestNameLimits(t *testing.T) {
	s := openTestStore(t)
	issue := mustCreateIssue(t, s, IssueInput{Title: "Target"}, "Alex")
	writes := []struct {
		name  string
		write func(value string) error
	}{
		{"label", func(v string) error {
			_, err := s.EnsureLabel(v, "", "Alex")
			return err
		}},
		{"assignee on create", func(v string) error {
			_, _, err := s.CreateIssue(IssueInput{Title: "Assigned", Assignee: v}, "Alex")
			return err
		}},
		{"assignee on update", func(v string) error {
			_, err := s.UpdateIssue(issue.Key, IssuePatch{Assignee: &v}, "Alex")
			return err
		}},
	}
	values := []struct {
		name  string
		value string
		ok    bool
	}{
		{"at the limit", strings.Repeat("x", 100), true},
		{"at the limit in characters, over it in bytes", strings.Repeat("é", 100), true},
		{"over the limit", strings.Repeat("x", 101), false},
		{"line feed", "two\nlines", false},
		{"carriage return", "two\rlines", false},
		{"tab", "a\tb", false},
		{"null byte", "a\x00b", false},
	}
	for _, w := range writes {
		for _, v := range values {
			t.Run(w.name+"/"+v.name, func(t *testing.T) {
				err := w.write(v.value)
				if v.ok {
					if err != nil {
						t.Fatalf("refused: %v", err)
					}
					return
				}
				if err == nil {
					t.Fatal("stored")
				}
				if errors.Is(err, ErrInvalidRef) || errors.Is(err, ErrConflict) || errors.Is(err, ErrNotFound) {
					t.Errorf("error %v carries a sentinel; want a plain validation error", err)
				}
			})
		}
	}
	if _, err := s.UpdateIssue(issue.Key, IssuePatch{Assignee: strptr("")}, "Alex"); err != nil {
		t.Errorf("clearing the assignee = %v", err)
	}
}

// Keys match without case and as bare numbers, so the text of two keys can
// differ while the issue is the same one.
func TestAddRelationRefusesTheSameIssue(t *testing.T) {
	s := openTestStore(t)
	issue := mustCreateIssue(t, s, IssueInput{Title: "Alone"}, "Alex")
	for _, other := range []string{"TSK-1", "tsk-1", "1"} {
		if err := s.AddRelation(issue.Key, other, "blocks", "Alex"); err == nil || !strings.Contains(err.Error(), "cannot relate to itself") {
			t.Errorf("relating %s to %s = %v, want the refusal", issue.Key, other, err)
		}
	}
	if rels, err := s.ListRelations(issue.Key); err != nil || len(rels) != 0 {
		t.Errorf("relations = %+v, %v, want none", rels, err)
	}
}

// Issues that tie on every sort value keep one order, by id, whichever index
// the filter reads them through, so a touch between two pages of a walk cannot
// move one across the page boundary.
func TestListIssuesTiesKeepOneOrder(t *testing.T) {
	s := openTestStore(t)
	for range 6 {
		mustCreateIssue(t, s, IssueInput{Title: "tied", Priority: 2}, "Alex")
	}
	const (
		tied     = "'2026-08-01T09:00:00.000Z'"
		reversed = "'2026-08-0' || (9 - id) || 'T09:00:00.000Z'" // the first issue touched last
		up       = "TSK-1 TSK-2 TSK-3 TSK-4 TSK-5 TSK-6"
		down     = "TSK-6 TSK-5 TSK-4 TSK-3 TSK-2 TSK-1"
	)
	for _, tc := range []struct{ order, updatedAt, want string }{
		{"", tied, down},
		{"updated", tied, down},
		{"created", reversed, up},
		{"priority", reversed, up},
	} {
		if _, err := s.db.Exec("UPDATE issues SET created_at = " + tied + ", updated_at = " + tc.updatedAt); err != nil {
			t.Fatal(err)
		}
		for _, limit := range []int{2, 6} {
			var got []string
			for offset := 0; offset < 6; offset += limit {
				page, err := s.ListIssues(IssueFilter{UpdatedSince: "2026-08-01", OrderBy: tc.order, Limit: limit, Offset: offset})
				if err != nil {
					t.Fatal(err)
				}
				for _, issue := range page {
					got = append(got, issue.Key)
				}
			}
			if strings.Join(got, " ") != tc.want {
				t.Errorf("order %q in pages of %d = %v, want %s", tc.order, limit, got, tc.want)
			}
		}
	}
}

// A bare number names an issue under the configured prefix, wherever a key is
// taken.
func TestBareNumberIsAKey(t *testing.T) {
	s := openTestStore(t)
	if err := s.UpdateSetting("issue_prefix", "ACME", "Alex"); err != nil {
		t.Fatal(err)
	}
	one := mustCreateIssue(t, s, IssueInput{Title: "One"}, "Alex")
	two := mustCreateIssue(t, s, IssueInput{Title: "Two", Parent: "1"}, "Alex")
	three := mustCreateIssue(t, s, IssueInput{Title: "Three"}, "Alex")
	if two.Parent != one.Key {
		t.Errorf("parent on create = %q, want %s", two.Parent, one.Key)
	}

	if got, err := s.GetIssue("1"); err != nil || got.Key != "ACME-1" {
		t.Errorf("get = %+v, %v, want ACME-1", got, err)
	}
	if got, err := s.UpdateIssue("3", IssuePatch{Parent: strptr("1")}, "Alex"); err != nil || got.Key != three.Key || got.Parent != one.Key {
		t.Errorf("update = %+v, %v, want ACME-3 under ACME-1", got, err)
	}
	if got, err := s.AppendDescription("1", AppendInput{Text: "notes"}, "Alex"); err != nil || got.Description != "notes" {
		t.Errorf("append = %+v, %v", got, err)
	}
	for range 2 { // the second is a repeat of the first
		if got, _, err := s.AddComment("1", CommentInput{Body: "hello", IdempotencyKey: "once"}, "Alex"); err != nil || got.IssueKey != one.Key {
			t.Errorf("comment = %+v, %v, want it on ACME-1", got, err)
		}
	}
	if comments, err := s.ListComments("1"); err != nil || len(comments) != 1 {
		t.Errorf("comments = %+v, %v, want 1", comments, err)
	}
	if err := s.AddRelation("1", "2", "blocks", "Alex"); err != nil {
		t.Errorf("relate: %v", err)
	}
	if rels, err := s.ListRelations("2"); err != nil || len(rels) != 1 || rels[0].IssueKey != one.Key {
		t.Errorf("relations = %+v, %v, want the one from ACME-1", rels, err)
	}
	if removed, err := s.RemoveRelation("1", "2", "blocks", "Alex"); err != nil || !removed {
		t.Errorf("unrelate = %v, %v", removed, err)
	}
	children := IssueFilter{Parent: "1"}
	if list, err := s.ListIssues(children); err != nil || len(list) != 2 {
		t.Errorf("list by parent = %+v, %v, want 2", list, err)
	}
	if n, err := s.CountIssues(children); err != nil || n != 2 {
		t.Errorf("count by parent = %d, %v, want 2", n, err)
	}
	if events, err := s.ListAllEvents(EventFilter{IssueKeys: []string{"3"}}); err != nil || len(events) != 2 {
		t.Errorf("events = %+v, %v, want the two on ACME-3", events, err)
	}

	// An unknown number is the usual refusal and names the key looked for.
	for _, tc := range []struct {
		name string
		want error
		call func() error
	}{
		{"get", ErrNotFound, func() error { _, err := s.GetIssue("99"); return err }},
		{"parent", ErrInvalidRef, func() error {
			_, err := s.UpdateIssue("1", IssuePatch{Parent: strptr("99")}, "Alex")
			return err
		}},
		{"filter", ErrInvalidRef, func() error { _, err := s.ListIssues(IssueFilter{Parent: "99"}); return err }},
	} {
		if err := tc.call(); !errors.Is(err, tc.want) || !strings.Contains(err.Error(), "ACME-99") {
			t.Errorf("%s of an unknown number = %v, want %v naming ACME-99", tc.name, err, tc.want)
		}
	}
	if _, err := s.UpdateIssue("1", IssuePatch{Parent: strptr("1")}, "Alex"); err == nil || !strings.Contains(err.Error(), "cannot be its own parent") {
		t.Errorf("own parent by number = %v, want the refusal", err)
	}
	// Digits with anything else are a key as typed.
	if _, err := s.GetIssue("1a"); !errors.Is(err, ErrNotFound) || strings.Contains(err.Error(), "ACME") {
		t.Errorf("get 1a = %v, want not found under the text as given", err)
	}
}
