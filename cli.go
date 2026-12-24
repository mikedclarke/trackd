package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/mikedclarke/trackd/internal/client"
	"github.com/mikedclarke/trackd/internal/store"
)

// commonFlags are shared by every client command. The server address and
// token come from flags first, then TRACKD_URL / TRACKD_TOKEN.
type commonFlags struct {
	url     *string
	token   *string
	jsonOut *bool
}

func addCommon(fs *flag.FlagSet) *commonFlags {
	return &commonFlags{
		url:     fs.String("url", "", "server URL (default $TRACKD_URL, then http://127.0.0.1:8484)"),
		token:   fs.String("token", "", "API token (default $TRACKD_TOKEN)"),
		jsonOut: fs.Bool("json", false, "output JSON instead of a table"),
	}
}

func (c *commonFlags) client() (*client.Client, error) {
	base := *c.url
	if base == "" {
		base = os.Getenv("TRACKD_URL")
	}
	if base == "" {
		base = "http://127.0.0.1:8484"
	}
	token := *c.token
	if token == "" {
		token = os.Getenv("TRACKD_TOKEN")
	}
	if token == "" {
		// A token file keeps the credential out of the environment and the
		// process table, which is what a secret manager or a systemd
		// LoadCredential drop-in hands you.
		if path := os.Getenv("TRACKD_TOKEN_FILE"); path != "" {
			b, err := os.ReadFile(path)
			if err != nil {
				return nil, fmt.Errorf("reading $TRACKD_TOKEN_FILE %s: %w", path, err)
			}
			token = strings.TrimSpace(string(b))
		}
	}
	if token == "" {
		// Catch the common "forgot to authenticate" case here rather than
		// after a wasted round-trip. Reusing APIError keeps the exit code (4)
		// and the "unauthorized" machine code identical to a server 401. The
		// message names the URL it would have talked to, so a caller pointed at
		// the wrong server sees it here.
		return nil, &client.APIError{
			Status:  http.StatusUnauthorized,
			Code:    "unauthorized",
			Message: fmt.Sprintf("no API token set for %s (set $TRACKD_TOKEN, pass --token, or point $TRACKD_TOKEN_FILE at a file holding one)", base),
		}
	}
	return client.New(base, token), nil
}

// usageError is a mistake in the command line rather than a failure at the
// server. It exits 2, the same code the API's validation errors get.
type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }

func usagef(format string, args ...any) error {
	return &usageError{msg: fmt.Sprintf(format, args...)}
}

// fullKeyShape matches an issue key like TSK-742 in any case, with digits
// allowed after the first letter, so it matches every key an issue_prefix can
// make plus imported ones. A multi-key update checks each bare word against
// it, so an unquoted flag value ("--title Fix the bug", "--title Phase 2") is
// refused instead of being read as more keys. issueKeyShape also matches a
// bare number, which the server puts the configured prefix on: that names an
// issue wherever a command takes one key.
var (
	fullKeyShape  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*-[0-9]+$`)
	issueKeyShape = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9]*-)?[0-9]+$`)
)

// bareKeyFirst refuses a bare number as the key of a write unless it is the
// first word. After a flag it may be the tail of an unquoted value ("--title
// Phase 2") in a command whose own key was a shell variable that did not
// expand, and reading it as a key would write to an issue nobody named.
func bareKeyFirst(args []string, key string) error {
	if fullKeyShape.MatchString(key) || !issueKeyShape.MatchString(key) || args[0] == key {
		return nil
	}
	return usagef("%q is a bare number after a flag; put it first or give the full key, and quote a flag value that has spaces", key)
}

// oneOf returns the non-empty value of two flags that mean the same thing (a
// primary name and an alias), or a usage error if both are set. Empty is a
// valid result: the caller still enforces "required".
func oneOf(n1, v1, n2, v2 string) (string, error) {
	if v1 != "" && v2 != "" {
		return "", usagef("--%s and --%s are the same thing; pass one", n1, n2)
	}
	if v1 != "" {
		return v1, nil
	}
	return v2, nil
}

// groupUsage handles a command group (issue, project, token, ...) called with
// no subcommand or with a help request. Help prints the usage line and
// succeeds; no subcommand at all is a usage error. Each subcommand answers
// --help itself with its flag list.
func groupUsage(args []string, line string) (handled bool, err error) {
	if len(args) == 0 {
		return true, usagef("%s", line)
	}
	switch args[0] {
	case "help", "-h", "--help":
		fmt.Println(line)
		return true, nil
	}
	return false, nil
}

func printJSON(v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(b))
	return nil
}

// stringSlice implements a repeatable string flag.
type stringSlice []string

func (s *stringSlice) String() string     { return strings.Join(*s, ",") }
func (s *stringSlice) Set(v string) error { *s = append(*s, v); return nil }

func (s *stringSlice) hasEmpty() bool {
	for _, v := range *s {
		if v == "" {
			return true
		}
	}
	return false
}

// readValue returns v, or all of stdin when v is "-", so long markdown bodies
// can be piped in. Stdin is kept byte for byte, trailing newline included: a
// caller that writes a body and reads it back compares what it sent. Empty
// stdin is a mistake, never an instruction to write an empty description: a
// pipeline that produced nothing would otherwise wipe the field it was meant
// to fill.
func readValue(flagName, v string) (string, error) {
	if v != "-" {
		return v, nil
	}
	b, err := io.ReadAll(os.Stdin)
	if err != nil {
		return "", err
	}
	text := string(b)
	if strings.TrimSpace(text) == "" {
		return "", usagef("--%s -: stdin was empty", flagName)
	}
	return text, nil
}

// textValue is the text a command writes: the value of its text flag, or the
// whole of the file its file flag names, kept byte for byte like standard
// input and refused like it when there is nothing in it. "" means neither flag
// was given; the caller enforces "required".
func textValue(textFlag, text, fileFlag, path string) (string, error) {
	if path == "" {
		return readValue(textFlag, text)
	}
	if text != "" {
		return "", usagef("--%s and --%s both give the text; pass one", textFlag, fileFlag)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", usagef("--%s: %v", fileFlag, err)
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return "", usagef("--%s %s: file was empty", fileFlag, path)
	}
	return string(b), nil
}

// parseSet parses one flag set and turns a bad flag into a usage error, so a
// typo exits 2 like every other command-line mistake rather than landing in the
// exit 1 bucket a script reads as a trackd bug. The flag package writes its own
// message and a full usage dump on the way out; both are noise once the error
// carries the message, so the output is captured and replayed only for an
// explicit help request.
func parseSet(fs *flag.FlagSet, args []string) error {
	var out bytes.Buffer
	fs.SetOutput(&out)
	err := fs.Parse(args)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, flag.ErrHelp):
		fmt.Fprint(os.Stderr, out.String())
		return err
	}
	if name, ok := strings.CutPrefix(err.Error(), "flag provided but not defined: -"); ok {
		return unknownFlag(fs, name)
	}
	return usagef("%s", err)
}

// nearMisses are the flags callers type for one that exists under another name.
var nearMisses = map[string]string{"state": "status", "labels": "label"}

// unknownFlag says what to type instead of a flag the command does not have:
// the one that was meant, where that is known, or else every flag there is. The
// list leaves out aliases, and the --url and --token every client command takes.
func unknownFlag(fs *flag.FlagSet, name string) error {
	if meant := nearMisses[name]; fs.Lookup(meant) != nil {
		return usagef("%s has no --%s; did you mean --%s?", fs.Name(), name, meant)
	}
	isClient := fs.Lookup("url") != nil && fs.Lookup("token") != nil
	var names []string
	fs.VisitAll(func(f *flag.Flag) {
		if strings.HasPrefix(f.Usage, "alias for ") || isClient && (f.Name == "url" || f.Name == "token") {
			return
		}
		names = append(names, "--"+f.Name)
	})
	return usagef("%s has no --%s; its flags are %s", fs.Name(), name, strings.Join(names, " "))
}

// parseArgs parses flags and pulls out n positional arguments, which may sit
// anywhere among the flags: "issue show --json TSK-1" and "issue show TSK-1
// --json" are the same command.
func parseArgs(fs *flag.FlagSet, args []string, n int, usage string) ([]string, error) {
	positional, err := collectArgs(fs, args)
	if err != nil {
		return nil, err
	}
	if len(positional) != n {
		return nil, usagef("usage: %s", usage)
	}
	if err := checkEmptyFlags(fs); err != nil {
		return nil, err
	}
	return positional, nil
}

