# Changelog

All notable changes to this project are documented here.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this
project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.10.0] - 2026-12-24

Fixes for the places where trackd reported a success it had not had, an index
for the lookup every read and write starts with, and a command line that takes
what agents type. Upgrading changes the database once: the first start migrates
it to schema 8 (three indexes) after the usual automatic snapshot, and an older
binary then refuses the file, so going back means restoring that snapshot.
Upgrade the server before or together with the CLI: this CLI sends
`append_description` with `issue update --append`, a field a 0.9.0 server
refuses as unknown (400), and an `idempotency_key` with every issue create,
comment, comment edit, append and update, which 0.9.0 accepts. Requests that 0.9.0 accepted and this
version refuses: an idempotency key on a create or a comment that another
writer has already used (409 `conflict`); a label name, an assignee or a named
`actor` over 100 characters or holding a control character; a project or
milestone description over 256 KiB; anything after the first JSON document in a
request body; an empty database path; and, on the server commands, an extra
word or a flag given an empty value.

### Added

- An issue can be named by its number alone: `42` finds `TSK-42` under the
  configured `issue_prefix`, wherever a key is taken, in the CLI, over REST
  and over MCP. An unknown number is the usual not-found, naming the full key.
  Two guards keep an unquoted flag value that ends in a number
  (`--title Phase 2`) from being read as an issue: an `issue update` of several
  issues takes full keys, and on `issue update`, `issue append` and
  `issue comment` a bare number has to come before the flags.
- `PATCH /api/v1/issues/{key}` and each item of a batch take
  `append_description`: text added to the end of the description in the same
  write as the other fields, under the same `expected_version` and
  `idempotency_key`. Sent with `description` it is refused (400 `validation`).
  `issue update --append` sends it, so the append and the other flags land
  together or not at all, and `--append` now works with several keys.
- `issue create --json` and `issue comment --json` carry `"created"`: `false`
  when the idempotency key had already been used and nothing was written.
- `--description -` reads standard input on `milestone create`,
  `milestone update`, `view create` and `view update`. It used to store a dash.
- `trackd show KEY`, `trackd get KEY` and `trackd list` run the `issue` command
  of that name, `trackd comment add KEY` adds a comment, and `trackd --version`
  prints the version.
- `--body-file PATH` on `issue comment` and `comment edit`, and
  `--text-file PATH` (or `--body-file`) on `issue append`, read the text from a
  file. An empty file is refused, like empty standard input.
- `issue show KEY --last N` prints only the newest N comments and says how many
  earlier ones were left out; `--json` adds `comments_total`.
- `issue list --columns` also accepts `due`, `updated` and `parent`. The
  columns printed when none are named are unchanged.

### Changed

- The first start migrates the database to schema 8: indexes for finding an
  issue by key, for an issue's relations and for its children. Finding an issue
  by key read the whole issue table before, on every read, comment, append and
  update.
- An idempotency key on an issue create or a comment belongs to the writer who
  used it. The same key from another writer is a 409 `conflict`; before, that
  writer got the first one's issue or comment back and their own text was
  dropped.
- The CLI sends an idempotency key with every issue create, comment, comment
  edit, append and update, generating one when none is given, so each of them
  is retried after a lost reply without being made twice.
- A label name, an assignee, a named `actor` and the `agent_label` setting are
  at most 100 characters and hold no line break, tab or other control
  character (400 `validation`). A token's own name is not checked, and imports
  are exempt. An `agent_label` already stored over the limit makes every create
  by a non-admin token fail until it is shortened.
- Project and milestone descriptions are capped at 256 KiB, like issue
  descriptions.
- A request body with anything after its first JSON document is refused (400
  `validation`). The rest used to be ignored without a word.
- Server commands (`serve`, `token`, `setting`, `backup`, `restore`, `export`,
  `import`) refuse an extra word and an empty flag value with exit 2.
  `backup --db t.db other-disk` used to ignore the last word, and
  `import --db ""` reported success on a database that was thrown away.
- `issue list --tsv` prints whole titles, and a tab or line break inside a
  value becomes one space.
