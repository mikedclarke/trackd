package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mikedclarke/trackd/internal/store"
)

var allRoles = []string{roleReadOnly, roleAgent, roleAdmin}

func TestPermitTable(t *testing.T) {
	const unlisted = action(99)
	for _, tc := range []struct {
		role string
		a    action
		want error
	}{
		{roleReadOnly, actRead, nil},
		{roleReadOnly, actWrite, errReadOnly},
		{roleReadOnly, actReplaceDescription, errAdminOnly},
		{roleAgent, actRead, nil},
		{roleAgent, actWrite, nil},
		{roleAgent, actReplaceDescription, errAdminOnly},
		{roleAdmin, actRead, nil},
		{roleAdmin, actWrite, nil},
		{roleAdmin, actReplaceDescription, nil},
		// No token on the request, or a role the table has never heard of.
		{"", actRead, errNoRole},
		{"", actWrite, errNoRole},
		{"owner", actReplaceDescription, errNoRole},
		// An action nobody gave a row to is closed, not open.
		{roleReadOnly, unlisted, errNoRole},
		{roleAgent, unlisted, errNoRole},
		{roleAdmin, unlisted, errNoRole},
		{"", unlisted, errNoRole},
	} {
		if got := permit(tc.role, tc.a); got != tc.want {
			t.Errorf("permit(%q, %d) = %v, want %v", tc.role, tc.a, got, tc.want)
		}
	}
	for _, err := range []error{errReadOnly, errAdminOnly, errNoRole} {
		if status, code := classify(err); status != http.StatusForbidden || code != codeForbidden {
			t.Errorf("classify(%v) = %d %s, want 403 forbidden", err, status, code)
		}
	}
}

// roleEnv is a store seeded by an admin, and one token of the role under test
// named "caller". The comment and the view are recorded under that name, so
// the ownership rules pass and what is left to decide the answer is the role.
func roleEnv(t *testing.T, role string) *testEnv {
	t.Helper()
	e := newTestEnv(t)
	e.withToken(e.adminToken(), func() {
		e.label("ready")
		e.expect("POST", "/api/v1/issues", map[string]any{"title": "first", "description": "written once"}, http.StatusCreated, nil)
		e.expect("POST", "/api/v1/issues", map[string]any{"title": "second"}, http.StatusCreated, nil)
		e.expect("POST", "/api/v1/issues/TSK-1/comments", map[string]any{"body": "a note", "actor": "caller"}, http.StatusCreated, nil)
		e.expect("POST", "/api/v1/projects", map[string]any{"name": "Site", "slug": "site"}, http.StatusCreated, nil)
		e.expect("POST", "/api/v1/milestones", map[string]any{"project": "site", "name": "Launch"}, http.StatusCreated, nil)
		e.expect("POST", "/api/v1/views", map[string]any{
			"name": "Queue", "filter": map[string]any{"statuses": []string{"Todo"}}, "actor": "caller",
		}, http.StatusCreated, nil)
	})
	token, err := e.store.CreateToken("caller", role)
	if err != nil {
		t.Fatal(err)
	}
	e.token = token
	return e
}

func eventTotal(t *testing.T, st *store.Store) int {
	t.Helper()
	events, err := st.ListAllEvents(store.EventFilter{Limit: 1000, AllViews: true})
	if err != nil {
		t.Fatal(err)
	}
	return len(events)
}