// collectArgs parses flags and returns the positional arguments without a
// fixed-count check, for a command that accepts a variable number of them.
func collectArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := parseSet(fs, args); err != nil {
			return nil, err
		}
		rest := fs.Args()
		if len(rest) == 0 {
			break
		}
		positional = append(positional, rest[0])
		args = rest[1:]
	}
	return positional, nil
}

// parseFlags is parseArgs for a command that takes no positional arguments.
func parseFlags(fs *flag.FlagSet, args []string, usage string) error {
	_, err := parseArgs(fs, args, 0, usage)
	return err
}

// checkEmptyFlags rejects a flag given a bare empty string. Clearing a field is
// explicit (--clear-project and friends), so an empty value is almost always a
// shell variable that did not expand.
func checkEmptyFlags(fs *flag.FlagSet) error {
	var bad string
	fs.Visit(func(f *flag.Flag) {
		if bad != "" {
			return
		}
		if s, ok := f.Value.(*stringSlice); ok {
			if s.hasEmpty() {
				bad = f.Name
			}
			return
		}
		if f.Value.String() == "" {
			bad = f.Name
		}
	})
	if bad == "" {
		return nil
	}
	if fs.Lookup("clear-"+bad) != nil {
		return usagef("--%s was given an empty value; use --clear-%s to clear the field", bad, bad)
	}
	return usagef("--%s was given an empty value", bad)
}

// setFlags reports which flags were given on the command line, so a patch can
// send only the fields the user actually named.
func setFlags(fs *flag.FlagSet) map[string]bool {
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	return set
}

// clearFlag registers a --clear-<name> boolean. Clearing is its own flag so
// that no empty string can ever silently erase a field.
func clearFlag(fs *flag.FlagSet, name, what string) *bool {
	return fs.Bool("clear-"+name, false, "clear the "+what)
}

// labelSet reads --labels. A value that names no label, such as the "," two
// unset shell variables leave, is refused like an empty one: the set it would
// replace is only ever emptied by --clear-labels.
func labelSet(csv string) (*[]string, error) {
	labels := splitCSV(csv)
	if len(labels) == 0 {
		return nil, usagef("--labels was given an empty value; use --clear-labels to clear the field")
	}
	return &labels, nil
}

// strp is the pointer form used by every patch type: a set field, an unset one
// (nil), or an explicit clear (a pointer to "").
func strp(s string) *string { return &s }

const issueHelp = `usage: trackd issue <verb> [flags]  (every flag of a verb: trackd issue <verb> --help)
  list                     --status --type --label --project --assignee --priority -q --all --columns --json
  show <key>               --last --json
  create                   --title --description --status --priority --project --label --parent
  update <key> [<key>...]  --status --priority --add-label --remove-label --assignee --project --append
  append <key>             --text or --text-file
  comment <key>            --body or --body-file, --parent
  relate <key> <key>       --type --remove
  events <key>             --limit`

func cmdIssue(args []string) error {
	if done, err := groupUsage(args, issueHelp); done {
		return err
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		return issueList(rest)
	case "show", "get", "view":
		// "get" and "view" are the common wrong guesses for "show".
		return issueShow(rest)
	case "create":
		return issueCreate(rest)
	case "update":
		return issueUpdate(rest)
	case "append":
		return issueAppend(rest)
	case "comment":
		return issueComment(rest)
	case "relate":
		return issueRelate(rest)
	case "events":
		return issueEvents(rest)
	default:
		if command := issueVerbMeant[sub]; command != "" {
			return usagef("unknown issue subcommand %q; use: %s", sub, command)
		}
		return usagef("unknown issue subcommand %q", sub)
	}
}

// issueVerbMeant maps a verb issue does not have to the command that does it.
var issueVerbMeant = map[string]string{
	"state":    "trackd issue update <key> --status <name>",
	"move":     "trackd issue update <key> --status <name>",
	"close":    "trackd issue update <key> --status <name>",
	"edit":     "trackd issue update <key> --status <name>",
	"label":    "trackd issue update <key> --add-label <name>",
	"search":   "trackd issue list -q <words>",
	"comments": "trackd comment list <key>",
}

func issueList(args []string) error {
	fs := flag.NewFlagSet("issue list", flag.ContinueOnError)
	common := addCommon(fs)
	var statuses, types, labels, excludeLabels stringSlice
	fs.Var(&statuses, "status", "filter by status name (repeatable, matches any)")
	fs.Var(&types, "type", "filter by status type: triage|backlog|unstarted|started|completed|canceled (repeatable)")
	fs.Var(&labels, "label", "filter by label (repeatable, matches all)")
	fs.Var(&excludeLabels, "exclude-label", "exclude issues carrying this label (repeatable)")
	project := fs.String("project", "", "filter by project slug")
	parent := fs.String("parent", "", "filter by parent issue key")
	assignee := fs.String("assignee", "", "filter by assignee name")
	milestone := fs.String("milestone", "", "filter by milestone name")
	queryFlag := fs.String("q", "", "substring search over key, title, description and comments")
	search := fs.String("search", "", "alias for -q")
	var priorities stringSlice
	fs.Var(&priorities, "priority", "filter by priority: 0-4 or a word (repeatable, matches any)")
	createdBy := fs.String("created-by", "", "only issues created by this actor")
	view := fs.String("view", "", "start from a saved view's filter; the other flags narrow or re-sort it")
	updatedSince := fs.String("updated-since", "", "only issues updated at or after this RFC3339 time")
	completedSince := fs.String("completed-since", "", "only issues completed at or after this RFC3339 time")
	archived := fs.Bool("archived", false, "include archived issues")
	archivedOnly := fs.Bool("archived-only", false, "only archived issues")
	orderBy := fs.String("order-by", "", "sort order: updated (default; created with --all), created, priority")
	limit := fs.Int("limit", 0, "maximum results per page (default 100, max 500)")
	offset := fs.Int("offset", 0, "skip this many results")
	all := fs.Bool("all", false, "follow next_offset and print every page, not just the first; sorts by created unless --order-by is given; an issue that leaves the filter mid-walk can shift one neighbour off the page boundary")
	columns := fs.String("columns", "", "flat output of only these columns, comma-separated from "+strings.Join(issueColumns, ",")+" (default "+strings.Join(defaultColumns, ",")+"); not valid with --json")
	tsv := fs.Bool("tsv", false, "flat tab-separated output for machine reading, no padding; not valid with --json")
	if err := parseFlags(fs, args, "trackd issue list [flags]"); err != nil {
		return err
	}
	query, err := oneOf("q", *queryFlag, "search", *search)
	if err != nil {
		return err
	}
	flat := *tsv || *columns != ""
	if *common.jsonOut && flat {
		return usagef("--columns and --tsv format the table output; they cannot be combined with --json")
	}
	cols, err := issueColumnList(*columns)
	if err != nil {
		return err
	}
	q := client.IssueQuery{
		Statuses: statuses, StatusTypes: types, Labels: labels, ExcludeLabels: excludeLabels,
		Project: *project, Parent: *parent, Assignee: *assignee, Milestone: *milestone,
		Query: query, CreatedBy: *createdBy, View: *view,
		UpdatedSince: *updatedSince, CompletedSince: *completedSince,
		OrderBy: *orderBy, Limit: *limit, Offset: *offset,
	}
	for _, raw := range priorities {
		p, err := parsePriority(raw)
		if err != nil {
			return err
		}
		q.Priorities = append(q.Priorities, p)
	}
	if *all && q.Limit == 0 {
		q.Limit = 500 // the server's largest page: the fewest round trips
	}
	if *all && q.OrderBy == "" {
		// The default order is most recently updated first, so an update
		// between two pages would shift every later row: one issue repeated,
		// another never shown. Oldest created first shifts only when an issue
		// leaves the filter.
		q.OrderBy = "created"
	}
	switch {
	case *archivedOnly:
		q.Archived = "only"
	case *archived:
		q.Archived = "true"
	}
	cl, err := common.client()
	if err != nil {
		return err
	}
	issues, next, err := cl.ListIssues(q)
	if err != nil {
		return err
	}
	for *all && next != nil {
		q.Offset = *next
		var page []store.Issue
		if page, next, err = cl.ListIssues(q); err != nil {
			return err
		}
		issues = append(issues, page...)
	}
	if *common.jsonOut {
		return printJSON(map[string]any{"issues": issues, "next_offset": next})
	}
	if flat {
		return printIssuesFlat(issues, cols, *tsv, next)
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "KEY\tSTATUS\tPRI\tPROJECT\tASSIGNEE\tLABELS\tTITLE")
	for _, i := range issues {
		fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\t%s\t%s\n",
			i.Key, i.Status, i.Priority, i.Project, i.Assignee, strings.Join(i.Labels, ","), truncate(i.Title, 70))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if next != nil {
		fmt.Printf("more results: --offset %d (or --all)\n", *next)
	}
	return nil
}