- The MCP library is upgraded to v1.9.1.
- The README says plainly that the one-writer lock does nothing on Windows: a
  second server or a writing command is not refused there, so run a single
  trackd process.
- An unknown flag is answered with the command's name and the flag that was
  meant, or the flags it has. An unknown `issue` verb such as `state` or
  `search` gives the command to use, and a label that does not exist points at
  `trackd label list`. Exit codes are unchanged.
- `trackd issue --help` and `trackd comment --help` print one line per verb
  with its main flags.
- `issue show` accepts `--comments`, which changes nothing: the comments are
  always printed.

### Fixed

- `trackd restore` refuses a file that still has a write-ahead log beside it.
  It copied only the main file, so the newest changes were left out while it
  reported success.
- `issue update --append` with `--expected-version` added the text without
  checking the version.
- `issue comment` and `issue create` under a key that was already used say
  that nothing was written, instead of "added" or "created".
- An issue update retried after a lost reply no longer puts its value back
  over a change another writer made in between, unless the first attempt had
  found nothing to change.
- A reply cut off part-way is retried, and exits 6 when every attempt fails.
  It was reported as an unexpected error, exit 1, although the write may have
  been saved.
- An empty database path is refused. SQLite took it as a temporary database,
  so writes succeeded and were gone afterwards.
- A database fault while checking a token is no longer answered "invalid
  token". The API answers 503 `busy` or 500 `internal` and logs the cause, and
  the board shows an error page and not the sign-in form.
- Server commands take their flags before or after the names, so the
  documented `trackd token add <name> --role read-only` works as written.
- `--labels ","` on `issue update` and `project update` is a usage error. It
  removed every label.
- The MCP endpoint works behind a reverse proxy on the same machine. It used
  to refuse any request carrying the public host name with a 403.
- An upgrade that fails at its first step no longer leaves a full copy of the
  database at every start.
- An issue can no longer be related to itself by writing its key in another
  case.
- Issues with the same priority and creation time keep one order between
  pages, and the `issue list --all` help no longer says that nothing can be
  skipped.
- `trackd service status` no longer takes any JSON answer at `/healthz` for a
  healthy trackd. An answer without trackd's own status, version and schema is
  reported as "answered N without a health report" and exits 6; before, another
  service on the port answering `{"ok":true}` passed. The fields of its
  `--json` output are now listed in docs/CLI.md.

### Security

- `/healthz` no longer shows the text of a failed backup, which could name a
  folder. It says to see the server log.
- An internal error in an MCP tool is logged and answered
  `[internal] internal error`. It used to show the database's own message to
  the caller and log nothing.
- An action missing from the role table is refused to every role. No route was
  open; this closes a trap for later changes.
- Release binaries are built with Go 1.27.5.

## [0.9.0] - 2026-12-13

Retry safety for appends, comment edits and guarded updates, and a read-only
role. Upgrading changes the database once: the first start migrates it to schema 7 (one new column on the audit
events, and the tokens table rebuilt to allow a third role) after the usual
automatic snapshot, and an older binary then refuses the file, so going back
means restoring that snapshot. Upgrade the server before or together with the
CLI: an older server refuses the `idempotency_key` field this CLI sends with
`issue update --expected-version`, `issue append --idempotency-key` and
`comment edit --idempotency-key` as unknown (400). One request that 0.8.0
accepted is now refused: MCP `save_issue` with both `append_description` and
`description`.

### Added

- A `read-only` token role (`trackd token add <name> --role read-only`) for a
  dashboard, a monitor or a shared screen. It reads everything and changes
  nothing: every `POST` and `PATCH` under `/api/v1` is a 403 `forbidden` (CLI
  exit 4), the MCP endpoint offers it the eight read tools only, and the web
  board shows it every page with no form and refuses every form post.
- The role rules are one table, in `internal/server/roles.go`, written out in
  the README and in docs/API.md. Every REST route, web page and MCP tool names
  the action it performs where it is registered and is checked before its
  handler runs. What an `agent` and an `admin` token may do is unchanged.