// Every REST route, as each role. The expectation is stated here on its own
// terms and not read off the rule table: a GET answers every role, anything
// else is refused to a read-only token and open to an agent and an admin. A
// route added to the server without a row here fails the test.
func TestRolesOnEveryAPIRoute(t *testing.T) {
	cases := []struct {
		route string // the registered pattern
		path  string
		body  map[string]any
		ok    int // the answer to a role that may use the route
	}{
		{"GET /api/v1/issues", "/api/v1/issues", nil, 200},
		{"POST /api/v1/issues", "/api/v1/issues", map[string]any{"title": "new"}, 201},
		{"PATCH /api/v1/issues", "/api/v1/issues", map[string]any{"updates": []map[string]any{{"key": "TSK-1", "priority": 2}}}, 200},
		{"GET /api/v1/issues/{key}", "/api/v1/issues/TSK-1", nil, 200},
		{"PATCH /api/v1/issues/{key}", "/api/v1/issues/TSK-1", map[string]any{"priority": 3}, 200},
		{"POST /api/v1/issues/{key}/description", "/api/v1/issues/TSK-1/description", map[string]any{"append": "more"}, 200},
		{"GET /api/v1/issues/{key}/comments", "/api/v1/issues/TSK-1/comments", nil, 200},
		{"POST /api/v1/issues/{key}/comments", "/api/v1/issues/TSK-1/comments", map[string]any{"body": "hello"}, 201},
		{"PATCH /api/v1/comments/{id}", "/api/v1/comments/1", map[string]any{"body": "a note, revised"}, 200},
		{"GET /api/v1/issues/{key}/relations", "/api/v1/issues/TSK-1/relations", nil, 200},
		{"POST /api/v1/issues/{key}/relations", "/api/v1/issues/TSK-1/relations", map[string]any{"related": "TSK-2", "type": "blocks"}, 200},
		{"GET /api/v1/issues/{key}/events", "/api/v1/issues/TSK-1/events", nil, 200},
		{"GET /api/v1/events", "/api/v1/events", nil, 200},
		{"GET /api/v1/projects", "/api/v1/projects", nil, 200},
		{"POST /api/v1/projects", "/api/v1/projects", map[string]any{"name": "Second"}, 201},
		{"GET /api/v1/projects/{slug}", "/api/v1/projects/site", nil, 200},
		{"PATCH /api/v1/projects/{slug}", "/api/v1/projects/site", map[string]any{"status": "paused"}, 200},
		{"GET /api/v1/projects/{slug}/events", "/api/v1/projects/site/events", nil, 200},
		{"GET /api/v1/milestones", "/api/v1/milestones", nil, 200},
		{"POST /api/v1/milestones", "/api/v1/milestones", map[string]any{"project": "site", "name": "Beta"}, 201},
		{"GET /api/v1/milestones/{id}", "/api/v1/milestones/1", nil, 200},
		{"PATCH /api/v1/milestones/{id}", "/api/v1/milestones/1", map[string]any{"description": "the first cut"}, 200},
		{"GET /api/v1/milestones/{id}/events", "/api/v1/milestones/1/events", nil, 200},
		{"GET /api/v1/labels", "/api/v1/labels", nil, 200},
		{"POST /api/v1/labels", "/api/v1/labels", map[string]any{"name": "blocked"}, 201},
		{"GET /api/v1/statuses", "/api/v1/statuses", nil, 200},
		{"GET /api/v1/views", "/api/v1/views", nil, 200},
		{"POST /api/v1/views", "/api/v1/views", map[string]any{"name": "Mine", "filter": map[string]any{"statuses": []string{"Done"}}}, 201},
		{"GET /api/v1/views/{name}", "/api/v1/views/Queue", nil, 200},
		{"PATCH /api/v1/views/{name}", "/api/v1/views/Queue", map[string]any{"description": "the queue"}, 200},
		// The writes an agent keeps: renaming and archiving a project,
		// archiving an issue alone and in a batch, removing a relation.
		{"PATCH /api/v1/projects/{slug}", "/api/v1/projects/site", map[string]any{"name": "Site, renamed"}, 200},
		{"PATCH /api/v1/projects/{slug}", "/api/v1/projects/site", map[string]any{"archived": true}, 200},
		{"PATCH /api/v1/issues/{key}", "/api/v1/issues/TSK-2", map[string]any{"archived": true}, 200},
		{"PATCH /api/v1/issues", "/api/v1/issues", map[string]any{"updates": []map[string]any{{"key": "TSK-1", "archived": true}}}, 200},
		{"POST /api/v1/issues/{key}/relations", "/api/v1/issues/TSK-1/relations", map[string]any{"related": "TSK-2", "type": "blocks", "remove": true}, 200},
	}

	registered := map[string]bool{}
	for _, rt := range New(nil, "test").apiRoutes() {
		registered[rt.pattern] = false
	}
	for _, tc := range cases {
		if _, ok := registered[tc.route]; !ok {
			t.Fatalf("case %q names no registered route", tc.route)
		}
		registered[tc.route] = true
	}
	for pattern, covered := range registered {
		if !covered {
			t.Errorf("route %q has no role case", pattern)
		}
	}

	for _, role := range allRoles {
		t.Run(role, func(t *testing.T) {
			e := roleEnv(t, role)
			before := eventTotal(t, e.store)
			for _, tc := range cases {
				method, _, _ := strings.Cut(tc.route, " ")
				if method != "GET" && role == roleReadOnly {
					got := e.expectError(method, tc.path, tc.body, http.StatusForbidden, codeForbidden)
					if !strings.Contains(got.Error, "read-only") {
						t.Errorf("%s %s: refusal %q does not say the token is read-only", method, tc.path, got.Error)
					}
					continue
				}
				e.expect(method, tc.path, tc.body, tc.ok, nil)
			}
			if role == roleReadOnly {
				if after := eventTotal(t, e.store); after != before {
					t.Errorf("a read-only token left %d audit events behind", after-before)
				}
			}
		})
	}
}