func issueShow(args []string) error {
	fs := flag.NewFlagSet("issue show", flag.ContinueOnError)
	common := addCommon(fs)
	last := fs.Int("last", 0, "print only the newest N comments, and how many earlier ones were left out")
	fs.Bool("comments", false, "changes nothing: the comments are always printed")
	lead, err := parseArgs(fs, args, 1, "trackd issue show <key> [flags]")
	if err != nil {
		return err
	}
	trim := setFlags(fs)["last"]
	if trim && *last < 1 {
		return usagef("--last must be 1 or more")
	}
	key := lead[0]
	c, err := common.client()
	if err != nil {
		return err
	}
	issue, err := c.GetIssue(key)
	if err != nil {
		return err
	}
	comments, err := c.ListComments(key)
	if err != nil {
		return err
	}
	relations, err := c.ListRelations(key)
	if err != nil {
		return err
	}
	total := len(comments)
	if trim && total > *last {
		comments = comments[total-*last:]
	}
	if *common.jsonOut {
		doc := map[string]any{"issue": issue, "comments": comments, "relations": relations}
		if trim {
			doc["comments_total"] = total
		}
		return printJSON(doc)
	}
	fmt.Printf("%s  %s (%s)  priority %d  version %d\n", issue.Key, issue.Status, issue.StatusType, issue.Priority, issue.Version)
	fmt.Println(issue.Title)
	fmt.Println()
	fmt.Printf("project: %s  parent: %s  due: %s\n", orDash(issue.Project), orDash(issue.Parent), orDash(issue.DueDate))
	fmt.Printf("assignee: %s  milestone: %s\n", orDash(issue.Assignee), orDash(issue.Milestone))
	fmt.Printf("labels:  %s\n", orDash(strings.Join(issue.Labels, ",")))
	fmt.Printf("created: %s  updated: %s\n", issue.CreatedAt, issue.UpdatedAt)
	if issue.ArchivedAt != "" {
		fmt.Printf("archived: %s\n", issue.ArchivedAt)
	}
	if issue.Description != "" {
		fmt.Println()
		fmt.Println(issue.Description)
	}
	if len(relations) > 0 {
		fmt.Println()
		fmt.Println("Relations:")
		for _, r := range relations {
			fmt.Printf("  %s %s %s\n", r.IssueKey, r.Type, r.RelatedKey)
		}
	}
	if len(comments) > 0 {
		fmt.Println()
		fmt.Printf("Comments (%d):\n", total)
		if left := total - len(comments); left > 0 {
			fmt.Printf("  earlier comments left out: %d\n", left)
		}
		for _, c := range comments {
			who := c.Actor
			if who == "" {
				who = "unknown"
			}
			reply := ""
			if c.ParentID != 0 {
				reply = fmt.Sprintf(" reply to %d", c.ParentID)
			}
			fmt.Printf("  [%d %s %s%s] %s\n", c.ID, c.CreatedAt, who, reply, c.Body)
		}
	}
	return nil
}

func issueCreate(args []string) error {
	fs := flag.NewFlagSet("issue create", flag.ContinueOnError)
	common := addCommon(fs)
	title := fs.String("title", "", "issue title (required)")
	description := fs.String("description", "", "issue description; use - to read stdin")
	status := fs.String("status", "", "initial status (default Triage)")
	priority := fs.String("priority", "0", "priority: 0-4 or a word (none|urgent|high|medium|low)")
	project := fs.String("project", "", "project slug")
	parent := fs.String("parent", "", "parent issue key")
	assignee := fs.String("assignee", "", "assignee name (person or agent)")
	milestone := fs.String("milestone", "", "milestone name within the project")
	due := fs.String("due", "", "due date (YYYY-MM-DD)")
	var labels stringSlice
	fs.Var(&labels, "label", "label to apply (repeatable; the label must already exist)")
	idempotencyKey := fs.String("idempotency-key", "", "repeat-safe key: a second create with the same key returns the first issue")
	actor := fs.String("actor", "", "actor recorded on the audit trail (default: token name)")
	if err := parseFlags(fs, args, "trackd issue create --title <title> [flags]"); err != nil {
		return err
	}
	desc, err := readValue("description", *description)
	if err != nil {
		return err
	}
	prio, err := parsePriority(*priority)
	if err != nil {
		return err
	}
	cl, err := common.client()
	if err != nil {
		return err
	}
	issue, created, err := cl.CreateIssue(client.IssueCreate{
		Title: *title, Description: desc, Status: *status, Priority: prio,
		Project: *project, Parent: *parent, Assignee: *assignee, Milestone: *milestone,
		DueDate: *due, Labels: labels, Actor: *actor, IdempotencyKey: *idempotencyKey,
	})
	if err != nil {
		return err
	}
	if *common.jsonOut {
		return printJSON(struct {
			*store.Issue
			Created bool `json:"created"`
		}{issue, created})
	}
	if !created {
		fmt.Printf("issue %s already exists under this key; nothing was created\n", issue.Key)
		return nil
	}
	fmt.Printf("%s created (%s)\n", issue.Key, issue.Status)
	return nil
}