- An idempotency key on a description append, a comment edit and an issue
  update, over REST (`idempotency_key` on `POST /issues/{key}/description`,
  `PATCH /issues/{key}`, each batch item, and `PATCH /comments/{id}`), in the
  CLI (`issue append --idempotency-key`, `comment edit --idempotency-key`) and
  over MCP (`save_issue` with mode `update`). A repeat carrying the key writes
  nothing and returns the issue or comment as it stands. The key is kept on
  the audit event, so it survives an export and import. A repeat counts only
  from the same writer: a key already used on another write, or by another
  writer, is a 409 `conflict`, never a silent skip.

### Fixed

- MCP `save_issue` with `append_description` and other fields is one
  transaction. Before, the append was committed first, so a refused field
  left the appended text behind, and `expected_version` was dropped whenever
  an append was sent with it. `append_description` together with
  `description` is now refused as a validation error.
- An update with `expected_version` that succeeded but whose reply was lost no
  longer comes back from the client's retry as a version conflict with its own
  write: the client sends such an update with a generated idempotency key and
  the server recognises the repeat.

## [0.8.0] - 2026-11-22

A security and data-safety release. Four changes can refuse a request that
0.7.0 accepted: editing another token's comment, a comment or description over
256 KiB, a comment idempotency key reused on another issue, and a milestone
name that differs from an existing one only in case. The server commands'
refusals also change exit code.

### Security

- A comment can be edited only by the token that wrote it or by an admin
  token; any other token gets 403 `forbidden`. Before, any token could rewrite
  any comment, and the comment kept its original author's name.
- Every request body is capped at 1 MiB, the MCP endpoint and the web forms
  included; before, only the REST API had the cap. A whole request, body
  included, must also arrive within 30 seconds.
- A comment body and an issue description are capped at 256 KiB, on create,
  edit, append and replace. A longer one is refused as a validation error
  (400, exit 2) naming both sizes. Imports are exempt.
- Every web form post, the sign-in included, is refused when it comes from
  another site (checked with `Sec-Fetch-Site`, then `Origin`); the sign-in had
  no check before. A proxy that forwards its public host keeps working, and
  with `base_url` set, that URL's origin is trusted.
- The request log writes the path as it was sent, escaped, so an encoded line
  break in a URL can no longer start a forged log line.
- A form's return path refuses every control character, which closes a
  redirect to another host through a tab.
- The launchd plist written by `service install` sets `Umask` 077, so the
  service's database, snapshots, dumps and log are readable by their owner
  only. Exports and restored databases are created 0600.

### Changed

- Commits and WAL checkpoints on macOS now ask the drive for a full flush
  (`fullfsync` and `checkpoint_fullfsync`), so a power cut cannot lose a write
  already confirmed. Writes cost a few milliseconds more.
- A comment idempotency key already used on another issue is refused with a
  conflict (409, exit 5) instead of returning that issue's comment as if the
  new one had been posted. A replay on the same issue still returns the stored
  comment, whatever its body: a key names the thing, not the request text.
- Creating or recoloring a label records a `label.created` or `label.updated`
  event (`trackd events --entity label`), including the label the server adds
  itself for `agent_label`; `POST /api/v1/labels` takes an optional `actor`.
  Before, label writes left no audit event.
- Milestone names are unique within a project without regard to case, among
  unarchived milestones (create, rename, unarchive).
- `token add`, `token revoke` and `setting set` refuse a path with no database
  (`no database at <path>`, exit 3) instead of creating an empty one.
- The server commands' expected refusals exit with the documented codes:
  another trackd holding the database, an existing export or restore target,
  or another export still running exit 5; a dump with no end record exits 2.
- The MCP `save_issue` `status` field points at `list_statuses` instead of
  listing a fixed set of names.

### Fixed

- `restore` takes the database lock whether or not the file exists, so it is
  refused while a server runs even after the database was moved aside. It
  copies through `<db>.restoring` and publishes only once synced and verified.
  The refusal now says to stop the server first.
