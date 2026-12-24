package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/mikedclarke/trackd/internal/client"
	"github.com/mikedclarke/trackd/internal/store"
)

func TestExitCode(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"success", nil, 0},
		{"usage", usagef("bad flag"), 2},
		{"help", flag.ErrHelp, 0},
		{"validation", &client.APIError{Status: 400, Code: "validation"}, 2},
		{"invalid reference", &client.APIError{Status: 422, Code: "invalid_ref"}, 2},
		{"not found", &client.APIError{Status: 404, Code: "not_found"}, 3},
		{"unauthorized", &client.APIError{Status: 401, Code: "internal"}, 4},
		{"forbidden", &client.APIError{Status: 403, Code: "internal"}, 4},
		{"conflict", &client.APIError{Status: 409, Code: "conflict"}, 5},
		{"version conflict", &client.APIError{Status: 409, Code: "version_conflict"}, 5},
		{"busy", &client.APIError{Status: 503, Code: "busy"}, 6},
		{"server error", &client.APIError{Status: 500, Code: "internal"}, 6},
		{"unreachable", &client.TransportError{Op: "GET /", Err: errors.New("connection refused")}, 6},
		{"teapot", &client.APIError{Status: 418, Code: "internal"}, 1},
		{"anything else", errors.New("boom"), 1},
		// The server-side commands, which write the file directly.
		{"database locked", openError("trackd.db", fmt.Errorf("trackd.db.lock: %w", store.ErrLocked)), 5},
		{"export target exists", &os.PathError{Op: "open", Path: "dump.jsonl", Err: os.ErrExist}, 5},
		{"export published over", &os.LinkError{Op: "link", Old: "dump.jsonl.partial", New: "dump.jsonl", Err: syscall.EEXIST}, 5},
		{"restore target exists", fmt.Errorf("refusing to overwrite existing database trackd.db (%w)", os.ErrExist), 5},
		{"unverified dump", fmt.Errorf("dump.jsonl: %w; pass --unverified to import it anyway", store.ErrUnverifiedDump), 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := exitCode(tc.err); got != tc.want {
				t.Errorf("exitCode(%v) = %d, want %d", tc.err, got, tc.want)
			}
		})
	}
}

func TestErrorObject(t *testing.T) {
	obj := errorObject(&client.APIError{Status: 409, Code: "description_replace", Message: "description replace refused"})
	if obj["code"] != "description_replace" || obj["status"] != 409 || obj["exit"] != 5 {
		t.Errorf("api error object = %v", obj)
	}
	if obj["error"] != "description replace refused" {
		t.Errorf("message = %v", obj["error"])
	}
	obj = errorObject(usagef("no such flag"))
	if obj["code"] != "usage" || obj["exit"] != 2 || obj["error"] != "no such flag" {
		t.Errorf("usage error object = %v", obj)
	}
	obj = errorObject(&client.TransportError{Op: "GET /", Err: errors.New("connection refused")})
	if obj["code"] != "unreachable" || obj["exit"] != 6 {
		t.Errorf("transport error object = %v", obj)
	}
}

// A mistyped flag is a mistake in the command line, so it exits 2 as a usage
// error like an unknown command already does, not 1, which scripts read as
// "trackd itself went wrong".
func TestUndefinedFlagIsAUsageError(t *testing.T) {
	cases := []struct {
		name string
		args []string
		n    int
	}{
		{"no positional", []string{"--frobnicate", "x"}, 0},
		{"with a key", []string{"TSK-1", "--frobnicate", "x"}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := flag.NewFlagSet("issue list", flag.ContinueOnError)
			addCommon(fs)
			_, err := parseArgs(fs, tc.args, tc.n, "trackd issue list [flags]")
			var usage *usageError
			if !errors.As(err, &usage) {
				t.Fatalf("undefined flag = %v, want a usage error", err)
			}
			if !strings.Contains(err.Error(), "frobnicate") {
				t.Errorf("message = %q, want it to name the flag", err.Error())
			}
			// Both output shapes: the exit code a plain caller reads, and the
			// error object a --json caller parses off stdout.
			if got := exitCode(err); got != 2 {
				t.Errorf("exit code = %d, want 2", got)
			}
			obj := errorObject(err)
			if obj["code"] != "usage" || obj["exit"] != 2 {
				t.Errorf("--json error object = %v", obj)
			}
		})
	}

	// A help request is not a failure: it carries flag.ErrHelp, the usage was
	// already printed, and it exits 0 so a script piping `--help` does not read
	// it as an error.
	fs := flag.NewFlagSet("issue list", flag.ContinueOnError)
	addCommon(fs)
	err := parseFlags(fs, []string{"--help"}, "trackd issue list [flags]")
	if !errors.Is(err, flag.ErrHelp) || exitCode(err) != 0 {
		t.Errorf("--help = %v (exit %d), want flag.ErrHelp and exit 0", err, exitCode(err))
	}
}

// Replacing a description is refused to an agent token, and the CLI reports
// that refusal as an auth failure rather than something to retry.
func TestForbiddenExitsFour(t *testing.T) {
	err := &client.APIError{
		Status:  403,
		Code:    "forbidden",
		Message: "replacing a description needs an admin token; agents use append",
	}
	if got := exitCode(err); got != 4 {
		t.Errorf("exit code = %d, want 4", got)
	}
	obj := errorObject(err)
	if obj["code"] != "forbidden" || obj["exit"] != 4 || obj["status"] != 403 {
		t.Errorf("error object = %v", obj)
	}
}