func issueUpdate(args []string) error {
	fs := flag.NewFlagSet("issue update", flag.ContinueOnError)
	common := addCommon(fs)
	title := fs.String("title", "", "new title")
	description := fs.String("description", "", "replacement description; use - to read stdin (needs --replace-description when one is already written)")
	replaceDescription := fs.Bool("replace-description", false, "allow --description to overwrite an existing description (admin token only)")
	appendText := fs.String("append", "", "text to add to the end of the description; use - to read stdin")
	status := fs.String("status", "", "new status")
	priority := fs.String("priority", "0", "new priority: 0-4 or a word (none|urgent|high|medium|low)")
	project := fs.String("project", "", "project slug")
	parent := fs.String("parent", "", "parent issue key")
	assignee := fs.String("assignee", "", "assignee name")
	milestone := fs.String("milestone", "", "milestone name within the project")
	due := fs.String("due", "", "due date (YYYY-MM-DD)")
	labelsCSV := fs.String("labels", "", "comma-separated labels, replacing the current set")
	var addLabels, removeLabels stringSlice
	fs.Var(&addLabels, "add-label", "label to add, keeping the others (repeatable)")
	fs.Var(&removeLabels, "remove-label", "label to remove (repeatable)")
	expectedVersion := fs.Int64("expected-version", -1, "fail with a conflict unless the issue is still at this version")
	clearDescription := clearFlag(fs, "description", "description (implies --replace-description; admin token only)")
	clearLabels := clearFlag(fs, "labels", "whole label set")
	clearProject := clearFlag(fs, "project", "project")
	clearParent := clearFlag(fs, "parent", "parent")
	clearAssignee := clearFlag(fs, "assignee", "assignee")
	clearMilestone := clearFlag(fs, "milestone", "milestone")
	clearDue := clearFlag(fs, "due", "due date")
	archive := fs.Bool("archive", false, "archive the issue")
	unarchive := fs.Bool("unarchive", false, "unarchive the issue")
	actor := fs.String("actor", "", "actor recorded on the audit trail (default: token name)")
	keys, err := collectArgs(fs, args)
	if err != nil {
		return err
	}
	if len(keys) == 0 {
		return usagef("usage: trackd issue update <key> [<key>...] [flags]")
	}
	if len(keys) > 1 {
		for _, k := range keys {
			if fullKeyShape.MatchString(k) {
				continue
			}
			if issueKeyShape.MatchString(k) {
				return usagef("%q is a bare number, and an update of several issues takes full keys; quote a flag value that has spaces", k)
			}
			return usagef("%q is not an issue key; quote a flag value that has spaces", k)
		}
	}
	if err := bareKeyFirst(args, keys[0]); err != nil {
		return err
	}
	if err := checkEmptyFlags(fs); err != nil {
		return err
	}
	set := setFlags(fs)
	key := keys[0]
	c, err := common.client()
	if err != nil {
		return err
	}

	patch := client.IssuePatch{Actor: *actor, ReplaceDescription: *replaceDescription}
	if set["title"] {
		patch.Title = strp(*title)
	}
	if set["description"] && *clearDescription {
		return usagef("--description and --clear-description do the same job; pick one")
	}
	if set["description"] {
		desc, err := readValue("description", *description)
		if err != nil {
			return err
		}
		patch.Description = strp(desc)
	}
	if *clearDescription {
		patch.Description = strp("")
		patch.ReplaceDescription = true
	}
	if set["append"] {
		text, err := readValue("append", *appendText)
		if err != nil {
			return err
		}
		patch.AppendDescription = strp(text)
	}
	if set["status"] {
		patch.Status = strp(*status)
	}
	if set["priority"] {
		prio, err := parsePriority(*priority)
		if err != nil {
			return err
		}
		patch.Priority = &prio
	}
	for _, f := range []struct {
		name  string
		value *string
		clear *bool
		dst   **string
	}{
		{"project", project, clearProject, &patch.Project},
		{"parent", parent, clearParent, &patch.Parent},
		{"assignee", assignee, clearAssignee, &patch.Assignee},
		{"milestone", milestone, clearMilestone, &patch.Milestone},
		{"due", due, clearDue, &patch.DueDate},
	} {
		if set[f.name] && *f.clear {
			return usagef("--%s and --clear-%s do the same job; pick one", f.name, f.name)
		}
		switch {
		case set[f.name]:
			*f.dst = strp(*f.value)
		case *f.clear:
			*f.dst = strp("")
		}
	}
	if (set["labels"] || *clearLabels) && (len(addLabels) > 0 || len(removeLabels) > 0) {
		return usagef("--labels replaces the whole set; it cannot be combined with --add-label or --remove-label")
	}
	if set["labels"] && *clearLabels {
		return usagef("--labels and --clear-labels do the same job; pick one")
	}
	if set["labels"] {
		if patch.Labels, err = labelSet(*labelsCSV); err != nil {
			return err
		}
	}
	if *clearLabels {
		empty := []string{}
		patch.Labels = &empty
	}
	patch.AddLabels = addLabels
	patch.RemoveLabels = removeLabels
	if set["expected-version"] {
		patch.ExpectedVersion = expectedVersion
	}
	if *archive && *unarchive {
		return usagef("--archive and --unarchive contradict each other")
	}
	if *archive {
		patch.Archived = archive
	}
	if *unarchive {
		no := false
		patch.Archived = &no
	}

	if len(keys) > 1 {
		return updateMany(c, keys, patch, set, *common.jsonOut)
	}

	if isEmptyPatch(patch) {
		return usagef("nothing to update: give at least one field flag")
	}
	issue, err := c.UpdateIssue(key, patch)
	if err != nil {
		// Replacing a description is admin-only; when an agent token is refused,
		// point at the append path that is open to it rather than leaving the
		// bare "forbidden".
		if patch.ReplaceDescription {
			var apiErr *client.APIError
			if errors.As(err, &apiErr) && apiErr.Status == http.StatusForbidden {
				return fmt.Errorf("%w; to add to the description instead use: trackd issue append %s --text -", err, key)
			}
		}
		return err
	}
	return reportIssue(issue, *common.jsonOut, "updated")
}

// updateMany applies one patch to several issues in a single batch request.
// The server updates each issue on its own, with its own audit event, and one
// refusal does not stop the rest, so the report has a line per key.
func updateMany(c *client.Client, keys []string, patch client.IssuePatch, set map[string]bool, jsonOut bool) error {
	switch {
	case set["expected-version"]:
		return usagef("--expected-version names one issue's version; it takes one key")
	case isEmptyPatch(patch):
		return usagef("nothing to update: give at least one field flag")
	}
	updates := make([]client.IssueBatchUpdate, len(keys))
	for i, k := range keys {
		updates[i] = client.IssueBatchUpdate{Key: k, Patch: patch}
	}
	results, err := c.UpdateIssues(updates)
	if err != nil {
		return err
	}
	if jsonOut {
		if err := printJSON(map[string]any{"results": results}); err != nil {
			return err
		}
	}
	var failed []client.IssueBatchResult
	for _, r := range results {
		switch {
		case !r.OK:
			failed = append(failed, r)
			if !jsonOut {
				fmt.Printf("%s failed: %s (HTTP %d %s)\n", r.Key, r.Error, r.Status, r.Code)
			}
		case !jsonOut:
			fmt.Printf("%s updated (%s, version %d)\n", r.Issue.Key, r.Issue.Status, r.Issue.Version)
		}
	}
	if len(failed) == 0 {
		return nil
	}
	first := failed[0]
	return &batchError{failed: len(failed), total: len(results),
		first: &client.APIError{Status: first.Status, Code: first.Code, Message: first.Key + ": " + first.Error}}
}

// batchError is a batch in which some items were refused. The per-item report
// is already printed, --json included, so main adds only the stderr line. It
// unwraps to the first refusal, whose status sets the exit code.
type batchError struct {
	failed, total int
	first         *client.APIError
}

func (e *batchError) Error() string {
	return fmt.Sprintf("%d of %d updates failed; first: %s", e.failed, e.total, e.first)
}

func (e *batchError) Unwrap() error { return e.first }

// isEmptyPatch reports whether a patch would send no field at all, which is a
// mistyped command rather than a request worth making.
func isEmptyPatch(p client.IssuePatch) bool {
	return p.Title == nil && p.Description == nil && p.AppendDescription == nil && p.Status == nil && p.Priority == nil &&
		p.Project == nil && p.Parent == nil && p.Assignee == nil && p.Milestone == nil &&
		p.DueDate == nil && p.Labels == nil && len(p.AddLabels) == 0 && len(p.RemoveLabels) == 0 &&
		p.Archived == nil
}

func reportIssue(issue *store.Issue, jsonOut bool, verb string) error {
	if jsonOut {
		return printJSON(issue)
	}
	fmt.Printf("%s %s (%s, version %d)\n", issue.Key, verb, issue.Status, issue.Version)
	return nil
}

func issueAppend(args []string) error {
	fs := flag.NewFlagSet("issue append", flag.ContinueOnError)
	common := addCommon(fs)
	text := fs.String("text", "", "text to add to the end of the description; use - to read stdin")
	bodyAlias := fs.String("body", "", "alias for --text")
	textFile := fs.String("text-file", "", "read the text from this file")
	bodyFileAlias := fs.String("body-file", "", "alias for --text-file")
	idempotencyKey := fs.String("idempotency-key", "", "repeat-safe key: a second append with the same key adds nothing")
	actor := fs.String("actor", "", "actor recorded on the audit trail (default: token name)")
	lead, err := parseArgs(fs, args, 1, "trackd issue append <key> --text <text>")
	if err != nil {
		return err
	}
	if err := bareKeyFirst(args, lead[0]); err != nil {
		return err
	}
	raw, err := oneOf("text", *text, "body", *bodyAlias)
	if err != nil {
		return err
	}
	path, err := oneOf("text-file", *textFile, "body-file", *bodyFileAlias)
	if err != nil {
		return err
	}
	body, err := textValue("text", raw, "text-file", path)
	if err != nil {
		return err
	}
	if body == "" {
		return usagef("usage: trackd issue append <key> --text <text>")
	}
	cl, err := common.client()
	if err != nil {
		return err
	}
	issue, err := cl.AppendDescription(lead[0], client.DescriptionAppend{
		Text: body, Actor: *actor, IdempotencyKey: *idempotencyKey,
	})
	if err != nil {
		return err
	}
	return reportIssue(issue, *common.jsonOut, "appended")
}