- `trackd export --out` after an export that was killed no longer fails with
  "file exists" on the `<file>.partial` it left behind: the next export to the
  same path takes that file over. An advisory lock on the temp file tells a
  leftover from an export still writing to it, every write goes through the
  locked file, and a link or another file at that name is refused, never
  followed. On Windows and on filesystems without advisory locks, a leftover
  `.partial` cannot be told from a running export, so it is refused and has to
  be removed by hand, as in 0.7.0.
- Pruning (`trackd backup --keep`, `serve --backup-keep`) removes the hidden
  `.trackd-<stamp>.db.partial` a snapshot killed mid-write leaves in the backup
  directory, once it has gone an hour unwritten. Before, nothing removed it, and
  each one was the size of the database.
- `import --dry-run` against a path with no database no longer creates and
  migrates one.
- A snapshot dated more than five minutes in the future no longer counts as a
  fresh backup (which skipped every startup backup), and pruning removes it
  first.
- Two backups in the same second no longer delete each other's temp file.
- A board action that combines a reply with a change no longer saves the reply
  when the change is refused for a stale version, so submitting again after a
  reload cannot post the reply twice.
- The issue, project and milestone event feeds clamp `limit` to 1000, as the
  global feed does.
- `trackd comment <key>` accepts every key an issue prefix can make, including
  lower case and digits in the prefix.
- Issues imported from Linear store millisecond timestamps, so they sort and
  filter correctly against native ones.
- The README and CONCEPTS list the real dependency count, the eight default
  statuses and the one release recipe; the unused goreleaser config is removed.

## [0.7.0] - 2026-11-02

### Changed

- The dump format is version 3: `trackd export` ends the dump with an end
  record holding the count of each record type and the sha256 of every byte
  before it, and `trackd import trackd` checks a dump against it before
  anything is kept. A dump cut short on a line boundary, with a line missing or
  changed, or with anything after the end record is refused and the database is
  left as it was; before, a dump cut short (even to its header line alone)
  imported as complete. A dump written before this release has no end record
  and is refused unless `--unverified` is passed, which imports it with a
  stderr line saying its completeness could not be checked. An older trackd
  refuses a version 3 dump.
- `trackd export --out` writes to `<file>.partial` and gives the dump its name
  only once it is complete and synced, so a failed export leaves no file behind
  instead of a partial one under the final name.
- MCP `save_issue` is annotated as not idempotent (`idempotentHint: false`):
  an unkeyed create and an `append_description` add again when called twice,
  so a client must not retry it as if it were safe to repeat.

### Fixed

- `trackd setting set label_groups` over issues or projects that already hold
  more than one label of a group (archived ones included) is refused with exit
  5, listing them; before, the setting was stored and the clash kept. An import
  whose label memberships break its own `label_groups` is refused the same way.
  Ordinary label writes on an issue that already clashes are unchanged.
- A backup is written under a temporary name and takes its snapshot name only
  once it passes its integrity check, so a backup killed mid-write no longer
  leaves a file that looks like a snapshot. At startup, a recent snapshot skips
  the startup backup and dates the last backup in `/healthz` only when it
  passes its integrity check; a corrupt one is logged and left in place, and
  the newest good snapshot, or a fresh backup, is used instead.
- Setting an issue's project to the one it already has (in any case) no longer
  clears its milestone, bumps its version or records an event.
- `updated_since` and `completed_since` compare as instants on every interface:
  a cutoff written with an offset or fractional seconds now matches what REST
  already returned, and a value that is not a timestamp is a `validation`
  error over MCP (and from the store) instead of an empty list.
- A private saved view's events no longer appear in the shared activity feed
  (`GET /api/v1/events` and MCP `list_activity`) for anyone but its owner and
  admin tokens. Visibility follows the view as it stands now, for its whole
  history: a view made private hides its earlier events, and a private view
  later shared shows them to everyone. Paging is unaffected.
- A quick-action button on a view page whose action was changed after the page
  loaded is refused with "reload the view" instead of applying the new
  definition, and a refused action leaves the issue untouched, including any
  reply typed with it.

## [0.6.0] - 2026-10-12

### Added

