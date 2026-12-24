package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/mikedclarke/trackd/internal/server"
	"github.com/mikedclarke/trackd/internal/store"
)

const version = "0.10.0"

func main() {
	err := run(os.Args[1:])
	if err == nil {
		return
	}
	printError(os.Args[1:], err)
	os.Exit(exitCode(err))
}

// printError reports a failed command. --json callers parse stdout, so the
// machine-readable error goes there and the human line to stderr. A help
// request is not a failure: the flag package has already printed the usage,
// so neither the JSON error object nor the stderr line is added for it. A
// batch with refused items, or a report that failed its check, has already
// printed the one JSON document, so only the stderr line is added.
func printError(args []string, err error) {
	var batch *batchError
	var reported *reportedError
	if wantsJSON(args) && !errors.Is(err, flag.ErrHelp) && !errors.As(err, &batch) && !errors.As(err, &reported) {
		_ = printJSON(errorObject(err))
	}
	if !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "trackd:", err)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		usage()
		return nil
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "version", "--version":
		fmt.Println("trackd", version)
		return nil
	case "serve":
		return cmdServe(rest)
	case "issue":
		return cmdIssue(rest)
	case "show", "get":
		return issueShow(rest)
	case "list":
		return issueList(rest)
	case "comment":
		return cmdComment(rest)
	case "events":
		return cmdEvents(rest)
	case "project":
		return cmdProject(rest)
	case "label":
		return cmdLabel(rest)
	case "view":
		return cmdView(rest)
	case "milestone":
		return cmdMilestone(rest)
	case "statuses":
		return cmdStatuses(rest)
	case "health":
		return cmdHealth(rest)
	case "token":
		return cmdToken(rest)
	case "setting":
		return cmdSetting(rest)
	case "service":
		return cmdService(rest)
	case "backup":
		return cmdBackup(rest)
	case "restore":
		return cmdRestore(rest)
	case "export":
		return cmdExport(rest)
	case "import":
		return cmdImport(rest)
	case "help", "-h", "--help":
		// "trackd help issue update" is "trackd issue update --help".
		if len(rest) > 0 {
			return run(append(rest, "--help"))
		}
		usage()
		return nil
	default:
		// An issue subcommand that writes, typed at the top level (`trackd
		// create`): point at the real command instead of dumping the whole
		// usage screen. The ones that only read simply run, above.
		if nested := issueSubcommandGuess(cmd); nested != "" {
			return usagef("unknown command %q; did you mean %q?", cmd, nested)
		}
		usage()
		return usagef("unknown command %q", cmd)
	}
}

// issueSubcommandGuess maps a bare verb that is really an issue subcommand to
// the command the caller meant, or "" when it is not one of them.
func issueSubcommandGuess(cmd string) string {
	switch cmd {
	case "create", "update", "append", "relate":
		return "trackd issue " + cmd
	}
	return ""
}

func defaultDB() string {
	if v := os.Getenv("TRACKD_DB"); v != "" {
		return v
	}
	return "trackd.db"
}

// openError turns the two open failures an operator can act on into plain
// advice instead of a wrapped sentinel.
func openError(path string, err error) error {
	switch {
	case errors.Is(err, store.ErrIntegrity):
		return fmt.Errorf("%s failed its integrity check and was not opened; restore the newest verified snapshot into a new file with: trackd restore --db <new path> <snapshot>", path)
	case errors.Is(err, store.ErrSchemaNewer):
		return fmt.Errorf("%s was written by a newer trackd; upgrade this binary before opening the file", path)
	case errors.Is(err, store.ErrLocked):
		return fmt.Errorf("another trackd is running on %s: %w", path, store.ErrLocked)
	}
	return err
}

// openLocked opens the database read-write under the exclusive lock, taken
// before the file is touched, so a command that writes to the file can never
// run behind a live server's back. Close releases the lock.
func openLocked(path string) (*store.Store, error) {
	st, err := store.OpenWith(path, store.Options{Exclusive: true})
	if err != nil {
		return nil, openError(path, err)
	}
	return st, nil
}

// errNoDatabase is what a command that changes an existing database reports
// when there is none at the path: creating one would hand back a token or a
// setting the real server never sees.
var errNoDatabase = errors.New("no database")

