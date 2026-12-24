# trackd CLI

The client commands talk HTTP to a running server; the server commands operate on the database file directly. `trackd help <command>` prints a group's subcommands and `trackd <command> <sub> --help` the flags.

## Client commands

`issue list|show|get|view|create|update|append|comment|relate|events`,
`comment list|add|edit`, `events`, `project list|show|create|update`,
`milestone list|create|update`, `label list|add`,
`view list|show|create|update|delete|restore`, `statuses`, `health` (a table
of status, version, schema, backup age and integrity, or the raw report with
`--json`). Connection via `--url`/`--token` or `$TRACKD_URL`/`$TRACKD_TOKEN`, or
a token file named by `$TRACKD_TOKEN_FILE` (tried after `$TRACKD_TOKEN`).
Every command takes `--json` for machine-readable output, on failure too: the
error object goes to stdout and the human line to stderr. Every list command's
`--json` is an envelope keyed by the type (`{"projects": [...]}`,
`{"issues": [...]}`, ...), the same shape the REST API returns. The JSON is
strict: a tab or newline inside a value is written as `\t` or `\n`. Pipe it
straight into the parser, or print a captured copy with `printf '%s\n'`;
zsh's builtin `echo` turns those escapes back into raw control characters,
which a strict parser then rejects. Flags may come
before or after the positional key, so `trackd issue show --json TSK-1` works.
`trackd <command> --help` (and `-h`) prints the flags and exits 0;
`trackd issue --help` and `trackd comment --help` list each verb with its main
flags. A mistyped flag or verb is answered with the one probably meant, or with
the ones there are. Every flag is tabled under [Client flags](#client-flags).

An issue key may be given as its number alone: `trackd issue show 42` reads
`TSK-42` under the server's current `issue_prefix`. An `issue update` of several
issues is the exception and takes full keys, and on `issue update`,
`issue append` and `issue comment` a bare number has to come before the flags.

`trackd comment <key> --body <text>` adds a comment, an alias for
`trackd issue comment`, as is `trackd comment add <key>`, and
`trackd comment list <key>` lists an issue's comments with their ids.

`trackd show <key>` and `trackd get <key>` run `issue show`, and `trackd list`
runs `issue list`. `get` and `view` are aliases for `issue show`, and
`statuses list` is accepted as a synonym for `statuses`. `trackd --version`
prints what `trackd version` prints. `issue list` takes `--search` as an alias
for `-q`, and `--columns <cols>` or `--tsv` for a flat listing of only the named
columns (any of
`key,status,priority,project,assignee,labels,title,due,updated,parent`) instead
of the full table or JSON. The tables cut a long title; `--tsv` prints every
value whole, with a tab or line break inside one turned into a space.
`--priority` on `issue create` and `issue update` accepts a word
(`none|urgent|high|medium|low`) as well as `0-4`, and `--milestone` accepts a
milestone id as well as a name.

`issue show <key>` prints the issue, its relations and every comment.
`--last <n>` prints only the newest `n` comments, with a line saying how many
earlier ones were left out; under `--json` the `comments` array holds those `n`
and `comments_total` says how many there are. `--comments` is accepted and does
nothing, since comments are always shown.

`trackd health` needs a token like every client command and exits 4 without one,
although the `/healthz` route it reads does not. It makes one attempt. For a probe with no token, read
the route itself, or on macOS run `trackd service status`.

`issue list` shows one page (`--limit`, default 100, max 500) and says
`more results: --offset N (or --all)` when there is another; `--tsv` says it on
stderr so the records stay clean, and `--json` carries it as `next_offset`.
`--all` follows the pages to the end and prints every result. Without
`--order-by` it sorts oldest created first (not the usual most recently
updated), so an update mid-walk does not reorder the pages. An issue that leaves
the filter mid-walk can still shift one neighbour off the page boundary.

`issue update` takes several keys (`trackd issue update TSK-1 TSK-2 TSK-3
--status Done --add-label shipped`) and sends them as one batch request. Each
issue is updated on its own, with its own audit event; a refused one does not
stop the others. It prints a line per key (`--json`: `{"results": [...]}`) and
exits with the first refusal's code. An item refused as busy can be re-run on
its own; the others are already applied. `--append` adds its text to each issue;
`--expected-version` takes one key. With several keys every bare word must be a
full issue key, never a bare number, so an unquoted flag value (`--title Fix the
bug`, `--title Phase 2`) is a usage error and nothing is sent.

`events --key <key>` (repeatable, up to 100) reads those issues' events in
one request, oldest first; page on with `--after-id`.

## Views

A view is a saved filter with a name. Create one with any of the filter flags
`issue list` takes (`--status`, `--type`, `--project`, `--label`,
`--exclude-label`, `--assignee`, `--milestone`, `--priority`, `--created-by`,
`-q`, `--order-by`, all as on `issue list`) plus `--updated-within <window>`
(`7d`, `48h`, `2w`: a relative window, resolved each time the view is
applied), then open it by name:

```sh
trackd view create "Waiting on me" --label waiting --status Todo --status "In Progress" \
  --order-by created --description "parked on a person" \
  --quick "Answered: remove=waiting" --quick "Ship: status=Done, add=released"
trackd issue list --view "Waiting on me"                  # the view's rows
trackd issue list --view "Waiting on me" --status Done    # a flag given here overrides the view's
trackd issue list --view "Waiting on me" --label urgent   # except labels, which narrow it
trackd view list                                          # every view this token may open
trackd view show "Waiting on me"
trackd view update "Waiting on me" --exclude-label ready --clear-order-by --rename Court
trackd view delete Court                                  # archives it and frees the name
trackd view restore Court
```

At least one filter flag is required. A view is shared with every token unless
created with `--private` (`view update --shared|--private` changes it later),
and only its owner or an admin token may update or delete it. `--quick` adds a
quick action, a one-tap button on every row of the view in the web board:
`"Name: key=value, ..."` with keys `status`, `priority`, `add` and `remove`
(the label keys repeat), up to four per view. On `view update`, the filter is
read, amended by the flags given and written back whole, so one flag changes
one field; a list flag such as `--status` replaces that list, and each field
has a `--clear-*` flag (`--clear-statuses`, `--clear-types`, `--clear-labels`,
`--clear-exclude-labels`, `--clear-priorities`, `--clear-project`,
`--clear-assignee`, `--clear-milestone`, `--clear-updated-within`,
`--clear-created-by`, `--clear-q`, `--clear-order-by`). `--quick` given once or
more replaces the whole quick-action set; `--clear-quick` empties it.

`issue list` also gained `--priority` (repeatable, `0-4` or a word, matches
any) and `--created-by <actor>`, both usable with or without `--view`.

## Labels and titles

`trackd label add <name> [--color <hex>]` creates a label or recolors one that
already exists. The name is at most 100 characters, with no tab or line break.
The color must be a hex color, `#rgb` or `#rrggbb` in either case, and leaving
it out keeps whatever color the label has. An issue title and a project or
milestone name are trimmed before they are stored and must be between 1 and 500
characters. Any of these rules broken is exit 2.

## Relations

`trackd issue relate <key> <related-key> --type <blocks|relates|duplicate>`
links two issues, and `--remove` unlinks them. Removal is idempotent: it exits 0
whether or not there was a relation there, and says which, so a retry after a
dropped connection is safe. Both issue keys and the type still have to be real
ones, so a typo is still an error. `--json` prints `relations` and `removed`,
and `removed` is always there: on an add it is `false`.

## Client flags

Every client command also takes these three:

| Flag | What it does |
|---|---|
| `--url` | Server address (default `$TRACKD_URL`, then `http://127.0.0.1:8484`) |
| `--token` | API token (default `$TRACKD_TOKEN`, then the file `$TRACKD_TOKEN_FILE` names) |
| `--json` | Machine-readable output, on failure too |

`--actor <name>`, on the commands listed with it below, records the write under
that name instead of the token's: at most 100 characters, on one line. A time is
RFC3339 or `YYYY-MM-DD` (midnight UTC); a date is `YYYY-MM-DD`. `project show`,
`view show`, `label list`, `comment list`, `statuses` and `health` take no flags
of their own.

### `issue list`

| Flag | What it does |
|---|---|
| `--status` | Only this status; repeat to match any |
| `--type` | Only this status type (`triage`, `backlog`, `unstarted`, `started`, `completed`, `canceled`); repeat to match any |
| `--label` | Only issues carrying this label; repeat to require all |
| `--exclude-label` | Leave out issues carrying this label (repeatable) |
| `--priority` | Only this priority, `0-4` or a word; repeat to match any |
| `--project` | Only this project slug |
| `--parent` | Only children of this issue key |
| `--assignee` | Only this assignee |
| `--milestone` | Only this milestone, by name |
| `--created-by` | Only issues this actor created |
| `-q`, `--search` | Text to find in the key, title, description or comments |
| `--updated-since` | Only issues updated at or after this time |
| `--completed-since` | Only issues completed at or after this time |
| `--archived` | Include archived issues |
| `--archived-only` | Only archived issues |
| `--view` | Start from a saved view's filter ([Views](#views)) |
| `--order-by` | `updated` (newest first, the default), `created` (oldest first, the default with `--all`) or `priority` (urgent first, none last) |
| `--limit` | Issues per page (default 100, or 500 with `--all`; max 500) |
| `--offset` | Skip this many |
| `--all` | Follow the pages to the end |
| `--columns` | A flat table of only these columns; not with `--json` |
| `--tsv` | Tab-separated records with no header; not with `--json` |

### `issue create` and `issue update`

| Flag | On | What it does |
|---|---|---|
| `--title` | both | The title; required on create |
| `--description` | both | The description, `-` for stdin. On update it replaces the text, and is refused when one is already written unless `--replace-description` is given |
| `--replace-description` | update | Allow that overwrite (admin token only) |
| `--append` | update | Add text to the end of the description, `-` for stdin |
| `--status` | both | The status (default Triage) |
| `--priority` | both | `0-4` or `none`, `urgent`, `high`, `medium`, `low` |
| `--project` | both | Project slug |
| `--parent` | both | Parent issue key |
| `--assignee` | both | A person or an agent; at most 100 characters, on one line |
| `--milestone` | both | Milestone name or id within the issue's project |
| `--due` | both | Due date |
| `--label` | create | Label to apply (repeatable) |
| `--labels` | update | Comma-separated labels that replace the whole set |
| `--add-label`, `--remove-label` | update | Add or remove one label, keeping the others (repeatable) |
| `--clear-description` | update | Empty the description (admin token only) |
| `--clear-labels`, `--clear-project`, `--clear-parent`, `--clear-assignee`, `--clear-milestone`, `--clear-due` | update | Empty that field |
| `--archive`, `--unarchive` | update | Archive the issue, or bring it back |
| `--expected-version` | update | Refuse the update (exit 5) unless the issue is still at this version |
| `--idempotency-key` | create | Your own retry key ([Exit codes and retries](#exit-codes-and-retries)) |
| `--actor` | both | The name to record |

### The other `issue` commands

| Command | Flag | What it does |
|---|---|---|
| `show` | `--last` | Print only the newest N comments |
| `show` | `--comments` | Accepted, does nothing |
| `append` | `--text`, `--body` | The text to add, `-` for stdin |
| `append` | `--text-file`, `--body-file` | Read the text from this file |
| `append` | `--idempotency-key` | Your own retry key |
| `append` | `--actor` | The name to record |
| `comment` | `--body`, `--text` | The comment, `-` for stdin |
| `comment` | `--body-file` | Read the comment from this file |
| `comment` | `--parent` | Reply to this comment id |
| `comment` | `--idempotency-key` | Your own retry key |
| `comment` | `--actor` | The name to record, as the comment's author too |
| `relate` | `--type` | `blocks`, `relates` (the default) or `duplicate` |
| `relate` | `--remove` | Remove the relation instead of adding it |
| `relate` | `--actor` | The name to record |
| `events` | `--limit` | How many events, newest first (default 100, max 1000) |

### `comment`

`comment add <key>` and `comment <key>` take the flags of `issue comment`. These
are `comment edit <id>`'s:

| Flag | What it does |
|---|---|
| `--body`, `--text` | The replacement text, `-` for stdin |
| `--body-file` | Read the replacement from this file |
| `--idempotency-key` | Your own retry key |
| `--actor` | The name to record on the audit trail |

### `events`

| Flag | What it does |
|---|---|
| `--key` | Only this issue's events (repeatable, up to 100) |
| `--entity` | Only `issue`, `project`, `milestone`, `label`, `token`, `setting` or `view` events |
| `--since` | Only events at or after this time |
| `--after-id` | Only events after this id, the cursor from a previous run |
| `--limit` | How many events, oldest first (default 100, max 1000) |

### `project`

| Flag | On | What it does |
|---|---|---|
| `--archived` | list | Include archived projects |
| `--name` | create, update | The name; required on create |
| `--slug` | create | The slug (default: made from the name); it cannot be changed later |
| `--description` | create, update | The description, `-` for stdin. On update it replaces the text, whatever the token's role |
| `--status` | create, update | `backlog` (the default), `planned`, `started`, `paused`, `completed` or `canceled` |
| `--start`, `--target` | create, update | Start date and target date |
| `--label` | create | Label to apply (repeatable) |
| `--labels` | update | Comma-separated labels that replace the whole set |
| `--add-label`, `--remove-label` | update | Add or remove one label, keeping the others (repeatable) |
| `--clear-description`, `--clear-labels`, `--clear-start`, `--clear-target` | update | Empty that field |
| `--archive`, `--unarchive` | update | Archive the project, or bring it back |
| `--actor` | create, update | The name to record |

### `milestone`

| Flag | On | What it does |
|---|---|---|
| `--project` | list, create | The project slug: a filter on list, required on create |
| `--archived` | list | Include archived milestones |
| `--name` | create, update | The name; required on create |
| `--description` | create, update | The description, `-` for stdin. On update it replaces the text, whatever the token's role |
| `--target` | create, update | Target date |
| `--clear-description`, `--clear-target` | update | Empty that field |
| `--archive`, `--unarchive` | update | Archive the milestone, or bring it back |
| `--actor` | create, update | The name to record |

### `label`

| Flag | On | What it does |
|---|---|---|
| `--color` | add | Hex color, `#rgb` or `#rrggbb` |

### `view`

| Flag | On | What it does |
|---|---|---|
| `--archived` | list | Include archived views |
| `--status`, `--type`, `--label`, `--exclude-label`, `--priority`, `--project`, `--assignee`, `--milestone`, `--created-by`, `-q`, `--search`, `--order-by` | create, update | The filter, each as on `issue list` |
| `--updated-within` | create, update | Only issues updated within this window, such as `48h`, `7d` or `2w` |
| `--description` | create, update | What the view is for, `-` for stdin |
| `--quick` | create, update | A quick action (repeatable, up to 4); on update the ones given replace the set |
| `--private` | create, update | Show the view to its owner and admin tokens only |
| `--shared` | update | Show it to every token |
| `--rename` | update | The new name |
| `--clear-statuses`, `--clear-types`, `--clear-labels`, `--clear-exclude-labels`, `--clear-priorities`, `--clear-project`, `--clear-assignee`, `--clear-milestone`, `--clear-updated-within`, `--clear-created-by`, `--clear-q`, `--clear-order-by` | update | Drop that part of the filter |
| `--clear-description`, `--clear-quick` | update | Empty the description, or remove every quick action |
| `--actor` | create, update, delete, restore | The name to record; on create, the view's owner |

## Empty values

These rules protect a field from an empty shell variable:

- A bare empty string to a value flag is a usage error. Clearing is explicit:
  `--clear-description`, `--clear-labels`, `--clear-project`, `--clear-parent`,
  `--clear-assignee`, `--clear-milestone`, `--clear-due`. `--labels` with no
  label in it, such as the `","` that two unset variables leave, is refused the
  same way.
- `--description -` (on issues, projects, milestones and views), `--append -`,
  `--body -` and `--text -` read stdin, and fail when stdin is
  empty rather than writing nothing over something. Stdin is kept byte for
  byte, trailing newline included.
- `--text` and `--body` are interchangeable on the body-bearing commands:
  `issue append`, `issue comment` and `comment edit` all accept either name.
  Passing both at once is a usage error.
- `--body-file <path>` on the same three commands reads the text from a file
  (`issue append` also calls it `--text-file`). An empty file fails as empty
  stdin does, and a file together with `--body` or `--text` is a usage error.

## Exit codes and retries

Exit codes: 0 ok, 1 unexpected, 2 usage or validation (400, 422), 3 not found
(404), 4 auth (401, 403), 5 conflict (409), 6 server or network (5xx, or the
server could not be reached). The server's error codes and the exit code each
one maps to are tabled in [API.md](API.md). The CLI adds four codes of its own,
for failures that happen instead of a server's answer rather than in it:

| Code | Exit | When |
|---|---|---|
| `usage` | 2 | A mistyped flag, an unknown command or subcommand, a missing or extra positional, an empty string where a value was wanted |
| `unauthorized` | 4 | No token is set at all, caught locally before any request rather than after a wasted round trip |
| `unreachable` | 6 | The server could not be reached, or its reply was cut off part-way, on every attempt |
| `degraded` | 6 | `trackd health` against a server reporting degraded health. The report is printed first; the exit code is what a monitor reads |

The client retries a busy server, a refused connection and a reply that is lost
or cut off part-way up to three times, after 250ms, 1s and 3s, and times out a
request after 10 seconds. It repeats only what is safe to repeat:

- Every `issue create`, `issue comment`, `issue append`, `issue update` and
  `comment edit` is sent with an idempotency key, the same on every attempt, so
  when the first attempt went through and only its reply was lost, the retry
  comes back as that success: no duplicate, no version conflict against its own
  write, and no old value put back over a change somebody else made in between
  (unless the first attempt had found nothing to change, since a no-change
  update does not use up its key).
- A project, milestone or view update is retried without a key: it sets the
  fields it names to the values it names.
- Creating a project, milestone or view, `label add` and `issue relate` are sent
  once.

The key is yours when you pass `--idempotency-key` (on `issue create`,
`issue comment`, `issue append` and `comment edit`) and otherwise one the CLI
generates, a separate one for each issue of an `issue update`. A generated key
lasts for the one command: running the command again is a new write.

Give every write its own `--idempotency-key`, because a key names one write.
`issue create` and `issue comment` under a key you have already used say that
nothing was created or added and exit 0, and their `--json` always carries a
top-level `created`, `true` or `false`. A second, different append or comment
edit under a used key is taken for a repeat and skipped too, but the command
cannot tell, and reports it like the first. A key another writer has used is
refused (exit 5).

`issue update --append` travels in the same request as the rest of the update,
so they land together or not at all. `--expected-version` covers the append like
any other field: if somebody has changed the issue since you read it, the
command exits 5 and no text is added. With several keys the text is added to
each issue. `--append` and `--description` cannot be combined. The server has to
be 0.10.0 or newer; an older one refuses `--append` (exit 2) and writes nothing.

## Server commands

Server maintenance commands (`serve`, `token`, `setting`, `backup`, `restore`,
`export`, `import`) operate on the database file directly. They take `--db`, or
`$TRACKD_DB`, and fall back to `./trackd.db`. Flags go before or after the names,
as on the client commands. A word the command does not take and a flag given an
empty value are both usage errors, so `--db "$DB"` with `DB` unset stops with
exit 2 instead of working on the wrong file. The value of a setting is not a
flag and may be empty: `trackd setting set agent_label ""` turns it off.

| Command | Flag | What it does |
|---|---|---|
| all of them | `--db` | Database path; on `restore`, the new file to write |
| `serve` | `--addr` | Listen address (default `:8484`) |
| `serve` | `--backup-dir` | Snapshot folder; turns the backup scheduler on |
| `serve` | `--backup-every` | Time between snapshots (default `24h`) |
| `serve` | `--backup-keep` | Snapshots to keep (default 14; 0 never prunes) |
| `serve` | `--backup-timeout` | Give up on a snapshot that takes longer (default `10m`) |
| `token add` | `--role` | `agent` (the default), `admin` or `read-only` |
| `setting list`, `get`, `set` | `--json` | Machine-readable output |
| `setting set` | `--actor` | The name to record on the audit trail (default `cli`) |
| `backup` | `--to` | Snapshot folder (default `backups`) |
| `backup` | `--keep` | Prune all but the newest N snapshots (default 0, never prune) |
| `export` | `--out` | Write to this new file instead of stdout |
| `import linear` | `--actor` | The name to record on imported issues (default `linear-import`) |
| `import linear` | `--dry-run` | Check the file and report the counts, write nothing |
| `import trackd` | `--unverified` | Accept a dump with no end record |

They use the same exit codes as the client commands:

| Exit | When |
|---|---|
| 2 | A usage mistake (an extra word and an empty flag value included), an invalid setting value, or a dump with no end record imported without `--unverified` |
| 3 | `token add`, `token revoke` or `setting set` against a path with no database (`no database at <path>`); they never create one |
| 5 | Another trackd holds the database (`another trackd is running on <path>`), the export or restore target already exists, another export to the same path is still running, or a `label_groups` clash |
| 1 | Anything else, such as a file that cannot be read or a database that fails its integrity check |

`serve` and `import` create the database when it is missing.

`trackd token add <name> [--role agent|admin|read-only]` mints a token and
prints it once; `agent` is the default. What each role may do is tabled in
[API.md](API.md#roles): a `read-only` token reads everything and every write
it tries exits 4.

### Export and import

```sh
trackd export > dump.jsonl                  # or --out dump.jsonl
trackd import --db new.db trackd dump.jsonl
trackd import --db new.db --unverified trackd old-dump.jsonl
```

A dump is JSONL: a header line (`{"record":"trackd","version":3,"schema":N}`),
one line per row, and a last line, the end record, holding the count of each
record type and the sha256 of every byte before it
(`{"record":"end","counts":{...},"sha256":"..."}`). `--out` writes to
`<file>.partial` beside the target and gives it its name only once the dump is
complete and synced; an existing file is never overwritten, and a failed export
leaves no file behind. A `.partial` left by an export that was killed is taken
over by the next export to the same path; one that another export is still
writing is refused, and so is anything at that name that is not a plain file,
such as a link. On Windows, and on a filesystem without advisory locks, a
leftover `.partial` cannot be told from a running export, so it is refused too:
remove it by hand. The export file is readable by its owner only.

`import --dry-run` (Linear only) parses and validates and writes nothing:
against a path with no database it runs against a throwaway one in the temp
folder, which it removes.

`import trackd` loads a dump into a new or empty database and checks it against
its end record before anything is kept: a dump cut short, with a line missing
or changed, or with anything after the end record is refused, and the database
is left as it was. A dump written by trackd before 0.7.0 has no end record and
is refused unless `--unverified` is passed; it then imports with a line on
stderr saying its completeness could not be checked. A dump whose label
memberships break its own `label_groups` is refused with exit 5.

## Service (macOS)

`trackd service <status|start|stop|restart|install|uninstall>` manages the
launchd job that runs `serve`, in the logged-in user's domain (`gui/<uid>`).
The job label comes from `--label`, then `$TRACKD_SERVICE_LABEL`; with neither
the command exits 2. On any other platform it exits 1 and points at systemd.

| Subcommand | Does | Flags |
|---|---|---|
| `status` | one line: launchd state, pid and runs, then a `/healthz` probe (no token, one attempt). Exits 0 when the job is running and the server answers ok, 6 otherwise. An answer that is not a trackd health report counts as not healthy. `--json` prints `label`, `plist`, `plist_exists`, `loaded` and `url` always; `state`, `pid`, `runs` and `last_exit_reason` when launchd gives them; `launchd_error` when launchd could not be read; and either `health` (the server's report) or `health_error` (why there is none) | `--url` (default `$TRACKD_URL`, then `http://127.0.0.1:8484`), `--json` |
| `start` | loads the plist when the job is not loaded, kicks it when it is loaded but idle, does nothing when it is running | |
| `stop` | unloads the job (`launchctl bootout`); the plist stays | |
| `restart` | `launchctl kickstart -k`; a job that is not loaded is started instead | |
| `install` | writes `~/Library/LaunchAgents/<label>.plist` and loads it; refuses when that file exists, or when the database's or the log's folder does not (exit 2) | `--db`, `--addr`, `--backup-dir`, `--log`, `--bin`, `--dry-run` |
| `uninstall` | unloads the job and removes the plist; the database and log are untouched | |

## Settings

```sh
trackd setting list                         # every setting with its value and meaning
trackd setting get issue_prefix
trackd setting set issue_prefix ACME        # new keys become ACME-1, ACME-2, ...
trackd setting set label_groups '[["ready","blocked"]]'
trackd setting set base_url https://trackd.example.com
trackd setting set agent_label source:agent  # auto-tag issues created by non-admin tokens; empty disables
trackd setting set workspace_name "Acme Tasks"  # name shown in the web board header; empty shows just the wordmark
trackd setting set actor_from_token true    # only admin tokens may pass --actor for someone else; false (the default) allows any
```

Setting `label_groups` is refused with exit 5 when an issue or project already
holds more than one label of a group (archived ones included); the error lists
them, so their labels can be fixed first.

With `actor_from_token` on, a client command run with an `agent` token and an `--actor` other than the token's own name fails with exit 4 and changes nothing; drop `--actor` (or pass the token's own name) and the write is attributed to the token.

Every `set` records a `setting.updated` event with the old and new value (`trackd events --entity setting`). `set` writes to the database file, so it refuses while a server is running on it. `list` and `get` open the file read-only and are safe at any time.