- `trackd service <status|start|stop|restart|install|uninstall>` manages the
  launchd job that runs `serve` on macOS. The job label comes from `--label` or
  `$TRACKD_SERVICE_LABEL`, never a built-in default. `status` puts launchd's
  state next to a `/healthz` probe and exits 0 only when both are fine, 6
  otherwise; `install` writes and loads the plist (with `--dry-run` to print it
  first), never overwrites an existing one and refuses when the database's or
  the log's folder is missing; `stop` unloads the job, since launchd respawns a
  killed one. The commands only wrap `launchctl` in the user's own session.

### Fixed

- `trackd health --json` on a degraded server printed the report and then an
  error object, so stdout was not one JSON document; it now prints the report
  alone and still exits 6.

## [0.5.0] - 2026-10-03

### Added

- `actor_from_token` setting (`trackd setting set actor_from_token true`), off
  by default. When on, only an `admin` token may name an `actor` other than
  itself on a write; an `agent` token that names someone else is refused with
  a 403 `forbidden` (CLI exit 4) and nothing is written. It covers every REST
  write that takes `actor` (issue create, update, batch update and append;
  comment add and edit; relations; project, milestone and view create and
  update) and the matching MCP tools (`save_issue`, `add_comment`,
  `save_relation`, `save_project`, `save_milestone`, `save_view`). Naming the
  token's own name, or leaving `actor` out, still works. Off, behaviour is
  unchanged.

## [0.4.0] - 2026-09-30

### Added

- Batch issue update: `PATCH /api/v1/issues` takes `{"updates": [{"key": ...,
  <the fields of a single PATCH>}, ...]}`, up to 100 items, and answers 200
  with `{"results": [...]}`, one per item in request order: `ok` with the
  updated `issue`, or the `error`, `code` and HTTP `status` that item would
  have got on its own. Each item goes through the single update's own path, in
  its own transaction with its own audit event, and the same rules apply
  (append-only descriptions, admin-only `replace_description`,
  `expected_version`). A refused item does not stop or undo the others.
  `trackd issue update KEY [KEY...]` sends one batch for several keys, prints a
  line per key and exits with the first refusal's code.
- `trackd issue list --all` follows `next_offset` to the last page, so a query
  matching more than one page comes back whole. Without `--order-by` it walks
  oldest created first, so an issue updated mid-walk is neither skipped nor
  repeated.
- `GET /api/v1/events?key=KEY` (repeatable, up to 100), `trackd events --key`
  and `keys` on the MCP `list_activity` tool narrow the feed to those issues,
  so several issues' histories come back in one request with the usual
  `after_id` cursor. An unknown key is a 422 `invalid_ref`.
- The MCP `list_issues` result carries `next_offset` like the REST envelope.
- The web board says "showing 500 of N issues" when a filter matches more than
  the 500 it shows.
- The server checkpoints the write-ahead log (`PRAGMA wal_checkpoint(TRUNCATE)`)
  after each scheduled backup and on a clean shutdown, so the `-wal` file no
  longer sits at its high-water size for good.

### Changed

- `--description -`, `--body -`, `--text -` and `--append -` keep stdin byte
  for byte, trailing newline included, so a body read back compares equal to
  the one written. Bodies piped in now keep their final newline; a script that
  relied on it being trimmed should strip it itself. Empty or whitespace-only
  stdin is still refused.
- Extra bare words after `trackd issue update KEY` are now read as more keys
  (a batch) rather than refused. A bare word that is not shaped like an issue
  key is still a usage error, before anything is sent, so an unquoted
  `--title Fix the bug` changes nothing; quote a flag value that has spaces.

### Fixed

- `trackd issue list --tsv` says `more results` on stderr when the page was
  full, instead of stopping at the limit without a word.

## [0.3.2] - 2026-09-25

### Fixed

- The exclusive lock is taken before the database file is opened, not after
  its integrity check and migrations have run. A `token add`, `setting set`,
  `import` or `restore` aimed at a database a server is serving now refuses
  before touching the file; until now it migrated the live file first and
  refused afterwards. `store.Options.Exclusive` replaces the separate
  `LockExclusive` step, and `Close` releases the lock.