// openExisting is openLocked for a database that must already exist.
func openExisting(path string) (*store.Store, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w at %s", errNoDatabase, path)
	}
	return openLocked(path)
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	db := fs.String("db", defaultDB(), "database path")
	addr := fs.String("addr", ":8484", "listen address")
	backupDir := fs.String("backup-dir", "", "snapshot directory; enables the backup scheduler")
	backupEvery := fs.Duration("backup-every", 24*time.Hour, "interval between scheduled backups")
	backupKeep := fs.Int("backup-keep", 14, "scheduled backups to retain (0 = never prune)")
	backupTimeout := fs.Duration("backup-timeout", 10*time.Minute, "abandon a backup run that exceeds this")
	if err := parseFlags(fs, args, "trackd serve [flags]"); err != nil {
		return err
	}
	// The pre-migration snapshot belongs with the other backups when there is
	// a backup directory: it is the copy you want if a migration goes wrong.
	st, err := store.OpenWith(*db, store.Options{SnapshotDir: *backupDir, Exclusive: true})
	if err != nil {
		return openError(*db, err)
	}
	defer st.Close()

	tokens, err := st.ListTokens()
	if err != nil {
		return err
	}
	if len(tokens) == 0 {
		plaintext, err := st.CreateToken("admin", "admin")
		if err != nil {
			return err
		}
		// stderr, so redirecting stdout to a log file does not put a live
		// credential in it.
		fmt.Fprintf(os.Stderr, "created initial admin token (store it now; it is never shown again):\n  %s\n", plaintext)
	}

	srv := server.New(st, version)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go srv.RunBackups(ctx, server.BackupConfig{Dir: *backupDir, Every: *backupEvery, Keep: *backupKeep, Timeout: *backupTimeout})

	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       server.ReadTimeout,
		WriteTimeout:      server.WriteTimeout,
		IdleTimeout:       server.IdleTimeout,
	}
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		log.Print("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), server.ShutdownBudget)
		defer cancel()
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			log.Printf("shutdown: %v", err)
		}
	}()
	log.Printf("trackd %s listening on %s (db %s)", version, *addr, *db)
	if err := httpSrv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-shutdownDone
	// Every request has finished, so the write-ahead log can be folded into
	// the database file and truncated before the process exits.
	if err := st.Checkpoint(); err != nil {
		log.Printf("%v", err)
	}
	return nil
}

func cmdToken(args []string) error {
	if done, err := groupUsage(args, "usage: trackd token <add|list|revoke> [flags]"); done {
		return err
	}
	sub, rest := args[0], args[1:]
	fs := flag.NewFlagSet("token "+sub, flag.ContinueOnError)
	db := fs.String("db", defaultDB(), "database path")
	role := fs.String("role", "agent", "token role: agent, admin or read-only (add only)")
	names, err := collectArgs(fs, rest)
	if err != nil {
		return err
	}
	if err := checkEmptyFlags(fs); err != nil {
		return err
	}
	switch sub {
	case "add":
		if len(names) != 1 {
			return usagef("usage: trackd token add [--db <path>] [--role agent|admin|read-only] <name>")
		}
		st, err := openExisting(*db)
		if err != nil {
			return err
		}
		defer st.Close()
		plaintext, err := st.CreateToken(names[0], *role)
		if err != nil {
			return err
		}
		fmt.Println(plaintext)
		return nil
	case "list":
		if len(names) != 0 {
			return usagef("usage: trackd token list [--db <path>]")
		}
		// Read-only: listing tokens while the server runs is safe and common.
		st, err := store.OpenReadOnly(*db)
		if err != nil {
			return openError(*db, err)
		}
		defer st.Close()
		tokens, err := st.ListTokens()
		if err != nil {
			return err
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "NAME\tROLE\tCREATED\tLAST USED\tREVOKED")
		for _, t := range tokens {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", t.Name, t.Role, t.CreatedAt, t.LastUsedAt, t.RevokedAt)
		}
		return w.Flush()
	case "revoke":
		if len(names) != 1 {
			return usagef("usage: trackd token revoke [--db <path>] <name>")
		}
		st, err := openExisting(*db)
		if err != nil {
			return err
		}
		defer st.Close()
		if err := st.RevokeToken(names[0]); err != nil {
			return err
		}
		fmt.Println("revoked", names[0])
		return nil
	default:
		return usagef("unknown token subcommand %q", sub)
	}
}