func TestWantsJSON(t *testing.T) {
	cases := []struct {
		args []string
		want bool
	}{
		{[]string{"issue", "list"}, false},
		{[]string{"issue", "list", "--json"}, true},
		{[]string{"issue", "show", "-json", "TSK-1"}, true},
		{[]string{"issue", "list", "--json=true"}, true},
		{[]string{"issue", "comment", "TSK-1", "--body", "--json"}, true}, // conservative: a shape, not a value
		{[]string{"issue", "list", "--", "--json"}, false},
	}
	for _, tc := range cases {
		if got := wantsJSON(tc.args); got != tc.want {
			t.Errorf("wantsJSON(%v) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

// withStdin points os.Stdin at a pipe holding text for the duration of fn.
func withStdin(t *testing.T, text string, fn func()) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stdin
	os.Stdin = r
	defer func() { os.Stdin = saved; r.Close() }()
	if _, err := w.WriteString(text); err != nil {
		t.Fatal(err)
	}
	w.Close()
	fn()
}

func TestReadValue(t *testing.T) {
	got, err := readValue("description", "plain text")
	if err != nil || got != "plain text" {
		t.Errorf("literal value = %q, %v", got, err)
	}

	// Stdin comes back exactly as sent: a caller that writes a body and reads
	// it back must not see a missing newline and take it for a failed write.
	for _, sent := range []string{"piped body\n", "piped body", "two lines\nend\n\n", "\tindented\r\n"} {
		withStdin(t, sent, func() {
			got, err := readValue("description", "-")
			if err != nil || got != sent {
				t.Errorf("stdin %q came back as %q, %v", sent, got, err)
			}
		})
	}

	// An empty pipe is a command that produced nothing, never an instruction
	// to blank the field.
	for _, empty := range []string{"", "\n\n", "   \n"} {
		withStdin(t, empty, func() {
			_, err := readValue("body", "-")
			var usage *usageError
			if !errors.As(err, &usage) {
				t.Errorf("readValue with %q on stdin = %v, want a usage error", empty, err)
			}
			if exitCode(err) != 2 {
				t.Errorf("empty stdin exit code = %d, want 2", exitCode(err))
			}
		})
	}
}

func TestEmptyStringIsNeverAValue(t *testing.T) {
	newSet := func() (*flag.FlagSet, *stringSlice) {
		fs := flag.NewFlagSet("issue update", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		fs.String("project", "", "")
		fs.String("title", "", "")
		fs.Bool("clear-project", false, "")
		var labels stringSlice
		fs.Var(&labels, "add-label", "")
		return fs, &labels
	}

	fs, _ := newSet()
	keys, err := parseArgs(fs, []string{"TSK-1", "--project", ""}, 1, "usage")
	var usage *usageError
	if !errors.As(err, &usage) {
		t.Fatalf("empty --project = %v (keys %v), want a usage error", err, keys)
	}
	if exitCode(err) != 2 {
		t.Errorf("exit code = %d, want 2", exitCode(err))
	}
	if want := "--project was given an empty value; use --clear-project to clear the field"; err.Error() != want {
		t.Errorf("message = %q, want %q", err.Error(), want)
	}

	// A flag with no --clear- twin says so without inventing one.
	fs, _ = newSet()
	_, err = parseArgs(fs, []string{"TSK-1", "--title", ""}, 1, "usage")
	if err == nil || err.Error() != "--title was given an empty value" {
		t.Errorf("empty --title = %v", err)
	}

	// The same rule applies to one element of a repeatable flag.
	fs, _ = newSet()
	_, err = parseArgs(fs, []string{"TSK-1", "--add-label", "seo", "--add-label", ""}, 1, "usage")
	if !errors.As(err, &usage) {
		t.Errorf("empty --add-label = %v, want a usage error", err)
	}

	// Clearing is explicit and always allowed.
	fs, _ = newSet()
	if _, err := parseArgs(fs, []string{"TSK-1", "--clear-project"}, 1, "usage"); err != nil {
		t.Errorf("--clear-project = %v, want no error", err)
	}
}

func TestFlagsMayPrecedeThePositionalKey(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"key first", []string{"TSK-1", "--status", "Done", "--json"}},
		{"key last", []string{"--status", "Done", "--json", "TSK-1"}},
		{"key in the middle", []string{"--json", "TSK-1", "--status", "Done"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := flag.NewFlagSet("issue update", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			status := fs.String("status", "", "")
			jsonOut := fs.Bool("json", false, "")
			keys, err := parseArgs(fs, tc.args, 1, "trackd issue update <key>")
			if err != nil {
				t.Fatal(err)
			}
			if len(keys) != 1 || keys[0] != "TSK-1" {
				t.Errorf("keys = %v", keys)
			}
			if *status != "Done" || !*jsonOut {
				t.Errorf("status = %q, json = %v", *status, *jsonOut)
			}
		})
	}
}

func TestWrongNumberOfPositionalsIsAUsageError(t *testing.T) {
	fs := flag.NewFlagSet("issue show", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	addCommon(fs)
	for _, args := range [][]string{{}, {"TSK-1", "TSK-2"}} {
		_, err := parseArgs(fs, args, 1, "trackd issue show <key>")
		if exitCode(err) != 2 {
			t.Errorf("parseArgs(%v) = %v, want a usage error", args, err)
		}
	}
}

// The health report is a loose map, so the human table has to render a missing
// field rather than invent a zero for it.
func TestHealthRows(t *testing.T) {
	report := map[string]any{
		"status": "ok", "version": "abc1234", "schema": float64(3),
		"backup":    map[string]any{"last_at": "2026-09-06T07:31:47Z", "age_seconds": float64(90)},
		"integrity": map[string]any{"ok": true, "checked_at": "2026-09-06T07:31:47Z"},
	}
	if got := healthField(report, "schema"); got != "3" {
		t.Errorf("schema = %q, want 3", got)
	}
	if got := healthField(report, "nothing"); got != "-" {
		t.Errorf("missing field = %q, want a dash", got)
	}
	if got := healthBackup(healthSection(report, "backup")); got != "1m30s ago (2026-09-06T07:31:47Z)" {
		t.Errorf("backup row = %q", got)
	}
	if got := healthIntegrity(healthSection(report, "integrity")); got != "ok (checked 2026-09-06T07:31:47Z)" {
		t.Errorf("integrity row = %q", got)
	}

	degraded := map[string]any{"backup": map[string]any{}, "integrity": map[string]any{"ok": false}}
	if got := healthBackup(healthSection(degraded, "backup")); got != "no snapshot recorded" {
		t.Errorf("backup row without a snapshot = %q", got)
	}
	if got := healthIntegrity(healthSection(degraded, "integrity")); got != "failed (never checked)" {
		t.Errorf("integrity row without a check = %q", got)
	}
}

func TestSplitCSV(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"a,b", []string{"a", "b"}},
		{" a , b ", []string{"a", "b"}},
		{"a,,b", []string{"a", "b"}},
		{"", []string{}},
		{"  ", []string{}},
	}
	for _, tc := range cases {
		got := splitCSV(tc.in)
		if len(got) != len(tc.want) {
			t.Errorf("splitCSV(%q) = %v, want %v", tc.in, got, tc.want)
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("splitCSV(%q) = %v, want %v", tc.in, got, tc.want)
				break
			}
		}
	}
}

// oneOf backs the --text/--body aliases: either name works, but naming the same
// thing twice is a usage error rather than a silent pick.
func TestOneOf(t *testing.T) {
	if v, err := oneOf("text", "hi", "body", ""); err != nil || v != "hi" {
		t.Errorf("primary only = %q, %v", v, err)
	}
	if v, err := oneOf("text", "", "body", "hi"); err != nil || v != "hi" {
		t.Errorf("alias only = %q, %v", v, err)
	}
	if v, err := oneOf("text", "", "body", ""); err != nil || v != "" {
		t.Errorf("neither = %q, %v (required is enforced by the caller)", v, err)
	}
	v, err := oneOf("text", "a", "body", "b")
	var usage *usageError
	if !errors.As(err, &usage) || v != "" {
		t.Errorf("both set = %q, %v, want a usage error", v, err)
	}
	if !strings.Contains(err.Error(), "text") || !strings.Contains(err.Error(), "body") {
		t.Errorf("both-set message = %q, want it to name both flags", err.Error())
	}
}

// `trackd comment <key>` is an alias for `trackd issue comment <key>`: a bare
// key routes to the add path. With a body it posts; without one it falls
// through to that command's own usage, which names the nested command. A
// non-key, non-verb subcommand still gets the plain unknown-subcommand error.
func TestCommentKeyRoutesToAdd(t *testing.T) {
	// No body: routes to issue comment, whose usage error points there. Any
	// key an issue_prefix can make counts, in any case.
	t.Setenv("TRACKD_TOKEN", "td_test")
	t.Setenv("TRACKD_URL", "http://127.0.0.1:1")
	var usage *usageError
	for _, key := range []string{"TSK-1", "AB2-5", "tsk-5"} {
		err := cmdComment([]string{key})
		if !errors.As(err, &usage) {
			t.Fatalf("comment %s = %v, want a usage error", key, err)
		}
		if !strings.Contains(err.Error(), "trackd issue comment") || strings.Contains(err.Error(), "unknown comment subcommand") {
			t.Errorf("comment %s: usage = %q, want issue comment's own usage", key, err.Error())
		}
		if exitCode(err) != 2 {
			t.Errorf("comment %s: exit code = %d, want 2", key, exitCode(err))
		}
	}

	// With a body: the alias posts the comment, hitting the add endpoint.
	var gotPath, gotMethod string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod = r.URL.Path, r.Method
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"id": 7, "issue_key": "TSK-1", "actor": "td_test"}); err != nil {
			t.Errorf("writing response: %v", err)
		}
	}))
	defer ts.Close()
	t.Setenv("TRACKD_URL", ts.URL)
	captureStdout(t, func() {
		if err := cmdComment([]string{"TSK-1", "--body", "hello"}); err != nil {
			t.Errorf("comment TSK-1 --body = %v, want nil", err)
		}
	})
	if gotMethod != "POST" || gotPath != "/api/v1/issues/TSK-1/comments" {
		t.Errorf("alias hit %s %s, want POST /api/v1/issues/TSK-1/comments", gotMethod, gotPath)
	}

	err := cmdComment([]string{"nope"})
	if !errors.As(err, &usage) || !strings.Contains(err.Error(), "unknown comment subcommand") {
		t.Errorf("comment nope = %v, want the plain unknown-subcommand error", err)
	}
}