func issueComment(args []string) error {
	fs := flag.NewFlagSet("issue comment", flag.ContinueOnError)
	common := addCommon(fs)
	bodyFlag := fs.String("body", "", "comment body (this or --body-file is required); use - to read stdin")
	textAlias := fs.String("text", "", "alias for --body")
	bodyFile := fs.String("body-file", "", "read the comment body from this file")
	parent := fs.Int64("parent", 0, "reply to this comment id")
	idempotencyKey := fs.String("idempotency-key", "", "repeat-safe key: a second comment with the same key returns the first")
	actor := fs.String("actor", "", "actor recorded on the comment (default: token name)")
	lead, err := parseArgs(fs, args, 1, "trackd issue comment <key> --body <text> [flags]")
	if err != nil {
		return err
	}
	if err := bareKeyFirst(args, lead[0]); err != nil {
		return err
	}
	raw, err := oneOf("body", *bodyFlag, "text", *textAlias)
	if err != nil {
		return err
	}
	text, err := textValue("body", raw, "body-file", *bodyFile)
	if err != nil {
		return err
	}
	if text == "" {
		return usagef("usage: trackd issue comment <key> --body <text> [flags]")
	}
	cl, err := common.client()
	if err != nil {
		return err
	}
	comment, created, err := cl.AddComment(lead[0], client.CommentCreate{
		Body: text, ParentID: *parent, Actor: *actor, IdempotencyKey: *idempotencyKey,
	})
	if err != nil {
		return err
	}
	if *common.jsonOut {
		return printJSON(struct {
			*store.Comment
			Created bool `json:"created"`
		}{comment, created})
	}
	if !created {
		fmt.Printf("comment %d already exists under this key on %s; nothing was added\n", comment.ID, comment.IssueKey)
		return nil
	}
	fmt.Printf("comment %d added to %s as %s\n", comment.ID, comment.IssueKey, orDash(comment.Actor))
	return nil
}

const commentHelp = `usage: trackd comment <verb> [flags]  (every flag of a verb: trackd comment <verb> --help)
  add <key>   --body or --body-file, --parent --idempotency-key  (the same as: trackd issue comment <key>)
  list <key>  --json
  edit <id>   --body or --body-file, --idempotency-key`

func cmdComment(args []string) error {
	if done, err := groupUsage(args, commentHelp); done {
		return err
	}
	sub, rest := args[0], args[1:]
	// A bare issue key means "add a comment to this issue": accept it, like
	// `comment add`, as an alias for `issue comment` so the natural guess just
	// works. `trackd comment TSK-1 --body ...` and `trackd issue comment TSK-1
	// --body ...` are the same command.
	if issueKeyShape.MatchString(sub) {
		return issueComment(args)
	}
	switch sub {
	case "add":
		return issueComment(rest)
	case "list":
		return commentList(rest)
	case "edit":
		return commentEdit(rest)
	case "create", "new", "-":
		return usagef("to add a comment use: trackd issue comment <key> --body <text>")
	default:
		return usagef("unknown comment subcommand %q; use `trackd comment list <key>`, `trackd comment edit <id>`, or `trackd issue comment <key> --body <text>`", sub)
	}
}

