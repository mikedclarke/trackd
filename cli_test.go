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
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/mikedclarke/trackd/internal/client"
	"github.com/mikedclarke/trackd/internal/server"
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

// A bare issue verb that writes, at the top level (`trackd create`), is a wrong
// guess; the error names the real command instead of dumping the usage screen.
func TestTopLevelDidYouMean(t *testing.T) {
	for _, cmd := range []string{"create", "update", "append", "relate"} {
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
	for _, sub := range []string{"create", "new", "-"} {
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
	if len(first) != len(defaultColumns) {
		t.Fatalf("tsv row has %d columns, want %d: %q", len(first), len(defaultColumns), lines[0])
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
	query string
	body  map[string]any
}

// recordAPI answers every request with status and reply, and records what was
// sent.
func recordAPI(t *testing.T, status int, reply any) *[]apiRequest {
	t.Helper()
	var sent []apiRequest
	stubAPI(t, func(w http.ResponseWriter, r *http.Request) {
		req := apiRequest{route: r.Method + " " + r.URL.Path, query: r.URL.RawQuery}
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

// An alias is the command it stands for: the same requests, the same output.
func TestAliasesRunTheCommandTheyStandFor(t *testing.T) {
	reply := map[string]any{
		"id": 7, "key": "TSK-1", "issue_key": "TSK-1", "title": "Export", "status": "Todo", "actor": "alex",
		"issues":   []any{map[string]any{"key": "TSK-1", "status": "Todo", "title": "Export"}},
		"comments": []any{map[string]any{"id": 7, "issue_key": "TSK-1", "body": "hello", "actor": "alex"}},
	}
	for _, tc := range []struct {
		alias, command []string
	}{
		{[]string{"show", "TSK-1"}, []string{"issue", "show", "TSK-1"}},
		{[]string{"get", "TSK-1", "--json"}, []string{"issue", "show", "TSK-1", "--json"}},
		{[]string{"list", "--status", "Todo", "-q", "export"}, []string{"issue", "list", "--status", "Todo", "-q", "export"}},
		{[]string{"comment", "add", "TSK-1", "--body", "hello", "--idempotency-key", "k"},
			[]string{"issue", "comment", "TSK-1", "--body", "hello", "--idempotency-key", "k"}},
		{[]string{"issue", "show", "TSK-1", "--comments"}, []string{"issue", "show", "TSK-1"}},
	} {
		t.Run(strings.Join(tc.alias, " "), func(t *testing.T) {
			sent := recordAPI(t, 200, reply)
			var err error
			want := captureStdout(t, func() { err = run(tc.command) })
			if err != nil || len(*sent) == 0 {
				t.Fatalf("%v = %v, sent %+v", tc.command, err, *sent)
			}
			wantSent := *sent

			sent = recordAPI(t, 200, reply)
			got := captureStdout(t, func() { err = run(tc.alias) })
			if err != nil || got != want {
				t.Errorf("%v printed %q, %v; want %q", tc.alias, got, err, want)
			}
			if !reflect.DeepEqual(*sent, wantSent) {
				t.Errorf("%v sent %+v, want %+v", tc.alias, *sent, wantSent)
			}
		})
	}
}

func TestVersionFlag(t *testing.T) {
	var err error
	want := captureStdout(t, func() { err = run([]string{"version"}) })
	if err != nil {
		t.Fatal(err)
	}
	if got := captureStdout(t, func() { err = run([]string{"--version"}) }); err != nil || got != want {
		t.Errorf("--version printed %q, %v; want %q", got, err, want)
	}
}

// A file flag sends the file as it stands. A file that holds nothing, one that
// cannot be read, or a file and a text together is refused before anything is
// sent.
func TestTextFromAFile(t *testing.T) {
	dir := t.TempDir()
	notes, empty := filepath.Join(dir, "notes.md"), filepath.Join(dir, "empty.md")
	const text = "first line\n\n- `a point`\n"
	if err := os.WriteFile(notes, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		command            []string
		textFlag, fileFlag string
		field              string
	}{
		{[]string{"issue", "comment", "TSK-1"}, "body", "body-file", "body"},
		{[]string{"comment", "edit", "7"}, "body", "body-file", "body"},
		{[]string{"issue", "append", "TSK-1"}, "text", "text-file", "append"},
		{[]string{"issue", "append", "TSK-1"}, "text", "body-file", "append"},
	} {
		t.Run(tc.command[0]+" "+tc.command[1]+" --"+tc.fileFlag, func(t *testing.T) {
			with := func(extra ...string) []string { return append(append([]string{}, tc.command...), extra...) }
			reply := map[string]any{"id": 7, "key": "TSK-1", "issue_key": "TSK-1"}
			sent := recordAPI(t, 200, reply)
			var err error
			captureStdout(t, func() { err = run(with("--"+tc.fileFlag, notes)) })
			if err != nil || len(*sent) != 1 {
				t.Fatalf("sent %+v, %v", *sent, err)
			}
			if got := (*sent)[0].body[tc.field]; got != text {
				t.Errorf("%s = %q, want the file as it stands, %q", tc.field, got, text)
			}

			for _, refused := range []struct {
				args []string
				want string
			}{
				{with("--"+tc.fileFlag, notes, "--"+tc.textFlag, "hello"), "both give the text; pass one"},
				{with("--"+tc.fileFlag, empty), empty + ": file was empty"},
				{with("--"+tc.fileFlag, filepath.Join(dir, "absent.md")), "-file: open " + filepath.Join(dir, "absent.md")},
			} {
				sent := recordAPI(t, 200, reply)
				captureStdout(t, func() { err = run(refused.args) })
				if exitCode(err) != 2 || !strings.Contains(err.Error(), refused.want) {
					t.Errorf("%v = %v (exit %d), want a usage error saying %q", refused.args, err, exitCode(err), refused.want)
				}
				if len(*sent) != 0 {
					t.Errorf("%v still sent %+v", refused.args, *sent)
				}
			}
		})
	}
}

// An unknown flag names the command and what to type instead: the flag that
// was meant where that is known, otherwise every flag there is.
func TestUnknownFlagSaysWhatExists(t *testing.T) {
	sent := recordAPI(t, 200, map[string]any{})
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"issue", "update", "TSK-1", "--state", "Done"}, "issue update has no --state; did you mean --status?"},
		{[]string{"issue", "list", "-state=Done"}, "issue list has no --state; did you mean --status?"},
		{[]string{"issue", "create", "--title", "x", "--labels", "ready"}, "issue create has no --labels; did you mean --label?"},
		{[]string{"issue", "comment", "TSK-1", "--foo", "x"},
			"issue comment has no --foo; its flags are --actor --body --body-file --idempotency-key --json --parent"},
		// No label flag here, so the near miss for --labels does not apply.
		{[]string{"issue", "events", "TSK-1", "--labels", "x"}, "issue events has no --labels; its flags are --json --limit"},
		{[]string{"backup", "--foo"}, "backup has no --foo; its flags are --db --keep --to"},
		// --url is a flag of its own on this one, not half of --url/--token.
		{[]string{"service", "status", "--foo"}, "service status has no --foo; its flags are --json --label --url"},
	} {
		var err error
		captureStdout(t, func() { err = run(tc.args) })
		if exitCode(err) != 2 || err.Error() != tc.want {
			t.Errorf("%v = %v (exit %d)\nwant %s", tc.args, err, exitCode(err), tc.want)
		}
	}
	if len(*sent) != 0 {
		t.Errorf("refused commands still sent %+v", *sent)
	}
}

func TestUnknownIssueVerbGivesTheCommand(t *testing.T) {
	const update = "trackd issue update <key> --status <name>"
	for verb, want := range map[string]string{
		"state":    update,
		"move":     update,
		"close":    update,
		"edit":     update,
		"label":    "trackd issue update <key> --add-label <name>",
		"search":   "trackd issue list -q <words>",
		"comments": "trackd comment list <key>",
	} {
		err := run([]string{"issue", verb, "TSK-1"})
		want = fmt.Sprintf("unknown issue subcommand %q; use: %s", verb, want)
		if exitCode(err) != 2 || err.Error() != want {
			t.Errorf("issue %s = %v (exit %d), want %q", verb, err, exitCode(err), want)
		}
	}
	if err := run([]string{"issue", "frobnicate"}); exitCode(err) != 2 || err.Error() != `unknown issue subcommand "frobnicate"` {
		t.Errorf("issue frobnicate = %v (exit %d), want the plain error", err, exitCode(err))
	}
}

// The refusal of a label that does not exist says how to see the ones that do,
// for one issue and for an item of a batch.
func TestUnknownLabelPointsAtTheList(t *testing.T) {
	const want = `no label named "nope" (trackd label list)`
	refusal := map[string]any{"error": `label "nope": invalid reference`, "code": "invalid_ref"}

	recordAPI(t, 422, refusal)
	var err error
	out := captureStdout(t, func() { err = run([]string{"issue", "update", "TSK-1", "--add-label", "nope", "--json"}) })
	if exitCode(err) != 2 || err.Error() != want+" (HTTP 422 invalid_ref)" {
		t.Errorf("one issue = %v (exit %d), want %q", err, exitCode(err), want)
	}
	if out != "" {
		t.Errorf("printed %q before the error was reported", out)
	}
	if obj := errorObject(err); obj["error"] != want || obj["code"] != "invalid_ref" || obj["exit"] != 2 {
		t.Errorf("--json error = %v", obj)
	}

	recordAPI(t, 200, map[string]any{"results": []any{
		map[string]any{"key": "TSK-1", "ok": false, "status": 422, "error": refusal["error"], "code": refusal["code"]},
	}})
	out = captureStdout(t, func() { err = run([]string{"issue", "update", "TSK-1", "TSK-2", "--add-label", "nope"}) })
	if exitCode(err) != 2 || out != "TSK-1 failed: "+want+" (HTTP 422 invalid_ref)\n" {
		t.Errorf("a batch printed %q, %v (exit %d)", out, err, exitCode(err))
	}

	// Any other invalid reference is the server's own words.
	recordAPI(t, 422, map[string]any{"error": `status "Nope": invalid reference`, "code": "invalid_ref"})
	captureStdout(t, func() { err = run([]string{"issue", "update", "TSK-1", "--status", "Nope"}) })
	if want := `status "Nope": invalid reference (HTTP 422 invalid_ref)`; err == nil || err.Error() != want {
		t.Errorf("unknown status = %v, want %q", err, want)
	}
}

// The message above is recognised by the server's wording, so this holds the
// two together against the real one.
func TestUnknownLabelFromTheRealServer(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	token, err := st.CreateToken("builder", "agent")
	if err != nil {
		t.Fatal(err)
	}
	stubAPI(t, server.New(st, "test").Handler().ServeHTTP)
	t.Setenv("TRACKD_TOKEN", token)
	for _, args := range [][]string{
		{"issue", "create", "--title", "x", "--label", "nope"},
		{"issue", "list", "--label", "nope"},
	} {
		captureStdout(t, func() { err = run(args) })
		if exitCode(err) != 2 || !strings.HasPrefix(err.Error(), `no label named "nope" (trackd label list)`) {
			t.Errorf("%v = %v (exit %d)", args, err, exitCode(err))
		}
	}
}

// Group help has a line per verb with its main flags. Asked for with --help it
// is on stdout; a group with nothing after it carries the same text as a usage
// error. Every flag it names has to exist on that verb.
func TestGroupHelpListsVerbsWithTheirFlags(t *testing.T) {
	for group, verbs := range map[string][]string{
		"issue":   {"list", "show", "create", "update", "append", "comment", "relate", "events"},
		"comment": {"add", "list", "edit"},
	} {
		var err error
		help := captureStdout(t, func() { err = run([]string{group, "--help"}) })
		if err != nil {
			t.Errorf("%s --help = %v", group, err)
		}
		if err := run([]string{group}); exitCode(err) != 2 || err.Error()+"\n" != help {
			t.Errorf("%s with nothing after it = %v (exit %d), want the help as a usage error", group, err, exitCode(err))
		}
		lines := strings.Split(strings.TrimSuffix(help, "\n"), "\n")
		if len(lines) != len(verbs)+1 {
			t.Errorf("%s --help is %d lines, want a usage line and one per verb:\n%s", group, len(lines), help)
			continue
		}
		for i, verb := range verbs {
			words := strings.Fields(lines[i+1])
			if words[0] != verb {
				t.Errorf("%s --help line %d is %q, want %s", group, i+2, lines[i+1], verb)
				continue
			}
			all, flags := helpText(t, group, verb), 0
			for _, word := range words {
				if !strings.HasPrefix(word, "-") {
					continue
				}
				flags++
				if name := strings.Trim(word, "-,"); !strings.Contains(all, "  -"+name+"\n") && !strings.Contains(all, "  -"+name+" ") {
					t.Errorf("%s --help names %s, which %s %s does not have", group, word, group, verb)
				}
			}
			if flags == 0 {
				t.Errorf("%s --help names no flag for %s", group, verb)
			}
		}
	}
}

// --last trims what is printed and says how much it left out; the requests are
// the ones made without it.
func TestIssueShowLast(t *testing.T) {
	comments := []any{}
	for i := 1; i <= 5; i++ {
		comments = append(comments, map[string]any{"id": i, "issue_key": "TSK-1", "actor": "alex", "body": fmt.Sprintf("note %d", i)})
	}
	reply := map[string]any{"key": "TSK-1", "title": "Export", "comments": comments}

	sent := recordAPI(t, 200, reply)
	var err error
	captureStdout(t, func() { err = run([]string{"issue", "show", "TSK-1"}) })
	if err != nil {
		t.Fatal(err)
	}
	plain := *sent

	sent = recordAPI(t, 200, reply)
	out := captureStdout(t, func() { err = run([]string{"issue", "show", "TSK-1", "--last", "2"}) })
	if _, got, _ := strings.Cut(out, "Comments (5):\n"); err != nil || got != "  earlier comments left out: 3\n  [4  alex] note 4\n  [5  alex] note 5\n" {
		t.Errorf("--last 2 printed %q, %v", out, err)
	}
	if !reflect.DeepEqual(*sent, plain) {
		t.Errorf("--last sent %+v, want %+v", *sent, plain)
	}
	out = captureStdout(t, func() { err = run([]string{"issue", "show", "TSK-1", "--last", "5"}) })
	if err != nil || strings.Contains(out, "left out") || !strings.Contains(out, "note 1") {
		t.Errorf("--last 5 of 5 printed %q, %v; want every comment and no line about the rest", out, err)
	}

	for _, tc := range []struct {
		args  []string
		ids   []int64
		total any
	}{
		{[]string{"issue", "show", "TSK-1", "--json", "--last", "2"}, []int64{4, 5}, float64(5)},
		{[]string{"issue", "show", "TSK-1", "--json", "--last", "9"}, []int64{1, 2, 3, 4, 5}, float64(5)},
		{[]string{"issue", "show", "TSK-1", "--json"}, []int64{1, 2, 3, 4, 5}, nil},
	} {
		out := captureStdout(t, func() { err = run(tc.args) })
		var got struct {
			Comments []store.Comment `json:"comments"`
			Total    any             `json:"comments_total"`
		}
		if jsonErr := json.Unmarshal([]byte(out), &got); err != nil || jsonErr != nil {
			t.Errorf("%v printed %q, %v, %v", tc.args, out, err, jsonErr)
			continue
		}
		var ids []int64
		for _, c := range got.Comments {
			ids = append(ids, c.ID)
		}
		if !reflect.DeepEqual(ids, tc.ids) || got.Total != tc.total {
			t.Errorf("%v = comments %v, total %v; want %v, %v", tc.args, ids, got.Total, tc.ids, tc.total)
		}
	}

	sent = recordAPI(t, 200, reply)
	for _, n := range []string{"0", "-1"} {
		captureStdout(t, func() { err = run([]string{"issue", "show", "TSK-1", "--last", n}) })
		if exitCode(err) != 2 || len(*sent) != 0 {
			t.Errorf("--last %s = %v (exit %d), sent %+v; want a usage error and no request", n, err, exitCode(err), *sent)
		}
	}
}

// A bare number is a key: the server puts the configured prefix on it.
func TestDigitsOnlyKeys(t *testing.T) {
	for _, tc := range []struct {
		args  []string
		stdin string
		route string
	}{
		{[]string{"issue", "show", "42"}, "", "GET /api/v1/issues/42"},
		{[]string{"comment", "42", "--body", "-"}, "hello\n", "POST /api/v1/issues/42/comments"},
		{[]string{"comment", "edit", "7", "--body", "hello"}, "", "PATCH /api/v1/comments/7"},
		{[]string{"issue", "update", "42", "--status", "Done"}, "", "PATCH /api/v1/issues/42"},
	} {
		sent := recordAPI(t, 200, map[string]any{"id": 7, "key": "TSK-42", "issue_key": "TSK-42"})
		var err error
		withStdin(t, tc.stdin, func() {
			captureStdout(t, func() { err = run(tc.args) })
		})
		if err != nil || len(*sent) == 0 || (*sent)[0].route != tc.route {
			t.Errorf("%v sent %+v, %v; want %s", tc.args, *sent, err, tc.route)
		}
	}
}

// An update of several issues takes full keys. A bare number among several
// words is most often the end of an unquoted flag value ("--title Phase 2"),
// and reading it as a key would change an issue nobody named.
func TestSeveralKeysNeedTheirFullForm(t *testing.T) {
	for _, args := range [][]string{
		{"issue", "update", "TSK-1", "--title", "Phase", "2"},
		{"issue", "update", "41", "--title", "Phase", "2"},
		{"issue", "update", "41", "42", "--status", "Done"},
		{"issue", "update", "TSK-1", "42", "--status", "Done"},
		// The key was a shell variable that did not expand, so the number left
		// over from an unquoted value is the only word.
		{"issue", "update", "--title", "Phase", "2"},
		{"issue", "comment", "--body", "Phase", "2"},
		{"comment", "add", "--body", "Phase", "2"},
		{"issue", "append", "--text", "Step", "3"},
	} {
		sent := recordAPI(t, 200, map[string]any{"results": []any{}})
		var err error
		captureStdout(t, func() { err = run(args) })
		if exitCode(err) != 2 || len(*sent) != 0 {
			t.Errorf("%v = %v (exit %d), sent %+v; want a usage error and nothing sent", args, err, exitCode(err), *sent)
		} else if !strings.Contains(err.Error(), "quote a flag value that has spaces") {
			t.Errorf("%v message = %q", args, err)
		}
	}
	sent := recordAPI(t, 200, map[string]any{"results": []any{}})
	var err error
	captureStdout(t, func() { err = run([]string{"issue", "update", "TSK-1", "TSK-2", "--status", "Done"}) })
	if err != nil || len(*sent) != 1 || (*sent)[0].route != "PATCH /api/v1/issues" {
		t.Errorf("full keys sent %+v, %v; want one batch PATCH", *sent, err)
	}
}

// due, updated and parent can be asked for by name, and print what issue show
// prints for them. The columns printed when none are named stay as they were:
// scripts read them by position.
func TestDueUpdatedAndParentColumns(t *testing.T) {
	recordAPI(t, 200, map[string]any{"issues": []any{
		map[string]any{"key": "TSK-1", "status": "Todo", "title": "Export", "due_date": "2027-01-31", "updated_at": "2027-01-02T03:04:05.000Z", "parent": "TSK-9"},
		map[string]any{"key": "TSK-2", "status": "Todo", "title": "Import"},
	}})
	var err error
	out := captureStdout(t, func() { err = run([]string{"issue", "list", "--tsv", "--columns", "key,due,updated,parent"}) })
	if want := "TSK-1\t2027-01-31\t2027-01-02T03:04:05.000Z\tTSK-9\nTSK-2\t-\t-\t-\n"; err != nil || out != want {
		t.Errorf("printed %q, %v; want %q", out, err, want)
	}
	out = captureStdout(t, func() { err = run([]string{"issue", "list", "--tsv"}) })
	if want := "TSK-1\tTodo\t0\t-\t-\t-\tExport\nTSK-2\tTodo\t0\t-\t-\t-\tImport\n"; err != nil || out != want {
		t.Errorf("with no columns named printed %q, %v; want %q", out, err, want)
	}
}