// --idempotency-key on an append and on a comment edit reaches the request
// body; without the flag the client sends a key of its own making.
func TestAppendAndCommentEditIdempotencyKeyFlag(t *testing.T) {
	var got map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = nil
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"id": 7, "key": "TSK-1", "issue_key": "TSK-1"}); err != nil {
			t.Errorf("writing response: %v", err)
		}
	}))
	defer ts.Close()
	t.Setenv("TRACKD_TOKEN", "td_test")
	t.Setenv("TRACKD_URL", ts.URL)

	for _, tc := range []struct {
		name string
		run  func() error
		want string // "" is a generated key
	}{
		{"append with a key", func() error {
			return issueAppend([]string{"TSK-1", "--text", "notes", "--idempotency-key", "append-1"})
		}, "append-1"},
		{"append without", func() error { return issueAppend([]string{"TSK-1", "--text", "notes"}) }, ""},
		{"comment edit with a key", func() error {
			return cmdComment([]string{"edit", "7", "--body", "revised", "--idempotency-key", "edit-1"})
		}, "edit-1"},
		{"comment edit without", func() error { return cmdComment([]string{"edit", "7", "--body", "revised"}) }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captureStdout(t, func() {
				if err := tc.run(); err != nil {
					t.Errorf("command = %v", err)
				}
			})
			key, _ := got["idempotency_key"].(string)
			if tc.want == "" && !strings.HasPrefix(key, "auto-") {
				t.Errorf("idempotency_key in the body = %q, want a generated one", key)
			}
			if tc.want != "" && key != tc.want {
				t.Errorf("idempotency_key in the body = %q, want %q", key, tc.want)
			}
		})
	}
}

// `trackd comment list <key>` lists an issue's comments with their ids so a
// caller does not have to guess one.
func TestCommentList(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/issues/TSK-1/comments" {
			t.Errorf("path = %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{
			"comments": []any{map[string]any{"id": 3, "issue_key": "TSK-1", "actor": "alex", "body": "first"}},
		}); err != nil {
			t.Errorf("writing response: %v", err)
		}
	}))
	defer ts.Close()
	t.Setenv("TRACKD_URL", ts.URL)
	t.Setenv("TRACKD_TOKEN", "td_test")
	out := captureStdout(t, func() {
		if err := cmdComment([]string{"list", "TSK-1"}); err != nil {
			t.Errorf("comment list = %v, want nil", err)
		}
	})
	if !strings.Contains(out, "3") || !strings.Contains(out, "first") {
		t.Errorf("output = %q, want the comment id and body", out)
	}
}

// A missing token is caught locally, before any request, and reported with the
// same exit 4 / "unauthorized" a server 401 would give.
func TestClientRequiresToken(t *testing.T) {
	t.Setenv("TRACKD_TOKEN", "")
	t.Setenv("TRACKD_URL", "")
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	common := addCommon(fs)
	if _, err := parseArgs(fs, nil, 0, "t"); err != nil {
		t.Fatalf("parse: %v", err)
	}
	_, err := common.client()
	if err == nil {
		t.Fatal("client() with no token = nil error, want an auth error")
	}
	if exitCode(err) != 4 {
		t.Errorf("exit code = %d, want 4", exitCode(err))
	}
	obj := errorObject(err)
	if obj["code"] != "unauthorized" || obj["exit"] != 4 {
		t.Errorf("error object = %v", obj)
	}

	t.Setenv("TRACKD_TOKEN", "td_test")
	if _, err := common.client(); err != nil {
		t.Errorf("client() with a token = %v, want nil", err)
	}
}

// A token can come from a file named by $TRACKD_TOKEN_FILE, so a caller can
// keep the credential out of the environment. The file's trailing newline is
// trimmed.
func TestClientTokenFromFile(t *testing.T) {
	t.Setenv("TRACKD_TOKEN", "")
	t.Setenv("TRACKD_URL", "")
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("td_from_file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TRACKD_TOKEN_FILE", path)

	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	common := addCommon(fs)
	if _, err := parseArgs(fs, nil, 0, "t"); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := common.client(); err != nil {
		t.Errorf("client() with a token file = %v, want nil", err)
	}

	// A missing file is reported, not silently ignored.
	t.Setenv("TRACKD_TOKEN_FILE", filepath.Join(t.TempDir(), "absent"))
	if _, err := common.client(); err == nil {
		t.Error("client() with a missing token file = nil, want an error")
	}
}

// A bare issue verb at the top level (`trackd show TSK-1`) is the common wrong
// guess; the error names the real command instead of dumping the usage screen.
func TestTopLevelDidYouMean(t *testing.T) {
	for _, cmd := range []string{"show", "list", "create", "update", "append", "relate"} {
		err := run([]string{cmd})
		if err == nil || !strings.Contains(err.Error(), "did you mean") ||
			!strings.Contains(err.Error(), "trackd issue "+cmd) {
			t.Errorf("run %q = %v, want a `did you mean trackd issue %s` hint", cmd, err, cmd)
		}
	}
	// A genuinely unknown command keeps the plain error.
	if err := run([]string{"frobnicate"}); err == nil || strings.Contains(err.Error(), "did you mean") {
		t.Errorf("run frobnicate = %v, want the plain unknown-command error", err)
	}
}

// The list commands print an enveloped object under --json, matching the HTTP
// API, rather than a bare array a caller has to special-case.
func TestListJSONIsEnveloped(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{
			"projects": []any{map[string]any{"slug": "acme", "status": "started", "name": "Acme"}},
		}); err != nil {
			t.Errorf("writing response: %v", err)
		}
	}))
	defer ts.Close()
	t.Setenv("TRACKD_URL", ts.URL)
	t.Setenv("TRACKD_TOKEN", "td_test")
	out := captureStdout(t, func() {
		if err := projectList([]string{"--json"}); err != nil {
			t.Errorf("project list --json = %v", err)
		}
	})
	var env map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("output is not a JSON object: %v (%q)", err, out)
	}
	if _, ok := env["projects"]; !ok {
		t.Errorf("output = %q, want a {\"projects\": [...]} envelope", out)
	}
}