func cmdBackup(args []string) error {
	fs := flag.NewFlagSet("backup", flag.ContinueOnError)
	db := fs.String("db", defaultDB(), "database path")
	to := fs.String("to", "backups", "snapshot directory")
	keep := fs.Int("keep", 0, "prune all but the newest N snapshots (0 = never prune)")
	if err := parseFlags(fs, args, "trackd backup [flags]"); err != nil {
		return err
	}
	// Read-only: a snapshot of a database a server is serving is the normal
	// case, and this way the command can never migrate or write to the file.
	s, err := store.OpenReadOnly(*db)
	if err != nil {
		return openError(*db, err)
	}
	defer s.Close()
	snap, err := s.Backup(*to)
	if err != nil {
		return err
	}
	fmt.Println(snap)
	if *keep > 0 {
		removed, err := store.PruneBackups(*to, *keep)
		if err != nil {
			return err
		}
		for _, path := range removed {
			fmt.Println("pruned", path)
		}
	}
	return nil
}

func cmdRestore(args []string) error {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	db := fs.String("db", defaultDB(), "destination database path (must not exist)")
	names, err := parseArgs(fs, args, 1, "trackd restore [--db <path>] <snapshot.db>")
	if err != nil {
		return err
	}
	snapshot := names[0]
	// A live server holds the lock on <db>.lock, which stays where it is when
	// the database file is moved aside, so the lock is taken whether or not
	// the file exists and held until the restore is done.
	release, err := store.LockExclusive(*db)
	if err != nil {
		return openError(*db, err)
	}
	defer release()
	if err := store.Restore(snapshot, *db); err != nil {
		return err
	}
	fmt.Println("restored", snapshot, "to", *db)
	return nil
}

func cmdExport(args []string) error {
	fs := flag.NewFlagSet("export", flag.ContinueOnError)
	db := fs.String("db", defaultDB(), "database path")
	out := fs.String("out", "", "output file (default stdout)")
	if err := parseFlags(fs, args, "trackd export [flags]"); err != nil {
		return err
	}
	// Read-only: exporting a database a server is serving is the normal case.
	s, err := store.OpenReadOnly(*db)
	if err != nil {
		return openError(*db, err)
	}
	defer s.Close()
	if *out == "" {
		return s.ExportDump(os.Stdout)
	}
	return writeNewFile(*out, s.ExportDump)
}

// writeNewFile writes path through a temp file beside it and publishes it only
// once write has finished and the bytes are synced, so a failed write never
// leaves a file under the final name. Link refuses an existing path, which
// keeps the never-overwrite promise without a check-then-write race; the
// Lstat only refuses early, before the work.
//
// The temp file has a fixed name, so a run killed before its cleanup leaves it
// behind; the next run to the same path takes it over and starts it afresh. An
// advisory lock on it, held until it is removed, is what tells a leftover from
// another export still writing there, which is refused. Every write goes
// through the locked handle, and only once the name is known to point at that
// very file, so a link or a swapped file at the temp name is never written.
// Where no lock can be taken, a leftover cannot be told from a running export,
// so the temp file is created exclusively and any file already there refused.
func writeNewFile(path string, write func(io.Writer) error) (err error) {
	if _, err := os.Lstat(path); err == nil {
		return &os.PathError{Op: "open", Path: path, Err: os.ErrExist}
	}
	tmp := path + ".partial"
	locked := true
	f, err := store.LockFile(tmp)
	switch {
	case errors.Is(err, store.ErrLocked):
		return fmt.Errorf("another export to %s is still running: %w", path, store.ErrLocked)
	case errors.Is(err, store.ErrLockUnsupported):
		locked = false
		if f, err = os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		if err := lockedFileAt(f, tmp); err != nil {
			f.Close()
			return err
		}
	}
	// With the lock, the temp file is removed while still locked and closed
	// after. Without one there is nothing to hold, and Windows cannot remove
	// or link a file that is still open, so it is closed first.
	defer func() {
		if !locked {
			f.Close()
		}
		rmErr := os.Remove(tmp)
		if locked {
			f.Close()
		}
		if err == nil && rmErr != nil {
			err = rmErr
		}
	}()
	if locked {
		// A taken-over leftover may hold old bytes under a wider mode.
		if err := f.Chmod(0o600); err != nil {
			return err
		}
		if err := f.Truncate(0); err != nil {
			return err
		}
	}
	if err := write(f); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if !locked {
		if err := f.Close(); err != nil {
			return err
		}
	}
	return os.Link(tmp, path)
}