- A patch that changes nothing (a label the issue already has, its current
  priority or status, an archive of an archived issue) is a no-op: the version
  does not move and no event is recorded, so a repeated or redundant write can
  no longer make another writer's `expected_version` fail.
- Issue keys are matched case-insensitively (`trackd issue show tsk-12`), like
  every other lookup already was.
- `label` and `exclude_label` given with a view are added to the view's own
  labels instead of replacing them, so an explicit label narrows the view as
  the docs said it did.
- Quick action buttons on a view row post the action's name rather than its
  position, so a view edited between the page render and the tap applies the
  action the person read, or refuses, never a neighbour.
- A request that died (context canceled or timed out), a transaction the
  driver gave up on, or a value the JSON encoder could not write is reported
  as a 500 `internal`, not a 400 `validation`, so an agent knows to retry
  rather than blame its input.

## [0.3.1] - 2026-09-21

### Added

- Saved views: a named issue filter stored server-side, so a queue can be
  opened by name from every interface. Migration `0005_views.sql` (schema 5);
  `GET/POST /api/v1/views` and `GET/PATCH /api/v1/views/{name}`;
  `trackd view list|show|create|update|delete|restore`;
  `trackd issue list --view NAME` and `?view=NAME` on the issue list, whose
  explicit filters layer on top of the view's; MCP `list_views` and
  `save_view`, and `view` on `list_issues`. A view filters on statuses, status
  types, project, labels, excluded labels, assignee, milestone, priorities, a
  relative `updated_within` window (`7d`, `48h`), creator, text and order. It
  is shared by default or private to its owner and admins; only the owner or
  an admin may change it; deleting archives it and frees the name. Views ride
  in the JSONL dump and are audited (`view.created|updated|archived|restored`,
  `trackd events --entity view`).
- Quick actions on a view: up to four named one-tap patches (status, priority,
  add or remove labels) shown as buttons on every row of the view in the web
  board (`--quick "Answered: remove=waiting"`).
- The web board works a queue. Every saved view is a tab and a plain URL
  (`/ui/view/<name>`); each row opens inline to the latest comment, a reply
  box, the quick actions, and a status, priority and label form. The issue
  page gains the same action form. Every write goes through the store like
  the API, is attributed to the signed-in token, records the same audit event,
  and carries the issue version the page was rendered with: a change that
  lost a race is refused with a notice (the reply typed with it is still
  saved). Views can be created, edited and archived from the board (`+ view`).
- `issue list --priority` (repeatable, matches any) and `--created-by`, and
  the matching `priority` and `created_by` list parameters on the API and
  `priorities` and `created_by` on MCP `list_issues`.

### Changed

- The board and issue page lay out in one column on a phone: no sideways
  scrolling, full-width controls, tabs that scroll.
- `trackd view` is now the view command group, so it no longer hints at
  `trackd issue view` (which still works as an alias of `issue show`).

## [0.3.0] - 2026-09-20

### Added

- Web board logins are durable: sessions persist in the database (hashed, like
  API tokens), survive server restarts, and slide their 30-day expiry on use,
  so a browser stays signed in until it signs out. Revoking a token ends its
  sessions. Migration `0004_ui_sessions.sql`; /healthz now reports schema 4.
- The issue page takes comments: posted as the signed-in token, attributed and
  audited exactly like an API comment. A "use as reply" button on each comment
  copies its body into the reply box, so reply-with-this-text flows (reviews,
  approvals) work from a phone. Cross-origin form posts are refused.
- `trackd comment <key> --body <text>` now adds a comment, as an alias for
  `trackd issue comment`, so the natural guess works instead of erroring.
- `trackd comment list <key>` lists an issue's comments with their ids, so a
  caller editing or replying to one reads the id off the list instead of
  guessing it.
- A token can be read from a file named by `$TRACKD_TOKEN_FILE`, keeping the
  credential out of the environment and the process table. The order is
  `--token`, then `$TRACKD_TOKEN`, then the file.
- `workspace_name` is a writable setting (`trackd setting set workspace_name`).
  It sets the name shown in the web board header and was previously only
  reachable by editing the database directly.

### Changed

- The web board is no longer described as read-only; commenting is the one
  write it offers. All other writes stay with the API, CLI, and MCP.