// The admin/server commands parse through parseSet too, so an unknown flag on
// them is a usage error (exit 2), not the exit-1 "trackd broke" bucket.
func TestAdminUndefinedFlagIsUsage(t *testing.T) {
	err := cmdSetting([]string{"list", "--bogus"})
	var usage *usageError
	if !errors.As(err, &usage) {
		t.Fatalf("setting list --bogus = %v, want a usage error", err)
	}
	if exitCode(err) != 2 {
		t.Errorf("exit code = %d, want 2", exitCode(err))
	}
	if obj := errorObject(err); obj["code"] != "usage" || obj["exit"] != 2 {
		t.Errorf("error object = %v", obj)
	}
}

// captureStdout points os.Stdout at a pipe for the duration of fn and returns
// what it printed. The reader runs on its own goroutine so a long report
// cannot fill the pipe and deadlock the writer.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stdout
	os.Stdout = w
	read := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		read <- string(b)
	}()
	fn()
	os.Stdout = saved
	w.Close()
	out := <-read
	r.Close()
	return out
}

// D9: removing a relation is idempotent. Whether there was one there or not,
// the command exits 0 and says which of the two happened, so a retry after a
// dropped connection does not read as a failure.
func TestIssueRelateRemoveIsIdempotent(t *testing.T) {
	cases := []struct {
		name    string
		removed bool
		want    string
	}{
		{"there", true, "removed TSK-1 blocks TSK-2"},
		{"already gone", false, "no TSK-1 blocks TSK-2 relation to remove"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if err := json.NewEncoder(w).Encode(map[string]any{
					"relations": []any{},
					"removed":   tc.removed,
				}); err != nil {
					t.Errorf("writing response: %v", err)
				}
			}))
			defer ts.Close()
			t.Setenv("TRACKD_URL", ts.URL)
			t.Setenv("TRACKD_TOKEN", "td_test")

			var err error
			out := captureStdout(t, func() {
				err = issueRelate([]string{"TSK-1", "TSK-2", "--type", "blocks", "--remove"})
			})
			if err != nil {
				t.Fatalf("relate --remove = %v, want no error", err)
			}
			if exitCode(err) != 0 {
				t.Errorf("exit code = %d, want 0", exitCode(err))
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("output = %q, want it to contain %q", out, tc.want)
			}
		})
	}
}

// D8: a command group asked for help prints its usage and exits 0, whichever
// of the three spellings was used. Called with no subcommand at all it prints
// the same line as a usage error (exit 2), because that is a command line
// missing its verb rather than a request for help.
func TestGroupUsage(t *testing.T) {
	const line = "usage: trackd token <add|list|revoke> [flags]"
	cases := []struct {
		name     string
		args     []string
		handled  bool
		wantExit int
	}{
		{"long help flag", []string{"--help"}, true, 0},
		{"short help flag", []string{"-h"}, true, 0},
		{"help word", []string{"help"}, true, 0},
		{"no subcommand", nil, true, 2},
		{"a real subcommand", []string{"list"}, false, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var handled bool
			var err error
			out := captureStdout(t, func() { handled, err = groupUsage(tc.args, line) })
			if handled != tc.handled {
				t.Fatalf("handled = %v, want %v", handled, tc.handled)
			}
			if got := exitCode(err); got != tc.wantExit {
				t.Errorf("exit code = %d, want %d (%v)", got, tc.wantExit, err)
			}
			if !tc.handled {
				return
			}
			// Either way the caller learns the subcommands: printed on stdout
			// for a help request, carried by the error otherwise.
			if tc.wantExit == 0 && !strings.Contains(out, line) {
				t.Errorf("stdout = %q, want the usage line", out)
			}
			if tc.wantExit != 0 && !strings.Contains(err.Error(), line) {
				t.Errorf("error = %q, want the usage line", err)
			}
		})
	}
}

// `get` and `view` are the common wrong guesses for `show`; both route to it
// rather than the unknown-subcommand error.
func TestIssueGetViewAliasShow(t *testing.T) {
	for _, sub := range []string{"get", "view"} {
		err := cmdIssue([]string{sub})
		var usage *usageError
		if !errors.As(err, &usage) {
			t.Fatalf("issue %s = %v, want a usage error", sub, err)
		}
		if strings.Contains(err.Error(), "unknown issue subcommand") {
			t.Errorf("issue %s hit the unknown-subcommand path: %q", sub, err.Error())
		}
		if !strings.Contains(err.Error(), "issue show") {
			t.Errorf("issue %s routed to %q, want issue show", sub, err.Error())
		}
	}
}

// The `comment <x>` hint covers the create verbs and `-`, not just a key.
func TestCommentHintBroadened(t *testing.T) {
	for _, sub := range []string{"create", "add", "new", "-"} {
		err := cmdComment([]string{sub})
		var usage *usageError
		if !errors.As(err, &usage) {
			t.Fatalf("comment %s = %v, want a usage error", sub, err)
		}
		if !strings.Contains(err.Error(), "trackd issue comment") {
			t.Errorf("comment %s = %q, want the nested-command hint", sub, err.Error())
		}
	}
	if err := cmdComment([]string{"nope"}); err == nil || !strings.Contains(err.Error(), "unknown comment subcommand") {
		t.Errorf("comment nope = %v, want the plain unknown-subcommand error", err)
	}
}

// --search is an alias for -q; either sends the same query, and naming both is a
// usage error before any request.
func TestIssueListSearchAlias(t *testing.T) {
	var gotQ string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQ = r.URL.Query().Get("q")
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"issues": []any{}, "next_offset": nil}); err != nil {
			t.Errorf("writing response: %v", err)
		}
	}))
	defer ts.Close()
	t.Setenv("TRACKD_URL", ts.URL)
	t.Setenv("TRACKD_TOKEN", "td_test")

	for _, args := range [][]string{{"-q", "foo"}, {"--search", "foo"}} {
		gotQ = ""
		captureStdout(t, func() {
			if err := issueList(args); err != nil {
				t.Fatalf("issue list %v = %v", args, err)
			}
		})
		if gotQ != "foo" {
			t.Errorf("issue list %v sent q=%q, want foo", args, gotQ)
		}
	}

	err := issueList([]string{"-q", "a", "--search", "b"})
	var usage *usageError
	if !errors.As(err, &usage) {
		t.Errorf("both -q and --search = %v, want a usage error", err)
	}
}

// `statuses list` is tolerated (project/label train the habit), but any other
// argument is still a usage error.
func TestStatusesListTolerated(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"statuses": []any{}}); err != nil {
			t.Errorf("writing response: %v", err)
		}
	}))
	defer ts.Close()
	t.Setenv("TRACKD_URL", ts.URL)
	t.Setenv("TRACKD_TOKEN", "td_test")

	for _, args := range [][]string{nil, {"list"}} {
		captureStdout(t, func() {
			if err := cmdStatuses(args); err != nil {
				t.Errorf("statuses %v = %v, want no error", args, err)
			}
		})
	}
	if err := cmdStatuses([]string{"nope"}); exitCode(err) != 2 {
		t.Errorf("statuses nope = %v, want a usage error", err)
	}
}