// Replacing or clearing a description is the one write an agent is refused,
// alone and as a batch item, where the refusal is that item's result.
func TestRolesOnDescriptionReplace(t *testing.T) {
	bodies := map[string]map[string]any{
		"replace": {"description": "rewritten", "replace_description": true},
		"clear":   {"description": "", "replace_description": true},
	}
	for _, role := range allRoles {
		for name, body := range bodies {
			t.Run(role+" "+name, func(t *testing.T) {
				e := roleEnv(t, role)
				if role != roleAdmin {
					e.expectError("PATCH", "/api/v1/issues/TSK-1", body, http.StatusForbidden, codeForbidden)
					if role == roleAgent {
						item := map[string]any{"key": "TSK-1"}
						for k, v := range body {
							item[k] = v
						}
						var out issueBatchResponse
						e.expect("PATCH", "/api/v1/issues", map[string]any{"updates": []map[string]any{item}}, http.StatusOK, &out)
						if len(out.Results) != 1 || out.Results[0].OK || out.Results[0].Status != http.StatusForbidden || out.Results[0].Code != codeForbidden {
							t.Errorf("batch item = %+v, want a 403 forbidden result", out.Results)
						}
					}
					if got, _ := e.store.GetIssue("TSK-1"); got.Description != "written once" {
						t.Errorf("a refused %s changed the description to %q", name, got.Description)
					}
					return
				}
				var issue store.Issue
				e.expect("PATCH", "/api/v1/issues/TSK-1", body, http.StatusOK, &issue)
				if issue.Description != body["description"] {
					t.Errorf("description = %q, want %q", issue.Description, body["description"])
				}
			})
		}
	}
}

var (
	mcpReadTools  = []string{"get_issue", "list_activity", "list_issues", "list_labels", "list_milestones", "list_projects", "list_statuses", "list_views"}
	mcpWriteTools = []string{"add_comment", "save_issue", "save_milestone", "save_project", "save_relation", "save_view"}
)

