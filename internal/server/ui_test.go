package server

import (
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mikedclarke/trackd/internal/store"
)

func newUIEnv(t *testing.T) (*httptest.Server, *http.Client, string, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	token, err := st.CreateToken("pm", "agent")
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(New(st, "test").Handler())
	t.Cleanup(ts.Close)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return ts, &http.Client{Jar: jar}, token, st
}

func fetch(t *testing.T, client *http.Client, url string) (int, string) {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

func TestUILoginFlow(t *testing.T) {
	ts, client, token, _ := newUIEnv(t)

	// Unauthenticated board requests land on the login page.
	code, body := fetch(t, client, ts.URL+"/")
	if code != http.StatusOK || !strings.Contains(body, "Paste an API token") {
		t.Fatalf("unauthenticated / -> %d, login page not shown", code)
	}

	resp, err := client.PostForm(ts.URL+"/ui/login", url.Values{"token": {"td_wrong"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("bad token login = %d, want 401", resp.StatusCode)
	}

	resp, err = client.PostForm(ts.URL+"/ui/login", url.Values{"token": {token}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	code, body = fetch(t, client, ts.URL+"/")
	if code != http.StatusOK || !strings.Contains(body, "No issues yet") {
		t.Fatalf("board after login = %d", code)
	}

	// Sign out clears the cookie.
	code, _ = fetch(t, client, ts.URL+"/ui/logout")
	if code != http.StatusOK {
		t.Fatalf("logout = %d", code)
	}
	_, body = fetch(t, client, ts.URL+"/")
	if !strings.Contains(body, "Paste an API token") {
		t.Error("board reachable after logout")
	}
}

// The cookie must hold an opaque session id, never the API token itself: a
// stolen cookie is then worth a session this server can forget, not a
// credential that works against every interface.
func TestUISessionCookieIsOpaque(t *testing.T) {
	ts, client, token, st := newUIEnv(t)
	resp, err := client.PostForm(ts.URL+"/ui/login", url.Values{"token": {token}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	base, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	cookies := client.Jar.Cookies(base)
	if len(cookies) != 1 || cookies[0].Name != uiCookie {
		t.Fatalf("cookies = %+v", cookies)
	}
	value := cookies[0].Value
	if value == token || strings.HasPrefix(value, "td_") {
		t.Fatal("session cookie carries the API token")
	}
	if _, err := st.VerifyToken(value); err == nil {
		t.Fatal("session cookie value is a usable token")
	}
	// Signing out forgets the session, so replaying the cookie fails.
	if _, err := client.Get(ts.URL + "/ui/logout"); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("GET", ts.URL+"/", nil)
	req.AddCookie(&http.Cookie{Name: uiCookie, Value: value})
	bare := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	replay, err := bare.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	replay.Body.Close()
	if replay.StatusCode != http.StatusSeeOther {
		t.Errorf("replayed session = %d, want a redirect to login", replay.StatusCode)
	}
}

// A proxy that terminates TLS tells us over X-Forwarded-Proto, and the cookie
// has to be marked Secure when it does.
func TestUICookieSecureBehindTLSProxy(t *testing.T) {
	for _, tc := range []struct {
		name       string
		header     string
		wantSecure bool
	}{
		{"plain http", "", false},
		{"forwarded https", "https", true},
		{"forwarded https mixed case", "HTTPS", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, _, token, _ := newUIEnv(t)
			form := url.Values{"token": {token}}
			req, err := http.NewRequest("POST", ts.URL+"/ui/login", strings.NewReader(form.Encode()))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			if tc.header != "" {
				req.Header.Set("X-Forwarded-Proto", tc.header)
			}
			client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			cookies := resp.Cookies()
			if len(cookies) != 1 {
				t.Fatalf("cookies = %+v", cookies)
			}
			if cookies[0].Secure != tc.wantSecure {
				t.Errorf("Secure = %v, want %v", cookies[0].Secure, tc.wantSecure)
			}
			if !cookies[0].HttpOnly {
				t.Error("session cookie is not HttpOnly")
			}
		})
	}
}

func TestUIBoardAndIssue(t *testing.T) {
	ts, client, token, st := newUIEnv(t)
	if _, err := st.CreateProject(store.ProjectInput{
		Name:       "Site Rebuild",
		StartDate:  "2026-09-01",
		TargetDate: "2026-12-01",
	}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.EnsureLabel("agent-ready", "", "pm"); err != nil {
		t.Fatal(err)
	}
	issue, _, err := st.CreateIssue(store.IssueInput{
		Title:       "Fix <script>alert(1)</script> header",
		Description: "line one\n<b>not bold</b>",
		Status:      "Todo",
		Priority:    1,
		Project:     "site-rebuild",
		Assignee:    "engineer",
		Labels:      []string{"agent-ready"},
	}, "pm")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.AddComment(issue.Key, store.CommentInput{Body: "handoff <i>note</i>"}, "seo"); err != nil {
		t.Fatal(err)
	}

	resp, err := client.PostForm(ts.URL+"/ui/login", url.Values{"token": {token}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	code, body := fetch(t, client, ts.URL+"/")
	if code != http.StatusOK {
		t.Fatalf("board = %d", code)
	}
	for _, want := range []string{"TSK-1", "P1", "agent-ready", "site-rebuild", "Todo", "engineer"} {
		if !strings.Contains(body, want) {
			t.Errorf("board missing %q", want)
		}
	}
	// html/template must escape hostile titles.
	if strings.Contains(body, "<script>alert(1)</script>") {
		t.Error("board did not escape issue title")
	}

	code, body = fetch(t, client, ts.URL+"/ui/issue/TSK-1")
	if code != http.StatusOK {
		t.Fatalf("issue page = %d", code)
	}
	// version, assignee and the project's dates sit beside their neighbours.
	for _, want := range []string{"TSK-1", "P1 urgent", "handoff", "issue.created", "seo",
		"version", "engineer", "2026-09-01", "2026-12-01"} {
		if !strings.Contains(body, want) {
			t.Errorf("issue page missing %q", want)
		}
	}
	if strings.Contains(body, "<b>not bold</b>") || strings.Contains(body, "<i>note</i>") {
		t.Error("issue page did not escape description or comment")
	}

	code, _ = fetch(t, client, ts.URL+"/ui/issue/TSK-99")
	if code != http.StatusNotFound {
		t.Errorf("missing issue page = %d, want 404", code)
	}

	// Filters narrow the board.
	code, body = fetch(t, client, ts.URL+"/?project=site-rebuild")
	if code != http.StatusOK || !strings.Contains(body, "TSK-1") {
		t.Errorf("filtered board = %d", code)
	}
	code, body = fetch(t, client, ts.URL+"/?label=agent-ready")
	if code != http.StatusOK || !strings.Contains(body, "TSK-1") {
		t.Errorf("label-filtered board = %d", code)
	}
	code, body = fetch(t, client, ts.URL+"/?assignee=engineer")
	if code != http.StatusOK || !strings.Contains(body, "TSK-1") {
		t.Errorf("assignee-filtered board = %d", code)
	}
	// A filter naming nothing can only come from a hand-edited URL, and it is
	// the caller's mistake, not the server's.
	code, _ = fetch(t, client, ts.URL+"/?project=no-such-project")
	if code != http.StatusBadRequest {
		t.Errorf("board with an unknown project = %d, want 400", code)
	}

	// The stylesheet is served without auth (it is static and harmless).
	code, body = fetch(t, client, ts.URL+"/ui/static/style.css")
	if code != http.StatusOK || !strings.Contains(body, "--accent") {
		t.Errorf("stylesheet = %d", code)
	}
}

// A durable session means a server restart no longer signs every browser out:
// the same cookie works against a new process over the same store.
func TestUISessionSurvivesRestart(t *testing.T) {
	ts, client, token, st := newUIEnv(t)
	resp, err := client.PostForm(ts.URL+"/ui/login", url.Values{"token": {token}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	base, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	cookies := client.Jar.Cookies(base)
	if len(cookies) != 1 {
		t.Fatalf("cookies = %+v", cookies)
	}
	ts.Close()

	restarted := httptest.NewServer(New(st, "test").Handler())
	defer restarted.Close()
	req, err := http.NewRequest("GET", restarted.URL+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(cookies[0])
	bare := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	reply, err := bare.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer reply.Body.Close()
	if reply.StatusCode != http.StatusOK {
		t.Errorf("board after restart = %d, want 200", reply.StatusCode)
	}
}

func TestUICommentForm(t *testing.T) {
	ts, client, token, st := newUIEnv(t)
	issue, _, err := st.CreateIssue(store.IssueInput{Title: "Comment target", Status: "Todo"}, "pm")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.PostForm(ts.URL+"/ui/login", url.Values{"token": {token}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	resp, err = client.PostForm(ts.URL+"/ui/issue/"+issue.Key+"/comments", url.Values{"body": {"Approved: ship it"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	comments, err := st.ListComments(issue.Key)
	if err != nil {
		t.Fatal(err)
	}
	if len(comments) != 1 || comments[0].Body != "Approved: ship it" {
		t.Fatalf("comments = %+v", comments)
	}
	// The comment is attributed to the signed-in token, not typed identity.
	if comments[0].Actor != "pm" {
		t.Errorf("actor = %q, want pm", comments[0].Actor)
	}
	code, body := fetch(t, client, ts.URL+"/ui/issue/"+issue.Key)
	if code != http.StatusOK || !strings.Contains(body, "Approved: ship it") {
		t.Errorf("issue page after comment = %d, comment not shown", code)
	}
	if !strings.Contains(body, "commenting as pm") {
		t.Error("issue page does not name the signed-in token")
	}

	// A CRLF body (how a browser form-posts a textarea) is stored with LF,
	// matching what an API client would send.
	resp, err = client.PostForm(ts.URL+"/ui/issue/"+issue.Key+"/comments", url.Values{"body": {"line one\r\nline two"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	comments, err = st.ListComments(issue.Key)
	if err != nil {
		t.Fatal(err)
	}
	if len(comments) != 2 || comments[1].Body != "line one\nline two" {
		t.Fatalf("CRLF comment stored as %q", comments[len(comments)-1].Body)
	}

	// An empty body posts nothing and lands back on the issue.
	resp, err = client.PostForm(ts.URL+"/ui/issue/"+issue.Key+"/comments", url.Values{"body": {"   "}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if comments, err = st.ListComments(issue.Key); err != nil || len(comments) != 2 {
		t.Errorf("blank comment stored: %v %d", err, len(comments))
	}
}

func TestUICommentRequiresSession(t *testing.T) {
	ts, _, _, st := newUIEnv(t)
	issue, _, err := st.CreateIssue(store.IssueInput{Title: "Comment target", Status: "Todo"}, "pm")
	if err != nil {
		t.Fatal(err)
	}
	bare := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := bare.PostForm(ts.URL+"/ui/issue/"+issue.Key+"/comments", url.Values{"body": {"drive-by"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Errorf("unauthenticated comment = %d, want a redirect to login", resp.StatusCode)
	}
	if comments, err := st.ListComments(issue.Key); err != nil || len(comments) != 0 {
		t.Errorf("unauthenticated comment stored: %v %d", err, len(comments))
	}
}

func TestUICommentRefusesCrossOrigin(t *testing.T) {
	ts, client, token, st := newUIEnv(t)
	issue, _, err := st.CreateIssue(store.IssueInput{Title: "Comment target", Status: "Todo"}, "pm")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.PostForm(ts.URL+"/ui/login", url.Values{"token": {token}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	form := url.Values{"body": {"forged"}}
	req, err := http.NewRequest("POST", ts.URL+"/ui/issue/"+issue.Key+"/comments", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("cross-origin comment = %d, want 403", resp.StatusCode)
	}
	if comments, err := st.ListComments(issue.Key); err != nil || len(comments) != 0 {
		t.Errorf("cross-origin comment stored: %v %d", err, len(comments))
	}

	// The same-origin form post, which sends a matching Origin, still works,
	// as does a proxied post whose Origin names the forwarded host.
	req, err = http.NewRequest("POST", ts.URL+"/ui/issue/"+issue.Key+"/comments", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://tracker.example")
	req.Header.Set("X-Forwarded-Host", "tracker.example")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if comments, err := st.ListComments(issue.Key); err != nil || len(comments) != 1 {
		t.Errorf("forwarded-host comment not stored: %v %d", err, len(comments))
	}
}

// The board reads one page of at most maxIssueLimit issues. Past that it says
// how many there are in all instead of dropping the rest without a word.
func TestUIBoardStatesItsCap(t *testing.T) {
	ts, client, token, st := newUIEnv(t)
	for range maxIssueLimit + 2 {
		if _, _, err := st.CreateIssue(store.IssueInput{Title: "bulk", Status: "Todo"}, ""); err != nil {
			t.Fatal(err)
		}
	}
	resp, err := client.PostForm(ts.URL+"/ui/login", url.Values{"token": {token}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	code, body := fetch(t, client, ts.URL+"/")
	if code != http.StatusOK {
		t.Fatalf("board = %d", code)
	}
	want := fmt.Sprintf("showing %d of %d issues", maxIssueLimit, maxIssueLimit+2)
	if !strings.Contains(body, want) {
		t.Errorf("board over the cap does not say %q", want)
	}
	// Under the cap the count is the plain one.
	code, body = fetch(t, client, ts.URL+"/?assignee=nobody")
	if code != http.StatusOK || strings.Contains(body, "showing") || !strings.Contains(body, "0 issues") {
		t.Errorf("board under the cap = %d, want the plain count", code)
	}
}

// Every UI form post, the sign-in included, refuses a cross-site request
// before it writes anything, and still takes a same-origin post, one through a
// proxy that forwards its public host, and a non-browser post.
func TestUIPostsRefuseCrossSite(t *testing.T) {
	e := newTestEnv(t)
	var issue store.Issue
	e.expect("POST", "/api/v1/issues", map[string]any{"title": "target"}, http.StatusCreated, &issue)
	e.label("ready")
	e.expect("POST", "/api/v1/views", map[string]any{"name": "Queue", "filter": map[string]any{"labels": []string{"ready"}}}, http.StatusCreated, nil)
	routes := []struct {
		path string
		form url.Values
	}{
		{"/ui/login", url.Values{"token": {e.token}}},
		{"/ui/issue/" + issue.Key + "/comments", url.Values{"body": {"posted"}}},
		{"/ui/issue/" + issue.Key + "/action", url.Values{"expected_version": {"1"}, "body": {"posted"}}},
		{"/ui/views", url.Values{"name": {"Second"}, "label": {"ready"}}},
		{"/ui/view/Queue", url.Values{"name": {"Queue"}, "label": {"ready"}, "description": {"posted"}}},
	}
	send := func(path string, form url.Values, headers map[string]string) *http.Response {
		t.Helper()
		req, err := http.NewRequest("POST", e.url+path, strings.NewReader(form.Encode()))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Authorization", "Bearer "+e.token)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}

	refused := []map[string]string{
		{"Sec-Fetch-Site": "cross-site"},
		{"Sec-Fetch-Site": "same-site", "Origin": "https://other.example"},
		{"Origin": "https://evil.example"},
	}
	for _, headers := range refused {
		for _, route := range routes {
			resp := send(route.path, route.form, headers)
			if resp.StatusCode != http.StatusForbidden || resp.Header.Get("Set-Cookie") != "" {
				t.Errorf("POST %s with %v = %d (cookie %v), want 403 and no cookie", route.path, headers, resp.StatusCode, resp.Header.Get("Set-Cookie") != "")
			}
		}
	}
	if comments, err := e.store.ListComments(issue.Key); err != nil || len(comments) != 0 {
		t.Errorf("refused posts stored %d comment(s), %v", len(comments), err)
	}
	if views, err := e.store.ListViews("pm", true, false); err != nil || len(views) != 1 || views[0].Description != "" {
		t.Errorf("refused posts changed the views: %+v, %v", views, err)
	}

	allowed := []map[string]string{
		{"Sec-Fetch-Site": "same-origin"},
		{"Origin": "https://tracker.example", "X-Forwarded-Host": "tracker.example"},
		nil,
	}
	for _, headers := range allowed {
		for _, route := range routes {
			if resp := send(route.path, route.form, headers); resp.StatusCode == http.StatusForbidden {
				t.Errorf("POST %s with %v = 403, want it let through", route.path, headers)
			}
		}
	}
}

// With base_url set, a post whose Origin is that URL's origin is trusted even
// when a proxy rewrote Host and forwarded nothing.
func TestUIPostTrustsBaseURLOrigin(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.SetSetting("base_url", "https://tracker.example/board"); err != nil {
		t.Fatal(err)
	}
	token, err := st.CreateToken("pm", "agent")
	if err != nil {
		t.Fatal(err)
	}
	issue, _, err := st.CreateIssue(store.IssueInput{Title: "target"}, "pm")
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(New(st, "test").Handler())
	t.Cleanup(ts.Close)
	for _, tc := range []struct {
		origin string
		want   int
	}{
		{"https://tracker.example", http.StatusSeeOther},
		{"https://tracker.example:8443", http.StatusForbidden},
		{"http://tracker.example", http.StatusForbidden},
	} {
		req, err := http.NewRequest("POST", ts.URL+"/ui/issue/"+issue.Key+"/comments", strings.NewReader(url.Values{"body": {"from the proxy"}}.Encode()))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Origin", tc.origin)
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("comment with Origin %s = %d, want %d", tc.origin, resp.StatusCode, tc.want)
		}
	}
}

// A sign-in check that could not be made shows an error page. Sending the
// person to the sign-in form would blame their token, which is fine.
func TestUISignInFaultIsAnErrorPage(t *testing.T) {
	for _, tc := range []struct {
		name, table string
		request     func(t *testing.T, client *http.Client, base, token string) *http.Response
	}{
		{"session cookie", "ui_sessions", func(t *testing.T, client *http.Client, base, _ string) *http.Response {
			resp, err := client.Get(base + "/")
			if err != nil {
				t.Fatal(err)
			}
			return resp
		}},
		{"bearer token", "tokens", func(t *testing.T, client *http.Client, base, token string) *http.Response {
			req, err := http.NewRequest("GET", base+"/", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := (&http.Client{CheckRedirect: client.CheckRedirect}).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			return resp
		}},
		{"sign-in form", "tokens", func(t *testing.T, client *http.Client, base, token string) *http.Response {
			resp, err := client.PostForm(base+"/ui/login", url.Values{"token": {token}})
			if err != nil {
				t.Fatal(err)
			}
			return resp
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, client, token, st := newUIEnv(t)
			signIn(t, ts.URL, client, token)
			client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			breakTable(t, st, tc.table)
			resp := tc.request(t, client, ts.URL, token)
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusInternalServerError || strings.TrimSpace(string(body)) != "internal error" {
				t.Errorf("answer = %d to %q, body %q; want a 500 error page", resp.StatusCode, resp.Header.Get("Location"), body)
			}
		})
	}
}