func TestParsePriority(t *testing.T) {
	good := map[string]int{
		"0": 0, "1": 1, "4": 4,
		"none": 0, "urgent": 1, "high": 2, "medium": 3, "low": 4,
		"HIGH": 2, "Urgent": 1,
	}
	for in, want := range good {
		if got, err := parsePriority(in); err != nil || got != want {
			t.Errorf("parsePriority(%q) = %d, %v, want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"5", "-1", "highest", "", "2x"} {
		_, err := parsePriority(bad)
		var usage *usageError
		if !errors.As(err, &usage) || exitCode(err) != 2 {
			t.Errorf("parsePriority(%q) = %v, want a usage error (exit 2)", bad, err)
		}
	}
}

// A priority word reaches the create request as the matching int; a bad word is
// a usage error before any request.
func TestIssueCreatePriorityWord(t *testing.T) {
	var gotPriority any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decoding body: %v", err)
		}
		gotPriority = body["priority"]
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"key": "TSK-1", "status": "Triage"}); err != nil {
			t.Errorf("writing response: %v", err)
		}
	}))
	defer ts.Close()
	t.Setenv("TRACKD_URL", ts.URL)
	t.Setenv("TRACKD_TOKEN", "td_test")

	captureStdout(t, func() {
		if err := issueCreate([]string{"--title", "x", "--priority", "high"}); err != nil {
			t.Fatalf("issue create --priority high = %v", err)
		}
	})
	if gotPriority != float64(2) { // JSON numbers decode to float64
		t.Errorf("priority in body = %v, want 2", gotPriority)
	}

	if err := issueCreate([]string{"--title", "x", "--priority", "highest"}); exitCode(err) != 2 {
		t.Errorf("bad priority word = %v, want a usage error", err)
	}
}

// --columns narrows and reorders the flat output; --tsv is raw tab-separated
// records; neither may combine with --json.
func TestIssueListFlatOutput(t *testing.T) {
	issues := []map[string]any{
		{"key": "TSK-1", "status": "Todo", "priority": 2, "project": "app", "assignee": "pm", "labels": []string{"bug"}, "title": "First"},
		{"key": "TSK-2", "status": "Done", "priority": 0, "project": "", "assignee": "", "labels": []string{}, "title": "Second"},
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"issues": issues, "next_offset": nil}); err != nil {
			t.Errorf("writing response: %v", err)
		}
	}))
	defer ts.Close()
	t.Setenv("TRACKD_URL", ts.URL)
	t.Setenv("TRACKD_TOKEN", "td_test")

	out := captureStdout(t, func() {
		if err := issueList([]string{"--columns", "key,status,title"}); err != nil {
			t.Fatalf("issue list --columns = %v", err)
		}
	})
	if !strings.Contains(out, "KEY") || !strings.Contains(out, "STATUS") || !strings.Contains(out, "TITLE") {
		t.Errorf("columns header missing from %q", out)
	}
	if strings.Contains(out, "PROJECT") || strings.Contains(out, "ASSIGNEE") {
		t.Errorf("columns output leaked unselected columns: %q", out)
	}
	if !strings.Contains(out, "TSK-1") || !strings.Contains(out, "First") {
		t.Errorf("columns output missing a row: %q", out)
	}

	out = captureStdout(t, func() {
		if err := issueList([]string{"--tsv"}); err != nil {
			t.Fatalf("issue list --tsv = %v", err)
		}
	})
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("tsv lines = %d, want 2 (no header): %q", len(lines), out)
	}
	first := strings.Split(lines[0], "\t")
	if len(first) != len(issueColumns) {
		t.Fatalf("tsv row has %d columns, want %d: %q", len(first), len(issueColumns), lines[0])
	}
	if first[0] != "TSK-1" || first[2] != "2" {
		t.Errorf("tsv row = %q, want key TSK-1 and priority 2", lines[0])
	}
	if second := strings.Split(lines[1], "\t"); second[3] != "-" {
		t.Errorf("empty project cell = %q, want a dash", second[3])
	}

	var usage *usageError
	if err := issueList([]string{"--tsv", "--json"}); !errors.As(err, &usage) {
		t.Errorf("--tsv --json = %v, want a usage error", err)
	}
	if err := issueList([]string{"--columns", "key", "--json"}); !errors.As(err, &usage) {
		t.Errorf("--columns --json = %v, want a usage error", err)
	}
	if err := issueList([]string{"--columns", "bogus"}); !errors.As(err, &usage) {
		t.Errorf("--columns bogus = %v, want a usage error", err)
	}
}

// --json output is strict JSON: a tab, newline or other control character
// inside a value is escaped (\t, \n, \u0001), never written raw, so a strict
// parser such as Python's json.loads reads it. The pretty-printer's own
// newlines sit between tokens, where JSON allows them.
func TestShowJSONEscapesControlCharacters(t *testing.T) {
	const description = "line one\n\tindented\r\nbell\x07 and nul\x00 end\n"
	const comment = "reply\twith a tab\n"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body any
		switch {
		case strings.HasSuffix(r.URL.Path, "/comments"):
			body = map[string]any{"comments": []any{map[string]any{"id": 1, "issue_key": "ACME-1", "body": comment}}}
		case strings.HasSuffix(r.URL.Path, "/relations"):
			body = map[string]any{"relations": []any{}}
		default:
			body = map[string]any{"key": "ACME-1", "title": "tabs\tin a title", "description": description, "labels": []string{}}
		}
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Errorf("writing response: %v", err)
		}
	}))
	defer ts.Close()
	t.Setenv("TRACKD_URL", ts.URL)
	t.Setenv("TRACKD_TOKEN", "td_test")
	out := captureStdout(t, func() {
		if err := issueShow([]string{"ACME-1", "--json"}); err != nil {
			t.Errorf("issue show --json = %v", err)
		}
	})
	for i, c := range []byte(out) {
		if c < 0x20 && c != '\n' {
			t.Fatalf("raw control byte %#x at offset %d in %q", c, i, out)
		}
	}
	var got struct {
		Issue    store.Issue     `json:"issue"`
		Comments []store.Comment `json:"comments"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("output is not strict JSON: %v (%q)", err, out)
	}
	if got.Issue.Description != description || len(got.Comments) != 1 || got.Comments[0].Body != comment {
		t.Errorf("values did not round-trip: %+v", got)
	}
}

// --all follows next_offset until the last page, so a query matching more
// than one page comes back whole; without it the cut is said, on stderr for
// --tsv so the records stay clean.
func TestIssueListAllFollowsPages(t *testing.T) {
	const total = 5
	var offsets, orders []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		offsets = append(offsets, q.Get("offset"))
		orders = append(orders, q.Get("order_by"))
		offset, _ := strconv.Atoi(q.Get("offset"))
		limit, _ := strconv.Atoi(q.Get("limit"))
		if limit == 0 {
			limit = 100
		}
		issues := []any{}
		for i := offset; i < total && i < offset+limit; i++ {
			issues = append(issues, map[string]any{"key": fmt.Sprintf("ACME-%d", i+1), "status": "Todo", "labels": []string{}})
		}
		var next any
		if len(issues) == limit {
			next = offset + limit
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"issues": issues, "next_offset": next}); err != nil {
			t.Errorf("writing response: %v", err)
		}
	}))
	defer ts.Close()
	t.Setenv("TRACKD_URL", ts.URL)
	t.Setenv("TRACKD_TOKEN", "td_test")

	out := captureStdout(t, func() {
		if err := issueList([]string{"--all", "--limit", "2", "--json"}); err != nil {
			t.Fatalf("issue list --all = %v", err)
		}
	})
	var env struct {
		Issues     []store.Issue `json:"issues"`
		NextOffset *int          `json:"next_offset"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("output is not JSON: %v (%q)", err, out)
	}
	if len(env.Issues) != total || env.Issues[total-1].Key != "ACME-5" || env.NextOffset != nil {
		t.Errorf("--all = %d issues, next %v", len(env.Issues), env.NextOffset)
	}
	if strings.Join(offsets, ",") != ",2,4" {
		t.Errorf("--all asked for offsets %q, want \",2,4\"", offsets)
	}
	// The default newest-updated order shifts under concurrent writes, so
	// --all walks oldest created first unless told otherwise.
	if strings.Join(orders, ",") != "created,created,created" {
		t.Errorf("--all sent order_by %q, want created on every page", orders)
	}
	orders = nil
	captureStdout(t, func() {
		if err := issueList([]string{"--all", "--order-by", "priority", "--limit", "10", "--json"}); err != nil {
			t.Fatalf("issue list --all --order-by = %v", err)
		}
	})
	if strings.Join(orders, ",") != "priority" {
		t.Errorf("--all --order-by priority sent order_by %q, want priority kept", orders)
	}
	orders = nil

	out = captureStdout(t, func() {
		if err := issueList([]string{"--limit", "2"}); err != nil {
			t.Fatalf("issue list = %v", err)
		}
	})
	if !strings.Contains(out, "more results: --offset 2") || strings.Contains(out, "ACME-3") {
		t.Errorf("one page = %q, want two rows and the more line", out)
	}
	if strings.Join(orders, ",") != "" {
		t.Errorf("one page sent order_by %q, want the server default", orders)
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stderr
	os.Stderr = w
	out = captureStdout(t, func() {
		if err := issueList([]string{"--limit", "2", "--tsv"}); err != nil {
			t.Errorf("issue list --tsv = %v", err)
		}
	})
	os.Stderr = saved
	w.Close()
	stderr, _ := io.ReadAll(r)
	r.Close()
	if strings.Contains(out, "more") || len(strings.Split(strings.TrimSpace(out), "\n")) != 2 {
		t.Errorf("tsv stdout = %q, want two clean records", out)
	}
	if !strings.Contains(string(stderr), "more results: --offset 2") {
		t.Errorf("tsv stderr = %q, want the more line", stderr)
	}
}