// The MCP tool list is the role's own: a read-only token is offered the read
// tools only, and a write tool it calls anyway is not there to run.
func TestRolesOnMCPTools(t *testing.T) {
	writeCalls := map[string]map[string]any{
		"add_comment":    {"key": "TSK-1", "body": "hello"},
		"save_issue":     {"mode": "update", "key": "TSK-1", "priority": 1},
		"save_milestone": {"project": "site", "name": "Beta"},
		"save_project":   {"name": "Second"},
		"save_relation":  {"key": "TSK-1", "related": "TSK-2", "type": "relates"},
		"save_view":      {"mode": "create", "name": "Mine", "filter": map[string]any{"statuses": []string{"Done"}}},
	}
	readCalls := map[string]map[string]any{
		"get_issue":       {"key": "TSK-1"},
		"list_activity":   {},
		"list_issues":     {},
		"list_labels":     {},
		"list_milestones": {},
		"list_projects":   {},
		"list_statuses":   {},
		"list_views":      {},
	}
	for _, role := range allRoles {
		t.Run(role, func(t *testing.T) {
			e := roleEnv(t, role)
			session := mcpSessionAs(t, e.store, "caller-mcp", role)
			tools, err := session.ListTools(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, tool := range tools.Tools {
				names = append(names, tool.Name)
				// What a read-only token is offered and what is annotated
				// read-only are the same set.
				readOnly := tool.Annotations != nil && tool.Annotations.ReadOnlyHint
				if readOnly != slices.Contains(mcpReadTools, tool.Name) {
					t.Errorf("%s: read-only annotation = %v", tool.Name, readOnly)
				}
			}
			slices.Sort(names)
			want := slices.Clone(mcpReadTools)
			if role != roleReadOnly {
				want = append(want, mcpWriteTools...)
				slices.Sort(want)
			}
			if !slices.Equal(names, want) {
				t.Errorf("tools = %v\nwant    %v", names, want)
			}

			for name, args := range readCalls {
				if res := callTool(t, session, name, args, nil); res.IsError {
					t.Errorf("%s refused: %v", name, res.Content)
				}
			}
			before := eventTotal(t, e.store)
			for _, name := range mcpWriteTools {
				res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: writeCalls[name]})
				refused := err != nil || res.IsError
				if refused != (role == roleReadOnly) {
					t.Errorf("%s as %s: refused = %v (%v)", name, role, refused, err)
				}
			}
			if role == roleReadOnly {
				if after := eventTotal(t, e.store); after != before {
					t.Errorf("a read-only token left %d audit events behind over MCP", after-before)
				}
			}

			msg := ""
			if role != roleReadOnly {
				res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "save_issue", Arguments: map[string]any{
					"mode": "update", "key": "TSK-1", "description": "rewritten", "replace_description": true,
				}})
				if err != nil {
					t.Fatal(err)
				}
				if res.IsError {
					msg = fmt.Sprint(res.Content[0].(*mcp.TextContent).Text)
				}
				if (role == roleAgent) != strings.Contains(msg, "[forbidden]") {
					t.Errorf("replace_description as %s = %q", role, msg)
				}
			}
		})
	}
}