// lockedFileAt checks that name is a plain file and the very one f has open.
func lockedFileAt(f *os.File, name string) error {
	named, err := os.Lstat(name)
	if err != nil {
		return err
	}
	held, err := f.Stat()
	if err != nil {
		return err
	}
	if !named.Mode().IsRegular() || !os.SameFile(named, held) {
		return fmt.Errorf("refusing to export: %s is not a plain file this export can take over (a link, or another run's file); remove it and run again", name)
	}
	return nil
}

func cmdImport(args []string) error {
	fs := flag.NewFlagSet("import", flag.ContinueOnError)
	db := fs.String("db", defaultDB(), "database path (must be new or empty)")
	actor := fs.String("actor", "linear-import", "actor recorded on imported issues (linear only)")
	dryRun := fs.Bool("dry-run", false, "parse and validate, report counts, write nothing (linear only)")
	unverified := fs.Bool("unverified", false, "accept a dump without an end record, whose completeness cannot be checked (trackd only)")
	names, err := parseArgs(fs, args, 2, "trackd import [--db <path>] <format> <file> (formats: trackd, linear)")
	if err != nil {
		return err
	}
	format, path := names[0], names[1]
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	// An import needs a new or empty database, so a dry run against a path
	// with none gives the same answer against a throwaway one, and writes
	// nothing at the path.
	target := *db
	if *dryRun && format == "linear" {
		if _, err := os.Stat(*db); errors.Is(err, os.ErrNotExist) {
			dir, err := os.MkdirTemp("", "trackd-dry-run-")
			if err != nil {
				return err
			}
			defer func() { _ = os.RemoveAll(dir) }()
			target = filepath.Join(dir, "trackd.db")
		}
	}
	s, err := openLocked(target)
	if err != nil {
		return err
	}
	defer s.Close()
	switch format {
	case "trackd":
		verified, err := s.ImportDump(f, *unverified)
		if errors.Is(err, store.ErrUnverifiedDump) {
			return fmt.Errorf("%s: %w; pass --unverified to import it anyway", path, err)
		}
		if err != nil {
			return err
		}
		if !verified {
			fmt.Fprintf(os.Stderr, "trackd: %s has no end record, so its completeness could not be checked\n", path)
		}
		fmt.Println("imported", path, "into", *db)
		return nil
	case "linear":
		stats, err := s.ImportLinearCSV(f, *actor, *dryRun)
		if err != nil {
			return err
		}
		verb := "imported"
		if *dryRun {
			verb = "dry run: would import"
		}
		fmt.Printf("%s %d issues, %d projects, %d labels into %s\n", verb, stats.Issues, stats.Projects, stats.Labels, *db)
		for typ, n := range stats.Relations {
			fmt.Printf("  relations (%s): %d\n", typ, n)
		}
		if len(stats.StatusesCreated) > 0 {
			fmt.Printf("  statuses created: %s\n", strings.Join(stats.StatusesCreated, ", "))
		}
		fmt.Printf("  issue keys continue from %s-%d\n", stats.Prefix, stats.Seq+1)
		for _, s := range stats.Skipped {
			fmt.Println("  skipped:", s)
		}
		fmt.Println("note: Linear CSV exports do not include comments; comments are not migrated")
		return nil
	default:
		return usagef("unknown import format %q (formats: trackd, linear)", format)
	}
}