// commentList shows an issue's comments with their ids, so a caller editing or
// replying to one reads the id off the list instead of guessing it.
func commentList(args []string) error {
	fs := flag.NewFlagSet("comment list", flag.ContinueOnError)
	common := addCommon(fs)
	lead, err := parseArgs(fs, args, 1, "trackd comment list <key> [flags]")
	if err != nil {
		return err
	}
	cl, err := common.client()
	if err != nil {
		return err
	}
	comments, err := cl.ListComments(lead[0])
	if err != nil {
		return err
	}
	if *common.jsonOut {
		return printJSON(map[string]any{"comments": comments})
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tCREATED\tACTOR\tREPLY-TO\tBODY")
	for _, c := range comments {
		reply := "-"
		if c.ParentID != 0 {
			reply = strconv.FormatInt(c.ParentID, 10)
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\n", c.ID, c.CreatedAt, orDash(c.Actor), reply, truncate(c.Body, 60))
	}
	return w.Flush()
}

func commentEdit(args []string) error {
	fs := flag.NewFlagSet("comment edit", flag.ContinueOnError)
	common := addCommon(fs)
	bodyFlag := fs.String("body", "", "replacement body (this or --body-file is required); use - to read stdin")
	textAlias := fs.String("text", "", "alias for --body")
	bodyFile := fs.String("body-file", "", "read the replacement body from this file")
	idempotencyKey := fs.String("idempotency-key", "", "repeat-safe key: a second edit with the same key changes nothing")
	actor := fs.String("actor", "", "actor recorded on the audit trail (default: token name)")
	lead, err := parseArgs(fs, args, 1, "trackd comment edit <id> --body <text> [flags]")
	if err != nil {
		return err
	}
	id, err := strconv.ParseInt(lead[0], 10, 64)
	if err != nil {
		return usagef("comment id must be a number, got %q", lead[0])
	}
	raw, err := oneOf("body", *bodyFlag, "text", *textAlias)
	if err != nil {
		return err
	}
	text, err := textValue("body", raw, "body-file", *bodyFile)
	if err != nil {
		return err
	}
	if text == "" {
		return usagef("usage: trackd comment edit <id> --body <text> [flags]")
	}
	cl, err := common.client()
	if err != nil {
		return err
	}
	comment, err := cl.UpdateComment(id, client.CommentEdit{
		Body: text, Actor: *actor, IdempotencyKey: *idempotencyKey,
	})
	if err != nil {
		return err
	}
	if *common.jsonOut {
		return printJSON(comment)
	}
	fmt.Printf("comment %d edited on %s\n", comment.ID, comment.IssueKey)
	return nil
}

func issueRelate(args []string) error {
	fs := flag.NewFlagSet("issue relate", flag.ContinueOnError)
	common := addCommon(fs)
	typ := fs.String("type", "relates", "relation type: blocks, relates, or duplicate")
	remove := fs.Bool("remove", false, "remove the relation instead of adding it")
	actor := fs.String("actor", "", "actor recorded on the audit trail (default: token name)")
	lead, err := parseArgs(fs, args, 2, "trackd issue relate <key> <related-key> --type <blocks|relates|duplicate> [--remove]")
	if err != nil {
		return err
	}
	cl, err := common.client()
	if err != nil {
		return err
	}
	relations, removed, err := cl.SaveRelation(lead[0], lead[1], *typ, *remove, *actor)
	if err != nil {
		return err
	}
	if *common.jsonOut {
		return printJSON(map[string]any{"relations": relations, "removed": removed})
	}
	// Removing a relation that was not there is not a failure, so say which of
	// the two happened rather than leaving the caller to diff the list.
	if *remove {
		if removed {
			fmt.Printf("removed %s %s %s\n", lead[0], *typ, lead[1])
		} else {
			fmt.Printf("no %s %s %s relation to remove\n", lead[0], *typ, lead[1])
		}
	}
	for _, r := range relations {
		fmt.Printf("%s %s %s\n", r.IssueKey, r.Type, r.RelatedKey)
	}
	if len(relations) == 0 {
		fmt.Println("no relations")
	}
	return nil
}

func issueEvents(args []string) error {
	fs := flag.NewFlagSet("issue events", flag.ContinueOnError)
	common := addCommon(fs)
	limit := fs.Int("limit", 0, "maximum events (default 100)")
	lead, err := parseArgs(fs, args, 1, "trackd issue events <key> [flags]")
	if err != nil {
		return err
	}
	cl, err := common.client()
	if err != nil {
		return err
	}
	events, err := cl.ListIssueEvents(lead[0], *limit)
	if err != nil {
		return err
	}
	if *common.jsonOut {
		return printJSON(map[string]any{"events": events})
	}
	return printEvents(events, false)
}

// cmdEvents is the global activity feed: everything that happened, in the order
// it happened, with a cursor to pick up from next time.
func cmdEvents(args []string) error {
	fs := flag.NewFlagSet("events", flag.ContinueOnError)
	common := addCommon(fs)
	since := fs.String("since", "", "only events at or after this RFC3339 time")
	afterID := fs.Int64("after-id", 0, "only events after this event id (the cursor from a previous run)")
	entity := fs.String("entity", "", "filter by entity type: issue, project, milestone, label, token, setting or view (a comment or a relation is recorded against its issue)")
	var keys stringSlice
	fs.Var(&keys, "key", "only this issue's events (repeatable, up to 100: several issues' histories in one request)")
	limit := fs.Int("limit", 0, "maximum events (default 100, max 1000)")
	if err := parseFlags(fs, args, "trackd events [flags]"); err != nil {
		return err
	}
	cl, err := common.client()
	if err != nil {
		return err
	}
	events, next, err := cl.ListEvents(client.EventQuery{
		Since: *since, AfterID: *afterID, Entity: *entity, IssueKeys: keys, Limit: *limit,
	})
	if err != nil {
		return err
	}
	if *common.jsonOut {
		return printJSON(map[string]any{"events": events, "next_after_id": next})
	}
	if err := printEvents(events, true); err != nil {
		return err
	}
	if next != nil {
		fmt.Printf("more events: --after-id %d\n", *next)
	}
	return nil
}

func printEvents(events []store.Event, withEntity bool) error {
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	if withEntity {
		fmt.Fprintln(w, "ID\tTIME\tENTITY\tACTION\tACTOR")
		for _, e := range events {
			fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\n", e.ID, e.CreatedAt, orDash(e.EntityKey), e.Action, orDash(e.Actor))
		}
	} else {
		fmt.Fprintln(w, "TIME\tACTION\tACTOR")
		for _, e := range events {
			fmt.Fprintf(w, "%s\t%s\t%s\n", e.CreatedAt, e.Action, orDash(e.Actor))
		}
	}
	return w.Flush()
}

func cmdProject(args []string) error {
	if done, err := groupUsage(args, "usage: trackd project <list|show|create|update> [flags]"); done {
		return err
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		return projectList(rest)
	case "show":
		return projectShow(rest)
	case "create":
		return projectCreate(rest)
	case "update":
		return projectUpdate(rest)
	default:
		return usagef("unknown project subcommand %q", sub)
	}
}

func projectList(args []string) error {
	fs := flag.NewFlagSet("project list", flag.ContinueOnError)
	common := addCommon(fs)
	archived := fs.Bool("archived", false, "include archived projects")
	if err := parseFlags(fs, args, "trackd project list [flags]"); err != nil {
		return err
	}
	cl, err := common.client()
	if err != nil {
		return err
	}
	projects, err := cl.ListProjects(*archived)
	if err != nil {
		return err
	}
	if *common.jsonOut {
		return printJSON(map[string]any{"projects": projects})
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "SLUG\tSTATUS\tSTART\tTARGET\tLABELS\tNAME")
	for _, p := range projects {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
			p.Slug, p.Status, orDash(p.StartDate), orDash(p.TargetDate), strings.Join(p.Labels, ","), p.Name)
	}
	return w.Flush()
}

func projectShow(args []string) error {
	fs := flag.NewFlagSet("project show", flag.ContinueOnError)
	common := addCommon(fs)
	lead, err := parseArgs(fs, args, 1, "trackd project show <slug> [flags]")
	if err != nil {
		return err
	}
	cl, err := common.client()
	if err != nil {
		return err
	}
	project, err := cl.GetProject(lead[0])
	if err != nil {
		return err
	}
	if *common.jsonOut {
		return printJSON(project)
	}
	fmt.Printf("%s  %s\n", project.Slug, project.Status)
	fmt.Println(project.Name)
	fmt.Printf("labels: %s\n", orDash(strings.Join(project.Labels, ",")))
	fmt.Printf("start: %s  target: %s  completed: %s\n",
		orDash(project.StartDate), orDash(project.TargetDate), orDash(project.CompletedAt))
	fmt.Printf("created: %s  updated: %s\n", project.CreatedAt, project.UpdatedAt)
	if project.Description != "" {
		fmt.Println()
		fmt.Println(project.Description)
	}
	return nil
}

func projectCreate(args []string) error {
	fs := flag.NewFlagSet("project create", flag.ContinueOnError)
	common := addCommon(fs)
	name := fs.String("name", "", "project name (required)")
	slug := fs.String("slug", "", "project slug (default: derived from name)")
	description := fs.String("description", "", "project description; use - to read stdin")
	status := fs.String("status", "", "project status: backlog (default), planned, started, paused, completed, canceled")
	start := fs.String("start", "", "start date (YYYY-MM-DD)")
	target := fs.String("target", "", "target date (YYYY-MM-DD)")
	var labels stringSlice
	fs.Var(&labels, "label", "label to apply (repeatable; the label must already exist)")
	actor := fs.String("actor", "", "actor recorded on the audit trail (default: token name)")
	if err := parseFlags(fs, args, "trackd project create --name <name> [flags]"); err != nil {
		return err
	}
	desc, err := readValue("description", *description)
	if err != nil {
		return err
	}
	cl, err := common.client()
	if err != nil {
		return err
	}
	project, err := cl.CreateProject(client.ProjectCreate{
		Name: *name, Slug: *slug, Description: desc, Status: *status,
		Labels: labels, StartDate: *start, TargetDate: *target, Actor: *actor,
	})
	if err != nil {
		return err
	}
	if *common.jsonOut {
		return printJSON(project)
	}
	fmt.Printf("%s created\n", project.Slug)
	return nil
}

func projectUpdate(args []string) error {
	fs := flag.NewFlagSet("project update", flag.ContinueOnError)
	common := addCommon(fs)
	name := fs.String("name", "", "new name")
	description := fs.String("description", "", "new description; use - to read stdin")
	status := fs.String("status", "", "new status: backlog, planned, started, paused, completed, canceled")
	labelsCSV := fs.String("labels", "", "comma-separated labels, replacing the current set")
	var addLabels, removeLabels stringSlice
	fs.Var(&addLabels, "add-label", "label to add, keeping the others (repeatable)")
	fs.Var(&removeLabels, "remove-label", "label to remove (repeatable)")
	start := fs.String("start", "", "start date (YYYY-MM-DD)")
	target := fs.String("target", "", "target date (YYYY-MM-DD)")
	clearDescription := clearFlag(fs, "description", "description")
	clearLabels := clearFlag(fs, "labels", "whole label set")
	clearStart := clearFlag(fs, "start", "start date")
	clearTarget := clearFlag(fs, "target", "target date")
	archive := fs.Bool("archive", false, "archive the project")
	unarchive := fs.Bool("unarchive", false, "unarchive the project")
	actor := fs.String("actor", "", "actor recorded on the audit trail (default: token name)")
	lead, err := parseArgs(fs, args, 1, "trackd project update <slug> [flags]")
	if err != nil {
		return err
	}
	set := setFlags(fs)
	patch := client.ProjectPatch{Actor: *actor, AddLabels: addLabels, RemoveLabels: removeLabels}
	if set["name"] {
		patch.Name = strp(*name)
	}
	if set["status"] {
		patch.Status = strp(*status)
	}
	for _, f := range []struct {
		name  string
		value *string
		clear *bool
		dst   **string
	}{
		{"description", description, clearDescription, &patch.Description},
		{"start", start, clearStart, &patch.StartDate},
		{"target", target, clearTarget, &patch.TargetDate},
	} {
		if set[f.name] && *f.clear {
			return usagef("--%s and --clear-%s do the same job; pick one", f.name, f.name)
		}
		switch {
		case set[f.name]:
			value := *f.value
			if f.name == "description" {
				if value, err = readValue("description", value); err != nil {
					return err
				}
			}
			*f.dst = strp(value)
		case *f.clear:
			*f.dst = strp("")
		}
	}
	if (set["labels"] || *clearLabels) && (len(addLabels) > 0 || len(removeLabels) > 0) {
		return usagef("--labels replaces the whole set; it cannot be combined with --add-label or --remove-label")
	}
	if set["labels"] && *clearLabels {
		return usagef("--labels and --clear-labels do the same job; pick one")
	}
	if set["labels"] {
		if patch.Labels, err = labelSet(*labelsCSV); err != nil {
			return err
		}
	}
	if *clearLabels {
		empty := []string{}
		patch.Labels = &empty
	}
	if *archive && *unarchive {
		return usagef("--archive and --unarchive contradict each other")
	}
	if *archive {
		patch.Archived = archive
	}
	if *unarchive {
		no := false
		patch.Archived = &no
	}
	cl, err := common.client()
	if err != nil {
		return err
	}
	project, err := cl.UpdateProject(lead[0], patch)
	if err != nil {
		return err
	}
	if *common.jsonOut {
		return printJSON(project)
	}
	fmt.Printf("%s updated (%s)\n", project.Slug, project.Status)
	return nil
}

func cmdLabel(args []string) error {
	if done, err := groupUsage(args, "usage: trackd label <list|add> [flags]"); done {
		return err
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		fs := flag.NewFlagSet("label list", flag.ContinueOnError)
		common := addCommon(fs)
		if err := parseFlags(fs, rest, "trackd label list [flags]"); err != nil {
			return err
		}
		cl, err := common.client()
		if err != nil {
			return err
		}
		labels, err := cl.ListLabels()
		if err != nil {
			return err
		}
		if *common.jsonOut {
			return printJSON(map[string]any{"labels": labels})
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "NAME\tCOLOR")
		for _, l := range labels {
			fmt.Fprintf(w, "%s\t%s\n", l.Name, l.Color)
		}
		return w.Flush()
	case "add":
		fs := flag.NewFlagSet("label add", flag.ContinueOnError)
		common := addCommon(fs)
		color := fs.String("color", "", "label color, e.g. #ff0000")
		lead, err := parseArgs(fs, rest, 1, "trackd label add <name> [--color <hex>]")
		if err != nil {
			return err
		}
		cl, err := common.client()
		if err != nil {
			return err
		}
		label, err := cl.CreateLabel(lead[0], *color)
		if err != nil {
			return err
		}
		if *common.jsonOut {
			return printJSON(label)
		}
		fmt.Printf("label %s\n", label.Name)
		return nil
	default:
		return usagef("unknown label subcommand %q", sub)
	}
}

func cmdMilestone(args []string) error {
	if done, err := groupUsage(args, "usage: trackd milestone <list|create|update> [flags]"); done {
		return err
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		fs := flag.NewFlagSet("milestone list", flag.ContinueOnError)
		common := addCommon(fs)
		project := fs.String("project", "", "filter by project slug")
		archived := fs.Bool("archived", false, "include archived milestones")
		if err := parseFlags(fs, rest, "trackd milestone list [flags]"); err != nil {
			return err
		}
		cl, err := common.client()
		if err != nil {
			return err
		}
		milestones, err := cl.ListMilestones(*project, *archived)
		if err != nil {
			return err
		}
		if *common.jsonOut {
			return printJSON(map[string]any{"milestones": milestones})
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "ID\tPROJECT\tNAME\tTARGET\tARCHIVED")
		for _, m := range milestones {
			fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\n", m.ID, m.Project, m.Name, orDash(m.TargetDate), m.ArchivedAt)
		}
		return w.Flush()
	case "create":
		fs := flag.NewFlagSet("milestone create", flag.ContinueOnError)
		common := addCommon(fs)
		project := fs.String("project", "", "project slug (required)")
		name := fs.String("name", "", "milestone name (required)")
		description := fs.String("description", "", "milestone description; use - to read stdin")
		target := fs.String("target", "", "target date (YYYY-MM-DD)")
		actor := fs.String("actor", "", "actor recorded on the audit trail (default: token name)")
		if err := parseFlags(fs, rest, "trackd milestone create --project <slug> --name <name> [flags]"); err != nil {
			return err
		}
		desc, err := readValue("description", *description)
		if err != nil {
			return err
		}
		cl, err := common.client()
		if err != nil {
			return err
		}
		milestone, err := cl.CreateMilestone(client.MilestoneCreate{
			Project: *project, Name: *name, Description: desc, TargetDate: *target, Actor: *actor,
		})
		if err != nil {
			return err
		}
		if *common.jsonOut {
			return printJSON(milestone)
		}
		fmt.Printf("milestone %d: %s (%s)\n", milestone.ID, milestone.Name, milestone.Project)
		return nil
	case "update":
		fs := flag.NewFlagSet("milestone update", flag.ContinueOnError)
		common := addCommon(fs)
		name := fs.String("name", "", "new name")
		description := fs.String("description", "", "new description; use - to read stdin")
		target := fs.String("target", "", "target date (YYYY-MM-DD)")
		clearDescription := clearFlag(fs, "description", "description")
		clearTarget := clearFlag(fs, "target", "target date")
		archive := fs.Bool("archive", false, "archive the milestone")
		unarchive := fs.Bool("unarchive", false, "unarchive the milestone")
		actor := fs.String("actor", "", "actor recorded on the audit trail (default: token name)")
		lead, err := parseArgs(fs, rest, 1, "trackd milestone update <id> [flags]")
		if err != nil {
			return err
		}
		set := setFlags(fs)
		patch := client.MilestonePatch{Actor: *actor}
		if set["name"] {
			patch.Name = strp(*name)
		}
		for _, f := range []struct {
			name  string
			value *string
			clear *bool
			dst   **string
		}{
			{"description", description, clearDescription, &patch.Description},
			{"target", target, clearTarget, &patch.TargetDate},
		} {
			if set[f.name] && *f.clear {
				return usagef("--%s and --clear-%s do the same job; pick one", f.name, f.name)
			}
			switch {
			case set[f.name]:
				value := *f.value
				if f.name == "description" {
					if value, err = readValue("description", value); err != nil {
						return err
					}
				}
				*f.dst = strp(value)
			case *f.clear:
				*f.dst = strp("")
			}
		}
		if *archive && *unarchive {
			return usagef("--archive and --unarchive contradict each other")
		}
		if *archive {
			patch.Archived = archive
		}
		if *unarchive {
			no := false
			patch.Archived = &no
		}
		cl, err := common.client()
		if err != nil {
			return err
		}
		milestone, err := cl.UpdateMilestone(lead[0], patch)
		if err != nil {
			return err
		}
		if *common.jsonOut {
			return printJSON(milestone)
		}
		fmt.Printf("milestone %d updated\n", milestone.ID)
		return nil
	default:
		return usagef("unknown milestone subcommand %q", sub)
	}
}

func cmdStatuses(args []string) error {
	fs := flag.NewFlagSet("statuses", flag.ContinueOnError)
	common := addCommon(fs)
	positional, err := collectArgs(fs, args)
	if err != nil {
		return err
	}
	// `project list` and `label list` train a `list` verb; accept and ignore a
	// single `list` so `statuses list` behaves as bare `statuses`, but keep
	// rejecting anything else.
	tolerated := len(positional) == 0 || (len(positional) == 1 && positional[0] == "list")
	if !tolerated {
		return usagef("usage: trackd statuses [flags]")
	}
	if err := checkEmptyFlags(fs); err != nil {
		return err
	}
	cl, err := common.client()
	if err != nil {
		return err
	}
	statuses, err := cl.ListStatuses()
	if err != nil {
		return err
	}
	if *common.jsonOut {
		return printJSON(map[string]any{"statuses": statuses})
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tTYPE")
	for _, s := range statuses {
		fmt.Fprintf(w, "%s\t%s\n", s.Name, s.Type)
	}
	return w.Flush()
}

func cmdHealth(args []string) error {
	fs := flag.NewFlagSet("health", flag.ContinueOnError)
	common := addCommon(fs)
	if err := parseFlags(fs, args, "trackd health [flags]"); err != nil {
		return err
	}
	cl, err := common.client()
	if err != nil {
		return err
	}
	health, status, err := cl.Health()
	if err != nil {
		return err
	}
	if *common.jsonOut {
		if err := printJSON(health); err != nil {
			return err
		}
	} else if err := printHealth(health); err != nil {
		return err
	}
	// A degraded server answers 503. The report is already printed; the exit
	// code is what a monitor reads.
	if status != 200 {
		return &reportedError{&client.APIError{Status: status, Code: "degraded", Message: "server reports degraded health"}}
	}
	return nil
}

// reportedError is a check that failed after its report was printed, --json
// included, so main adds only the stderr line: a second JSON object would
// leave stdout unparseable. It unwraps to the error that sets the exit code.
type reportedError struct{ err error }

func (e *reportedError) Error() string { return e.err.Error() }
func (e *reportedError) Unwrap() error { return e.err }

// printHealth is the human form of the report, one row per fact, in the order
// an operator asks the questions. The report is a loose map, so every lookup
// tolerates a field the server did not send.
func printHealth(health map[string]any) error {
	backup := healthSection(health, "backup")
	integrity := healthSection(health, "integrity")
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "FIELD\tVALUE")
	fmt.Fprintf(w, "status\t%s\n", healthField(health, "status"))
	fmt.Fprintf(w, "version\t%s\n", healthField(health, "version"))
	fmt.Fprintf(w, "schema\t%s\n", healthField(health, "schema"))
	fmt.Fprintf(w, "backup\t%s\n", healthBackup(backup))
	fmt.Fprintf(w, "integrity\t%s\n", healthIntegrity(integrity))
	if msg := healthField(backup, "error"); msg != "-" {
		fmt.Fprintf(w, "backup error\t%s\n", msg)
	}
	return w.Flush()
}

func healthSection(health map[string]any, name string) map[string]any {
	section, _ := health[name].(map[string]any)
	return section
}

// healthField renders one value of the report. JSON numbers arrive as floats
// and every field is optional, so a missing one reads as a dash rather than an
// invented zero.
func healthField(section map[string]any, name string) string {
	value, ok := section[name]
	if !ok || value == nil || value == "" {
		return "-"
	}
	if f, ok := value.(float64); ok {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	return fmt.Sprintf("%v", value)
}

func healthBackup(backup map[string]any) string {
	at := healthField(backup, "last_at")
	if at == "-" {
		return "no snapshot recorded"
	}
	age, ok := backup["age_seconds"].(float64)
	if !ok {
		return at
	}
	return fmt.Sprintf("%s ago (%s)", (time.Duration(age) * time.Second).Round(time.Second), at)
}

func healthIntegrity(integrity map[string]any) string {
	state := "failed"
	if ok, _ := integrity["ok"].(bool); ok {
		state = "ok"
	}
	at := healthField(integrity, "checked_at")
	if at == "-" {
		return state + " (never checked)"
	}
	return fmt.Sprintf("%s (checked %s)", state, at)
}

// exitCode maps an error to the process exit status. The classes are stable:
// scripts branch on them, so a not-found stays 3 whatever the message says.
func exitCode(err error) int {
	if err == nil {
		return 0
	}
	// An explicit help request is a success: the usage text has already been
	// printed, and a caller that asked for help did not hit an error.
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	var usage *usageError
	if errors.As(err, &usage) {
		return 2
	}
	var apiErr *client.APIError
	if errors.As(err, &apiErr) {
		switch {
		case apiErr.Status == 400 || apiErr.Status == 422:
			return 2
		case apiErr.Status == 404:
			return 3
		case apiErr.Status == 401 || apiErr.Status == 403:
			return 4
		case apiErr.Status == 409:
			return 5
		case apiErr.Status >= 500:
			return 6
		}
		return 1
	}
	var transport *client.TransportError
	if errors.As(err, &transport) {
		return 6
	}
	if errors.Is(err, errNoDatabase) {
		return 3
	}
	// A server-side command writing the file directly gets the store's error.
	switch {
	case errors.Is(err, store.ErrConflict), errors.Is(err, store.ErrLocked), errors.Is(err, os.ErrExist):
		return 5
	case errors.Is(err, store.ErrUnverifiedDump):
		return 2
	}
	return 1
}

// errorObject is what --json prints on failure, so a caller parsing stdout gets
// the same machine-readable shape whether the command worked or not.
func errorObject(err error) map[string]any {
	obj := map[string]any{"error": err.Error(), "code": "internal", "exit": exitCode(err)}
	var usage *usageError
	var apiErr *client.APIError
	var transport *client.TransportError
	switch {
	case errors.As(err, &apiErr):
		obj["error"] = apiErr.Message
		obj["code"] = apiErr.Code
		obj["status"] = apiErr.Status
	case errors.As(err, &usage) || errors.Is(err, flag.ErrHelp):
		obj["code"] = "usage"
	case errors.As(err, &transport):
		obj["code"] = "unreachable"
	case errors.Is(err, store.ErrConflict):
		obj["code"] = "conflict"
	}
	return obj
}

// wantsJSON scans the raw arguments for --json. The flag lives on each
// subcommand's flag set, but an error can happen before that set is parsed and
// the output shape has to be decided either way.
func wantsJSON(args []string) bool {
	for _, a := range args {
		switch a {
		case "-json", "--json", "-json=true", "--json=true":
			return true
		case "--":
			return false
		}
	}
	return false
}

func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return []string{}
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func truncate(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n-1]) + "…"
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// issueColumns are the columns the flat list output can show. defaultColumns
// are the ones it shows, in that order, when none are named: a script reads
// them by position, so a new column is one to ask for by name.
var (
	issueColumns   = []string{"key", "status", "priority", "project", "assignee", "labels", "title", "due", "updated", "parent"}
	defaultColumns = issueColumns[:7]
)

// issueColumnList resolves a --columns spec to a validated column order, or the
// default columns when the spec is empty.
func issueColumnList(spec string) ([]string, error) {
	if strings.TrimSpace(spec) == "" {
		return defaultColumns, nil
	}
	parts := splitCSV(spec)
	cols := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.ToLower(p)
		if !contains(issueColumns, p) {
			return nil, usagef("unknown column %q; choose from %s", p, strings.Join(issueColumns, ","))
		}
		cols = append(cols, p)
	}
	return cols, nil
}