// The board for each role: a read-only token signs in and reads every page,
// is shown no form that changes anything, and is refused every form post.
func TestRolesOnTheBoard(t *testing.T) {
	posts := []struct {
		route, path string
		form        url.Values
	}{
		{"POST /ui/issue/{key}/comments", "/ui/issue/TSK-1/comments", url.Values{"body": {"from the board"}}},
		{"POST /ui/issue/{key}/action", "/ui/issue/TSK-1/action", url.Values{"expected_version": {"0"}, "status": {"Todo"}}},
		{"POST /ui/views", "/ui/views", url.Values{"name": {"Mine"}, "status": {"Done"}, "shared": {"on"}}},
		{"POST /ui/view/{name}", "/ui/view/Queue", url.Values{"name": {"Queue"}, "status": {"Todo"}, "description": {"edited"}, "shared": {"on"}}},
	}
	// controls are the write controls a page shows a role that may write, and
	// must not show one that may not. A page with none listed is itself a form
	// for a change, and is refused outright.
	pages := []struct {
		route, path string
		controls    []string
	}{
		{"GET /{$}", "/", []string{`href="/ui/views/new"`}},
		{"GET /ui/issue/{key}", "/ui/issue/TSK-1", []string{`method="post"`, "use as reply", "Comment</button>"}},
		{"GET /ui/view/{name}", "/ui/view/Queue", []string{`method="post"`, `href="/ui/views/new"`, "edit view"}},
		{"GET /ui/views/new", "/ui/views/new", nil},
		{"GET /ui/view/{name}/edit", "/ui/view/Queue/edit", nil},
	}
	registered := map[string]bool{}
	for _, rt := range New(nil, "test").uiRoutes() {
		registered[rt.pattern] = false
	}
	for _, p := range posts {
		registered[p.route] = true
	}
	for _, p := range pages {
		registered[p.route] = true
	}
	for pattern, covered := range registered {
		if !covered {
			t.Errorf("web route %q has no role case", pattern)
		}
	}

	for _, role := range allRoles {
		t.Run(role, func(t *testing.T) {
			e := roleEnv(t, role)
			// TSK-1 sits in the view, so its page has a row to show a form on.
			status := "Todo"
			if _, err := e.store.UpdateIssue("TSK-1", store.IssuePatch{Status: &status}, "seed"); err != nil {
				t.Fatal(err)
			}
			ts := httptest.NewServer(e.server.Handler())
			t.Cleanup(ts.Close)
			jar, err := cookiejar.New(nil)
			if err != nil {
				t.Fatal(err)
			}
			client := &http.Client{Jar: jar}
			noFollow := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			signIn(t, ts.URL, client, e.token)

			canWrite := role != roleReadOnly
			for _, p := range pages {
				code, body := fetch(t, client, ts.URL+p.path)
				if p.controls == nil && !canWrite {
					if code != http.StatusForbidden || !strings.Contains(body, "read-only") {
						t.Errorf("GET %s = %d %q, want 403 naming the read-only token", p.path, code, strings.TrimSpace(body))
					}
					continue
				}
				if code != http.StatusOK {
					t.Errorf("GET %s = %d, want 200", p.path, code)
					continue
				}
				for _, control := range p.controls {
					if strings.Contains(body, control) != canWrite {
						t.Errorf("GET %s as %s: %q shown = %v, want %v", p.path, role, control, !canWrite, canWrite)
					}
				}
			}

			before := eventTotal(t, e.store)
			for _, p := range posts {
				form := url.Values{}
				for k, v := range p.form {
					form[k] = v
				}
				if p.path == "/ui/issue/TSK-1/action" {
					issue, err := e.store.GetIssue("TSK-1")
					if err != nil {
						t.Fatal(err)
					}
					form.Set("expected_version", fmt.Sprint(issue.Version))
					form.Set("status", "Done")
				}
				// A form post that worked answers with a redirect back to a
				// page; a refused one answers 403 with the reason.
				resp, err := noFollow.PostForm(ts.URL+p.path, form)
				if err != nil {
					t.Fatal(err)
				}
				reason, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				if !canWrite {
					if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(reason), "read-only") {
						t.Errorf("POST %s = %d %q, want 403 naming the read-only token", p.path, resp.StatusCode, strings.TrimSpace(string(reason)))
					}
					continue
				}
				if resp.StatusCode != http.StatusSeeOther {
					t.Errorf("POST %s as %s = %d: %s", p.path, role, resp.StatusCode, strings.TrimSpace(string(reason)))
				}
			}
			after := eventTotal(t, e.store)
			if !canWrite && after != before {
				t.Errorf("a read-only token left %d audit events behind on the board", after-before)
			}
			if canWrite && after-before != len(posts) {
				t.Errorf("%s made %d changes from %d form posts", role, after-before, len(posts))
			}
		})
	}
}