func usage() {
	fmt.Print(`trackd, self-hosted task tracking for AI agents

Usage:
  trackd <command> [flags]

Server commands (operate on the database file directly):
  serve     run the server                             (--db, --addr, --backup-dir, --backup-every, --backup-keep, --backup-timeout)
  token     manage API tokens: add | list | revoke     (--db, --role)
  setting   view or change settings: list | get | set  (--db) [key] [value]
  backup    write a verified snapshot of the database  (--db, --to, --keep)
  restore   restore a snapshot to a new database file  (--db)
  export    dump the full database as JSONL            (--db, --out)
  import    load a dump into a new database            (--db) <format> <file>

Service commands (macOS: the launchd job that runs serve; --label or $TRACKD_SERVICE_LABEL):
  service   status | start | stop | restart | install | uninstall

Client commands (talk to a running server; --url/--token or $TRACKD_URL/$TRACKD_TOKEN):
  issue     list | show | create | update | append | comment | relate | events
  comment   list | edit  (to add a comment: trackd issue comment <key>)
  events    the global activity feed
  project   list | show | create | update
  milestone list | create | update
  label     list | add
  view      list | show | create | update | delete | restore  (saved filters; open one with issue list --view)
  statuses  list workflow statuses
  health    show server health

  version   print the version
  help      show this help

All client commands accept --json for machine-readable output, on failure too.
Exit codes: 0 ok, 1 unexpected, 2 usage or validation, 3 not found, 4 auth,
5 conflict, 6 server or network.
The database path defaults to $TRACKD_DB, then ./trackd.db.
`)
}

// cmdSetting reads and writes the operator-facing settings: the issue key
// prefix, the exclusive label groups and the base URL. Reads open the file
// read-only; a write takes the exclusive lock like every other server command
// that changes the database, so stop the server first.
func cmdSetting(args []string) error {
	if done, err := groupUsage(args, "usage: trackd setting <list|get|set> [--db <path>] [--json] [key] [value]"); done {
		return err
	}
	sub, rest := args[0], args[1:]
	fs := flag.NewFlagSet("setting "+sub, flag.ContinueOnError)
	db := fs.String("db", defaultDB(), "database path")
	jsonOut := fs.Bool("json", false, "machine-readable output")
	actor := fs.String("actor", "", "actor recorded on the audit trail (set only; default cli)")
	names, err := collectArgs(fs, rest)
	if err != nil {
		return err
	}
	if err := checkEmptyFlags(fs); err != nil {
		return err
	}
	switch sub {
	case "list":
		if len(names) != 0 {
			return usagef("usage: trackd setting list [--db <path>] [--json]")
		}
		st, err := store.OpenReadOnly(*db)
		if err != nil {
			return openError(*db, err)
		}
		defer st.Close()
		list, err := st.ListSettings()
		if err != nil {
			return err
		}
		if *jsonOut {
			return printJSON(map[string]any{"settings": list})
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "KEY\tVALUE\tDESCRIPTION")
		for _, v := range list {
			fmt.Fprintf(w, "%s\t%s\t%s\n", v.Key, v.Value, v.Description)
		}
		return w.Flush()
	case "get":
		if len(names) != 1 {
			return usagef("usage: trackd setting get [--db <path>] [--json] <key>")
		}
		key := names[0]
		st, err := store.OpenReadOnly(*db)
		if err != nil {
			return openError(*db, err)
		}
		defer st.Close()
		list, err := st.ListSettings()
		if err != nil {
			return err
		}
		for _, v := range list {
			if v.Key == key {
				if *jsonOut {
					return printJSON(v)
				}
				fmt.Println(v.Value)
				return nil
			}
		}
		return usagef("unknown setting %q (run: trackd setting list)", key)
	case "set":
		if len(names) != 2 {
			return usagef("usage: trackd setting set [--db <path>] [--actor <name>] <key> <value>")
		}
		key, value := names[0], names[1]
		if err := store.ValidateSetting(key, value); err != nil {
			return usagef("%v", err)
		}
		st, err := openExisting(*db)
		if err != nil {
			return err
		}
		defer st.Close()
		if err := st.UpdateSetting(key, value, *actor); err != nil {
			return err
		}
		if *jsonOut {
			return printJSON(map[string]string{"key": key, "value": value})
		}
		fmt.Printf("%s = %s\n", key, value)
		return nil
	default:
		return usagef("unknown setting subcommand %q", sub)
	}
}