- CLI `--json` list output is now enveloped everywhere, matching the REST API:
  `project list`, `label list`, `milestone list`, `statuses`, `issue events`
  and `issue relate` return `{"projects": [...]}`, `{"labels": [...]}` and so
  on rather than a bare array. This is a breaking change for scripts that
  parsed the bare array from those commands.
- `trackd <verb>` where `<verb>` is really an issue subcommand (`show`, `list`,
  `create`, ...) now answers with a `did you mean "trackd issue <verb>"?` hint
  instead of dumping the whole usage screen.
- `trackd issue update` help marks `--replace-description` and
  `--clear-description` as admin-token only, and a 403 refusal now points at
  `trackd issue append` as the path an agent token can take.

### Fixed

- `trackd <command> --help` (and `-h`) exits 0 instead of 2, so a harness or
  script does not read a help request as an error.
- `/healthz` reports the schema version derived from the embedded migrations
  rather than a hand-maintained constant that could drift.
- The server answers `/favicon.ico` with 204 No Content, so a browser board
  visit no longer logs a 404 for it.

## [0.2.0] - 2026-09-13

### Added

- `issue get` and `issue view` as aliases for `issue show`.
- `issue list --search` as an alias for `-q`.
- `issue list --columns <cols>` and `--tsv` for a lightweight, flat list output
  (a subset of `key,status,priority,project,assignee,labels,title`), so a queue
  read does not need to parse the full JSON. The default table and default
  `--json` output are unchanged.
- `--priority` on `issue create` and `issue update` accepts a word
  (`none|urgent|high|medium|low`) as well as the `0-4` integer.
- `issue create --milestone` (and `update`) accepts a milestone id as well as a
  name, matching how `milestone update` addresses one.
- `agent_label` setting: a label the server auto-applies to issues created by
  non-admin tokens (empty by default, which disables it).

### Changed

- `statuses list` is accepted as a synonym for `statuses` (the `list` verb from
  `project list` / `label list` is tolerated rather than rejected).
- `trackd comment create` / `add` / `new` now point at `trackd issue comment`
  rather than returning a bare "unknown subcommand".

## [0.1.1] - 2026-09-07

### Added

- `setting set` records a `setting.updated` audit event (entity `setting`, the
  key as `entity_key`, with `--actor`).
- Error-code reference tables in `docs/API.md` (every code with its HTTP status
  and CLI exit code) and `docs/CLI.md` (the four codes the CLI raises itself).

### Changed

- `issue append`, `issue comment` and `comment edit` accept `--text` and
  `--body` interchangeably. Passing both at once is a usage error.
- `issue relate --remove` is idempotent: the server answers 200 with
  `"removed": true|false` rather than 404, and the CLI exits 0 either way and
  says which happened. A mistyped key or relation type is still an error.

### Fixed

- `trackd comment <ISSUE-KEY>` now points at `trackd issue comment` instead of
  the opaque "unknown comment subcommand".
- The admin and server commands (`setting`, `token`, `export`, `import`,
  `backup`, `restore`, `serve`) report an unknown flag as a usage error
  (exit 2, `code: "usage"`) with a JSON error object, instead of exit 1 /
  `internal`.
- A missing API token is caught locally and reported as exit 4 (`unauthorized`)
  with an actionable message, instead of after a wasted request.
- `label add --color` rejects a value that is not a `#rgb` or `#rrggbb` hex
  color (422) instead of storing it and drawing nothing.
- Issue titles and project and milestone names are trimmed and must be 1 to 500
  characters, on create and on update (422 otherwise).
- errcheck findings across the store and server.

## [0.1.0] - 2026-09-06

Initial public release: self-hosted task tracker for AI agents. Single Go
binary with SQLite storage, a REST API, a CLI, an MCP endpoint, and an embedded
read-only dashboard. Append-only descriptions, add/remove labels with optional
exclusive groups, issue versions and idempotency keys, a global activity feed,
comment threads and edits, assignees, project milestones, stable exit codes,
and a configurable `setting` command (issue prefix, label groups, base URL).