// Several keys on issue update are one batch request. Each item is reported,
// a refused one sets the exit code, and --json prints one document.
func TestIssueUpdateManyKeys(t *testing.T) {
	var paths []string
	var sent struct {
		Updates []map[string]any `json:"updates"`
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/api/v1/issues" {
			_ = json.NewEncoder(w).Encode(map[string]any{"key": "ACME-1", "status": "Done", "version": 1, "labels": []string{}})
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
			t.Errorf("decoding batch: %v", err)
		}
		results := []any{
			map[string]any{"key": "ACME-1", "ok": true, "issue": map[string]any{"key": "ACME-1", "status": "Done", "version": 3, "labels": []string{}}},
			map[string]any{"key": "ACME-2", "ok": false, "error": "issue ACME-2 is at version 4, not 3: version conflict", "code": "version_conflict", "status": 409},
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"results": results}); err != nil {
			t.Errorf("writing response: %v", err)
		}
	}))
	defer ts.Close()
	t.Setenv("TRACKD_URL", ts.URL)
	t.Setenv("TRACKD_TOKEN", "td_test")

	var runErr error
	out := captureStdout(t, func() {
		runErr = issueUpdate([]string{"ACME-1", "--status", "Done", "ACME-2", "--add-label", "ready"})
	})
	if len(paths) != 1 || paths[0] != "PATCH /api/v1/issues" {
		t.Fatalf("requests = %v, want one batch PATCH", paths)
	}
	if len(sent.Updates) != 2 || sent.Updates[0]["key"] != "ACME-1" || sent.Updates[1]["key"] != "ACME-2" ||
		sent.Updates[1]["status"] != "Done" || sent.Updates[1]["add_labels"] == nil {
		t.Errorf("batch body = %+v", sent.Updates)
	}
	if !strings.Contains(out, "ACME-1 updated (Done, version 3)") || !strings.Contains(out, "ACME-2 failed:") {
		t.Errorf("report = %q", out)
	}
	var batch *batchError
	if !errors.As(runErr, &batch) || exitCode(runErr) != 5 || !strings.Contains(runErr.Error(), "1 of 2 updates failed") {
		t.Errorf("error = %v (exit %d), want a batch error exiting 5", runErr, exitCode(runErr))
	}

	out = captureStdout(t, func() {
		runErr = issueUpdate([]string{"ACME-1", "ACME-2", "--status", "Done", "--json"})
	})
	var env struct {
		Results []client.IssueBatchResult `json:"results"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil || len(env.Results) != 2 || env.Results[1].Code != "version_conflict" {
		t.Errorf("--json = %q (%v), want one results document", out, err)
	}

	// A single key keeps the plain PATCH.
	paths = nil
	captureStdout(t, func() {
		if err := issueUpdate([]string{"ACME-1", "--status", "Done"}); err != nil {
			t.Errorf("single update = %v", err)
		}
	})
	if len(paths) != 1 || paths[0] != "PATCH /api/v1/issues/ACME-1" {
		t.Errorf("single-key requests = %v", paths)
	}

	paths = nil
	for _, args := range [][]string{
		{"ACME-1", "ACME-2", "--status", "Done", "--expected-version", "3"},
		{"ACME-1", "ACME-2"},
		{"--status", "Done"},
	} {
		var usage *usageError
		if err := issueUpdate(args); !errors.As(err, &usage) {
			t.Errorf("issue update %v = %v, want a usage error", args, err)
		}
	}
	if len(paths) != 0 {
		t.Errorf("refused commands still sent %v", paths)
	}
}

// An unquoted flag value on issue update used to be refused as an extra
// positional. With several keys allowed, a bare word that is not shaped like
// a key is still refused, before anything is sent, so "--title Fix the bug"
// cannot retitle TSK-1 to "Fix" and fail on "the" and "bug".
func TestIssueUpdateRefusesBareWordsThatAreNotKeys(t *testing.T) {
	var paths []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
	}))
	defer ts.Close()
	t.Setenv("TRACKD_URL", ts.URL)
	t.Setenv("TRACKD_TOKEN", "td_test")

	for _, args := range [][]string{
		{"TSK-1", "--title", "Fix", "the", "bug"},
		{"--title", "Fix", "TSK-1", "bug"},
		{"TSK-1", "--add-label", "a", "b"},
	} {
		err := issueUpdate(args)
		var usage *usageError
		if !errors.As(err, &usage) || exitCode(err) != 2 {
			t.Errorf("issue update %v = %v (exit %d), want a usage error exiting 2", args, err, exitCode(err))
		} else if !strings.Contains(err.Error(), "is not an issue key") {
			t.Errorf("issue update %v message = %q", args, err)
		}
	}
	if len(paths) != 0 {
		t.Errorf("refused commands still sent %v; the title must stay unchanged", paths)
	}

	// Keys in any case, with digits in the prefix, are still a batch.
	captureStdout(t, func() {
		_ = issueUpdate([]string{"tsk-1", "AB2-10", "--status", "Done"})
	})
	if len(paths) != 1 || paths[0] != "PATCH /api/v1/issues" {
		t.Errorf("key-shaped words sent %v, want one batch PATCH", paths)
	}
}

// --key on events narrows the feed to those issues, one request for several
// histories.
func TestEventsKeyFlag(t *testing.T) {
	var got []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Query()["key"]
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"events": []any{}, "next_after_id": nil}); err != nil {
			t.Errorf("writing response: %v", err)
		}
	}))
	defer ts.Close()
	t.Setenv("TRACKD_URL", ts.URL)
	t.Setenv("TRACKD_TOKEN", "td_test")
	captureStdout(t, func() {
		if err := cmdEvents([]string{"--key", "ACME-1", "--key", "ACME-2", "--json"}); err != nil {
			t.Errorf("events --key = %v", err)
		}
	})
	if strings.Join(got, ",") != "ACME-1,ACME-2" {
		t.Errorf("events --key sent key=%v", got)
	}
}

// stubAPI serves h as the server the client commands talk to.
func stubAPI(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	t.Setenv("TRACKD_URL", ts.URL)
	t.Setenv("TRACKD_TOKEN", "td_test")
}

// apiRequest is one request a recording stub received.
type apiRequest struct {
	route string
	body  map[string]any
}

// recordAPI answers every request with status and reply, and records what was
// sent.
func recordAPI(t *testing.T, status int, reply any) *[]apiRequest {
	t.Helper()
	var sent []apiRequest
	stubAPI(t, func(w http.ResponseWriter, r *http.Request) {
		req := apiRequest{route: r.Method + " " + r.URL.Path}
		if r.Method != http.MethodGet {
			if err := json.NewDecoder(r.Body).Decode(&req.body); err != nil {
				t.Errorf("%s body: %v", req.route, err)
			}
		}
		sent = append(sent, req)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if err := json.NewEncoder(w).Encode(reply); err != nil {
			t.Errorf("writing response: %v", err)
		}
	})
	return &sent
}

// A key that was already used on the issue adds nothing, and the command says
// so instead of claiming the write; --json carries it as "created".
func TestReplayedKeySaysNothingWasWritten(t *testing.T) {
	comment := []string{"issue", "comment", "TSK-1", "--body", "hello", "--idempotency-key", "daily"}
	create := []string{"issue", "create", "--title", "new", "--idempotency-key", "daily"}
	reply := map[string]any{"id": 7, "key": "TSK-1", "issue_key": "TSK-1", "status": "Triage", "actor": "alex"}
	for _, tc := range []struct {
		name    string
		args    []string
		status  int
		want    string
		created bool
	}{
		{"comment added", comment, 201, "comment 7 added to TSK-1 as alex\n", true},
		{"comment replayed", comment, 200, "comment 7 already exists under this key on TSK-1; nothing was added\n", false},
		{"issue created", create, 201, "TSK-1 created (Triage)\n", true},
		{"issue replayed", create, 200, "issue TSK-1 already exists under this key; nothing was created\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recordAPI(t, tc.status, reply)
			var err error
			if out := captureStdout(t, func() { err = run(tc.args) }); err != nil || out != tc.want {
				t.Errorf("printed %q, %v; want %q", out, err, tc.want)
			}
			out := captureStdout(t, func() { err = run(append(tc.args, "--json")) })
			var got map[string]any
			if jsonErr := json.Unmarshal([]byte(out), &got); err != nil || jsonErr != nil {
				t.Fatalf("--json printed %q, %v, %v", out, err, jsonErr)
			}
			if got["created"] != tc.created || got["id"] != float64(7) {
				t.Errorf("--json = %v, want created %v beside the record's own fields", got, tc.created)
			}
		})
	}
}

// A replay answered to a retry is the command's own first attempt, whose reply
// was lost, so the write is reported as made.
func TestReplayOnARetryIsTheCommandsOwnWrite(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"issue", "comment", "TSK-1", "--body", "hello", "--idempotency-key", "daily"}, "comment 7 added to TSK-1 as alex\n"},
		{[]string{"issue", "create", "--title", "new", "--idempotency-key", "daily"}, "TSK-1 created (Triage)\n"},
	} {
		calls := 0
		stubAPI(t, func(w http.ResponseWriter, r *http.Request) {
			if calls++; calls == 1 {
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Errorf("hijack: %v", err)
					return
				}
				_ = conn.Close() // the lost reply
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 7, "key": "TSK-1", "issue_key": "TSK-1", "status": "Triage", "actor": "alex"})
		})
		var err error
		out := captureStdout(t, func() { err = run(tc.args) })
		if err != nil || out != tc.want || calls != 2 {
			t.Errorf("%v printed %q, %v over %d attempts; want %q over 2", tc.args, out, err, calls, tc.want)
		}
	}
}

// A key another writer has used is a conflict: exit 5, with the server's words.
func TestCommentUnderAnotherWritersKeyExitsFive(t *testing.T) {
	const message = `idempotency key "daily" was already used by another writer`
	recordAPI(t, 409, map[string]any{"error": message, "code": "conflict"})
	var err error
	out := captureStdout(t, func() {
		err = run([]string{"issue", "comment", "TSK-1", "--body", "hello", "--idempotency-key", "daily"})
	})
	if exitCode(err) != 5 || !strings.Contains(err.Error(), message) || out != "" {
		t.Errorf("comment = %v (exit %d), printed %q; want exit 5 with the server's message", err, exitCode(err), out)
	}
}

// --append travels in the one PATCH with everything else the command was
// given, so the version guard covers it and the update applies all or nothing.
func TestIssueUpdateAppendIsOnePatch(t *testing.T) {
	reply := map[string]any{"key": "TSK-1", "status": "Done", "version": 4}
	sent := recordAPI(t, 200, reply)
	var err error
	captureStdout(t, func() {
		err = run([]string{"issue", "update", "TSK-1", "--append", "a note", "--expected-version", "3", "--status", "Done"})
	})
	if err != nil || len(*sent) != 1 || (*sent)[0].route != "PATCH /api/v1/issues/TSK-1" {
		t.Fatalf("sent %+v, %v; want one PATCH", *sent, err)
	}
	body := (*sent)[0].body
	if body["append_description"] != "a note" || body["expected_version"] != float64(3) || body["status"] != "Done" {
		t.Errorf("body = %v", body)
	}
	if _, ok := body["description"]; ok {
		t.Errorf("an append sent a description to replace: %v", body)
	}

	// An append is an update on its own, and - reads it from stdin.
	sent = recordAPI(t, 200, reply)
	withStdin(t, "piped note\n", func() {
		captureStdout(t, func() { err = run([]string{"issue", "update", "TSK-1", "--append", "-"}) })
	})
	if err != nil || len(*sent) != 1 || (*sent)[0].body["append_description"] != "piped note\n" {
		t.Errorf("--append - sent %+v, %v", *sent, err)
	}
}

// An append guarded by a stale version is the server's conflict, and nothing
// else is sent that could have written the text anyway.
func TestIssueUpdateAppendAtAStaleVersionExitsFive(t *testing.T) {
	sent := recordAPI(t, 409, map[string]any{"error": "issue TSK-1 is at version 4, not 3: version conflict", "code": "version_conflict"})
	var err error
	captureStdout(t, func() {
		err = run([]string{"issue", "update", "TSK-1", "--append", "a note", "--expected-version", "3"})
	})
	if exitCode(err) != 5 || len(*sent) != 1 || (*sent)[0].route != "PATCH /api/v1/issues/TSK-1" ||
		(*sent)[0].body["expected_version"] != float64(3) {
		t.Errorf("exit %d (%v), sent %+v; want exit 5 after one guarded PATCH", exitCode(err), err, *sent)
	}
}

// With several keys, every batch item carries the append.
func TestIssueUpdateAppendToManyKeys(t *testing.T) {
	sent := recordAPI(t, 200, map[string]any{"results": []any{
		map[string]any{"key": "ACME-1", "ok": true, "issue": map[string]any{"key": "ACME-1"}},
		map[string]any{"key": "ACME-2", "ok": true, "issue": map[string]any{"key": "ACME-2"}},
	}})
	var err error
	captureStdout(t, func() { err = run([]string{"issue", "update", "ACME-1", "ACME-2", "--append", "a note"}) })
	if err != nil || len(*sent) != 1 || (*sent)[0].route != "PATCH /api/v1/issues" {
		t.Fatalf("sent %+v, %v; want one batch PATCH", *sent, err)
	}
	updates, _ := (*sent)[0].body["updates"].([]any)
	if len(updates) != 2 {
		t.Fatalf("batch = %v, want two items", updates)
	}
	for _, u := range updates {
		if item, _ := u.(map[string]any); item["append_description"] != "a note" {
			t.Errorf("batch item = %v, want the append on it", item)
		}
	}
}

// --labels replaces the whole set, so a value naming no label would empty it.
// Two unset shell variables joined by a comma look exactly like that.
func TestLabelsNamingNoneIsAUsageError(t *testing.T) {
	const want = "--labels was given an empty value; use --clear-labels to clear the field"
	for _, args := range [][]string{
		{"issue", "update", "TSK-1", "--labels", ","},
		{"issue", "update", "TSK-1", "--labels", " , "},
		{"project", "update", "acme", "--labels", ","},
	} {
		sent := recordAPI(t, 200, map[string]any{"key": "TSK-1", "slug": "acme"})
		var err error
		captureStdout(t, func() { err = run(args) })
		if exitCode(err) != 2 || err.Error() != want {
			t.Errorf("%v = %v (exit %d), want %q", args, err, exitCode(err), want)
		}
		if len(*sent) != 0 {
			t.Errorf("%v still sent %+v", args, *sent)
		}
	}
}

// --description - is standard input on the milestone and view commands too,
// and empty input is refused before anything is sent.
func TestDescriptionDashReadsStdinOnMilestonesAndViews(t *testing.T) {
	for _, args := range [][]string{
		{"milestone", "create", "--project", "acme", "--name", "Beta", "--description", "-"},
		{"milestone", "update", "1", "--description", "-"},
		{"view", "create", "queue", "--label", "ready", "--description", "-"},
		{"view", "update", "queue", "--description", "-"},
	} {
		t.Run(args[0]+" "+args[1], func(t *testing.T) {
			reply := map[string]any{"id": 1, "name": "queue", "filter": map[string]any{"labels": []string{"ready"}}}
			sent := recordAPI(t, 200, reply)
			var err error
			withStdin(t, "what it is for\n", func() {
				captureStdout(t, func() { err = run(args) })
			})
			if err != nil || len(*sent) == 0 {
				t.Fatalf("sent %+v, %v", *sent, err)
			}
			if got := (*sent)[len(*sent)-1].body["description"]; got != "what it is for\n" {
				t.Errorf("description = %q, want the piped text", got)
			}

			sent = recordAPI(t, 200, reply)
			withStdin(t, "", func() {
				captureStdout(t, func() { err = run(args) })
			})
			if exitCode(err) != 2 || len(*sent) != 0 {
				t.Errorf("empty stdin = %v (exit %d), sent %+v; want a usage error and no request", err, exitCode(err), *sent)
			}

			if help := helpText(t, args[0], args[1]); !strings.Contains(help, "use - to read stdin") {
				t.Error("--help does not say that --description - reads stdin")
			}
		})
	}
}

// helpText is what a command prints for --help, which goes to stderr.
func helpText(t *testing.T, cmd ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stderr")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stderr
	os.Stderr = f
	err = run(append(cmd, "--help"))
	os.Stderr = saved
	f.Close()
	if !errors.Is(err, flag.ErrHelp) {
		t.Errorf("%v --help = %v, want flag.ErrHelp", cmd, err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// longTitle is over the 70 characters the table cuts a title at.
const longTitle = "Move the nightly export to the new bucket and check that every old copy still opens"

// Under --tsv a cell is the whole value on one line: a program reads it, so
// nothing is cut, and a tab or a line break cannot add a column or a record.
func TestTSVCellsAreWholeAndSingleLine(t *testing.T) {
	recordAPI(t, 200, map[string]any{"issues": []any{
		map[string]any{"key": "ACME-1", "title": longTitle},
		map[string]any{"key": "ACME-2", "title": "one\ttwo\nthree\r\nfour"},
	}})
	var err error
	out := captureStdout(t, func() { err = run([]string{"issue", "list", "--tsv", "--columns", "key,title"}) })
	if want := "ACME-1\t" + longTitle + "\nACME-2\tone two three four\n"; err != nil || out != want {
		t.Errorf("--tsv printed %q, %v; want %q", out, err, want)
	}
}

// The tables are for a person: their titles stay cut at 70 characters.
func TestIssueListTablesCutLongTitles(t *testing.T) {
	recordAPI(t, 200, map[string]any{"issues": []any{
		map[string]any{"key": "ACME-1", "status": "Todo", "priority": 2, "project": "app", "assignee": "alex", "labels": []string{"ready"}, "title": longTitle},
		map[string]any{"key": "ACME-2", "status": "Done", "title": "Short"},
	}})
	const cut = "Move the nightly export to the new bucket and check that every old co…"
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"issue", "list"}, "KEY     STATUS  PRI  PROJECT  ASSIGNEE  LABELS  TITLE\n" +
			"ACME-1  Todo    2    app      alex      ready   " + cut + "\n" +
			"ACME-2  Done    0                               Short\n"},
		{[]string{"issue", "list", "--columns", "key,project,title"}, "KEY     PROJECT  TITLE\n" +
			"ACME-1  app      " + cut + "\n" +
			"ACME-2  -        Short\n"},
	} {
		var err error
		if out := captureStdout(t, func() { err = run(tc.args) }); err != nil || out != tc.want {
			t.Errorf("%v printed, %v:\n%s\nwant:\n%s", tc.args, err, out, tc.want)
		}
	}
}

// The --all help says what a walk over changing issues can miss.
func TestAllHelpPromisesNoMoreThanItDoes(t *testing.T) {
	help := helpText(t, "issue", "list")
	for _, want := range []string{
		"sorts by created unless --order-by is given",
		"an issue that leaves the filter mid-walk can shift one neighbour off the page boundary",
	} {
		if !strings.Contains(help, want) {
			t.Errorf("issue list --help does not say %q", want)
		}
	}
	if strings.Contains(help, "skipped") {
		t.Error("issue list --help still claims nothing is skipped")
	}
}