func issueColumnValue(i store.Issue, col string) string {
	switch col {
	case "key":
		return i.Key
	case "status":
		return i.Status
	case "priority":
		return strconv.Itoa(i.Priority)
	case "project":
		return orDash(i.Project)
	case "assignee":
		return orDash(i.Assignee)
	case "labels":
		return orDash(strings.Join(i.Labels, ","))
	case "title":
		return i.Title
	case "due":
		return orDash(i.DueDate)
	case "updated":
		return orDash(i.UpdatedAt)
	case "parent":
		return orDash(i.Parent)
	}
	return ""
}

// tsvCell puts a value on one line, so nothing inside it reads as another
// column or another record.
var tsvCell = strings.NewReplacer("\r\n", " ", "\t", " ", "\n", " ", "\r", " ")

// printIssuesFlat is the lightweight queue read: only the selected columns. With
// tsv it emits tab-separated records (no header, no padding, no footer) of whole
// values for machine reading; otherwise it is a narrower aligned table with a
// header and long titles cut.
func printIssuesFlat(issues []store.Issue, cols []string, tsv bool, next *int) error {
	row := func(i store.Issue) string {
		cells := make([]string, len(cols))
		for c, col := range cols {
			cells[c] = issueColumnValue(i, col)
			if tsv {
				cells[c] = tsvCell.Replace(cells[c])
			} else if col == "title" {
				cells[c] = truncate(cells[c], 70)
			}
		}
		return strings.Join(cells, "\t")
	}
	if tsv {
		for _, i := range issues {
			fmt.Println(row(i))
		}
		// The records stay clean; the cut is still said, where a reader of
		// stdout does not trip over it.
		if next != nil {
			fmt.Fprintf(os.Stderr, "more results: --offset %d (or --all)\n", *next)
		}
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	header := make([]string, len(cols))
	for c, col := range cols {
		header[c] = strings.ToUpper(col)
	}
	fmt.Fprintln(w, strings.Join(header, "\t"))
	for _, i := range issues {
		fmt.Fprintln(w, row(i))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if next != nil {
		fmt.Printf("more results: --offset %d (or --all)\n", *next)
	}
	return nil
}

// priorityWords are the --priority words, indexed to the int the API takes; the
// order tracks store's priority labels (none=0 ... low=4).
var priorityWords = []string{"none", "urgent", "high", "medium", "low"}

// parsePriority accepts either the 0-4 int or a case-insensitive priority word.
func parsePriority(v string) (int, error) {
	if n, err := strconv.Atoi(v); err == nil {
		if n < 0 || n > 4 {
			return 0, usagef("--priority %d out of range; use 0-4 or one of %s", n, strings.Join(priorityWords, ", "))
		}
		return n, nil
	}
	for i, w := range priorityWords {
		if strings.EqualFold(v, w) {
			return i, nil
		}
	}
	return 0, usagef("--priority %q not recognised; use 0-4 or one of %s", v, strings.Join(priorityWords, ", "))
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}
