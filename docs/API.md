# trackd REST API

Everything lives under `/api/v1` with bearer auth (`Authorization: Bearer td_...`). Mint tokens with `trackd token add <name>`.

Every write body takes an optional `actor`, the name recorded on the audit event (and on a comment, or as a new view's owner); left out, it is the token's name. An `actor` that is not the token's own name may be at most 100 characters and hold no control character, such as a tab or a line break; anything else is a 400 `validation`. With the `actor_from_token` setting on, an `agent` token may only name itself: an `actor` naming anyone else is a 403 `forbidden` and nothing is written, on these routes and on the MCP tools alike. An `admin` token may name anyone either way. In a batch update the refusal is that item's result, as for any other per-item error.

## Roles

Every token has one role: `agent` (the default), `admin` or `read-only`, set by
`trackd token add <name> --role ...`.

| What a token may do | `read-only` | `agent` | `admin` |
|---|---|---|---|
| Read: every `GET`, the MCP read tools, the web board's pages | yes | yes | yes |
| Change: create and update issues, projects, milestones, labels and views; append to a description, comment, link and unlink issues; archive and unarchive; the board's forms | no | yes | yes |
| Replace or clear an issue description that is already written | no | no | yes |

The last row is about issues only. Project and milestone descriptions are freely
editable: any `agent` token may replace or clear one.

Under `/api/v1` every `GET` is a read and every `POST` and `PATCH` is a
change, so a `read-only` token gets 403 `forbidden` from each of them: issue
create, update, batch update, append, comment, comment edit and relations;
project, milestone, label and view create and update. The check runs before
the request body is read, so a refused request writes nothing and records no
event. `GET /healthz` needs no token.

Replacing or clearing an issue's description is the one change an `agent` token
is refused: `replace_description` on `PATCH /api/v1/issues/{key}`, on a batch
item (where the 403 is that item's result) and on MCP `save_issue`.

Over MCP the tool list is the role's own. A `read-only` token is offered
`list_issues`, `get_issue`, `list_projects`, `list_milestones`, `list_labels`,
`list_statuses`, `list_views` and `list_activity`; the six tools that change
something are not listed for it and cannot be called. On the web board a
`read-only` token signs in and reads every page, with no form on any of them,
and every form post is a 403.

Three more rules go by who owns the thing, and an `admin` token passes each:
`PATCH /api/v1/comments/{id}` needs the token that wrote the comment,
`PATCH /api/v1/views/{name}` needs the view's owner (a private view is a 404
to anyone else, and its events are left out of their feed), and with the
`actor_from_token` setting on, an `actor` other than the token's own name needs
`admin`.

## Endpoints

Issues: `GET/POST /api/v1/issues`, `PATCH /api/v1/issues` (a batch of
updates), `GET/PATCH /api/v1/issues/{key}`,
`POST /api/v1/issues/{key}/description` (append), comments, relations and
per-issue events under the issue path, `PATCH /api/v1/comments/{id}`.
Everything else: `GET /api/v1/events` (the global feed),
`GET/POST /api/v1/projects`, `GET/PATCH /api/v1/projects/{slug}`,
`GET/POST /api/v1/milestones`, `GET/PATCH /api/v1/milestones/{id}`,
per-entity event feeds under projects and milestones,
`GET/POST /api/v1/labels`, `GET /api/v1/statuses`,
`GET/POST /api/v1/views`, `GET/PATCH /api/v1/views/{name}`. The fields each
write takes are tabled under [Request bodies](#request-bodies).

An issue key is matched without case, and its number alone will do: `42` is
`TSK-42` under the current `issue_prefix`, in a path, in a body (`parent`,
`related`, a batch item's `key`) and in the `parent` and `key` filters, over MCP
as over REST. An unknown number fails as an unknown key does, naming the full key.

`POST /api/v1/labels` creates a label or recolors an existing one. `name` is
trimmed, and may be at most 100 characters with no control character. `color` is
optional and must be a hex color, `#rgb` or `#rrggbb` in either case; anything
else is a 422 `invalid_ref`, and an empty `color` leaves the label's own color
alone. A create records a `label.created` event and a color change a
`label.updated` one, with the label's name as `entity_key`; a request that
changes nothing records nothing.

## Issue list filters

Issue list filters: `status`, `status_type`, `label`, `exclude_label` and
`priority` (all repeatable; `priority` is `0`-`4` and matches any), `project`,
`parent`, `assignee`, `milestone`, `created_by` (the actor on the issue's
creation event), `q`, `updated_since`, `completed_since`, `archived` (`true`
includes archived issues, `only` restricts to them), `order_by` (`updated`,
`created`, `priority`), `limit` (default 100, max 500), `offset`, and `view`,
the name of a saved view whose filter sits under the explicit parameters:
every field the request leaves empty takes the view's value, and `label` and
`exclude_label` are added to the view's own, so a request can narrow or re-sort
a view without editing it (`?view=Court&status=Done`, `?view=Court&label=urgent`). An
unknown parameter is a 400, here and on the project, milestone, view and event
lists; the other reads ignore one. A filter value that names
nothing is a 422 `invalid_ref` rather than an empty page, so a typo in a label
or a project slug cannot read as "no work": `status`, `status_type`, `project`,
`label`, `exclude_label`, `milestone` and `parent` all resolve before the query.
`updated_since` and `completed_since` take an RFC3339 timestamp in any offset,
with or without fractional seconds, or a bare `YYYY-MM-DD` (midnight UTC), and
compare as instants; anything else is a 400 `validation`, over MCP as over REST.
Assignees are free-form names, so an unknown one is simply an empty result.
`GET /api/v1/events` takes `entity` of `issue`, `project`, `milestone`,
`label`, `token`, `setting` or `view` (a comment or a relation is recorded
against its issue); any other value is a 404. It also takes `key`, an issue key,
repeatable up to 100 times: the feed is then those issues' events, oldest
first with the same `after_id` cursor, so several histories come back in one
request. A key that names no issue is a 422 `invalid_ref`, and `key` with an
`entity` other than `issue` is a 400.

## Views

A view is a named, stored issue filter: `{"name", "description", "filter",
"quick_actions", "shared", "owner", "archived_at", ...}`. `filter` holds any of
`statuses`, `status_types`, `project`, `labels`, `exclude_labels`, `assignee`,
`milestone`, `priorities` (integers 0-4), `updated_within` (a relative window
such as `7d`, `48h`, `2w`, resolved against now each time the view is
applied), `created_by`, `query` and `order_by`; at least one must be set, and
every name it carries is resolved when the view is saved, so a view cannot
point at a label or status that does not exist. `quick_actions` is up to four
`{"name", "status", "priority", "add_labels", "remove_labels"}` objects, the
one-tap buttons the web board shows on each row of the view; each must change
something and name a real status and real labels. `shared` defaults to true.

`POST /api/v1/views` creates one (201; a name already in use among live views
is a 409 `conflict`, case-insensitively). A private view's name is not secret:
it still reserves the name, so that 409 answers whoever holds it.
`GET /api/v1/views` lists the views the token may see: every shared view plus
its own, or every view for an admin token; `?archived=true` includes archived
ones. `GET /api/v1/views/{name}`
reads one; a private view of another token's is a 404. `PATCH` changes only
the fields it includes, and `filter` and `quick_actions` are replaced whole;
`"archived": true` archives the view, which hides it, frees its name and stops
it applying (`?view=` then answers 404), and `"archived": false` restores it.
Only the view's owner (the token that created it, or the `actor` it named) or
an admin token may PATCH it; anyone else is a 403 `forbidden`. There is no
DELETE, as everywhere else.

Every write records a `view.created`, `view.updated`, `view.archived` or
`view.restored` event with the view's name as `entity_key`; `GET
/api/v1/events?entity=view` reads them. A private view's events reach only its
owner and admin tokens, in the REST feed and in MCP `list_activity` alike. The
rule is the view's visibility as it stands now, for its whole history: a view
made private hides its earlier events, and a private view later shared shows
them.

## Responses

Every list response is an envelope, never a bare array:
`{"issues": [...], "next_offset": N|null}` (a full page always carries the
offset of the next one; `null` means this page was the last), and `{"comments": [...]}`,
`{"relations": [...]}`, `{"projects": [...]}`, `{"views": [...]}` and so on
for the rest.
`GET /api/v1/events` pages with `{"events": [...], "next_after_id": N|null}`.

## Writes

PATCH bodies change only the fields they include. `labels` replaces the set;
`add_labels` and `remove_labels` amend it; sending both forms in one request is a
400. `replace_description: true` permits an overwrite and requires an `admin`
token (clearing a description is that field with `"description": ""` beside it,
so it is the same rule); `append_description` adds to the end of a description
that is already there, which any `agent` token may do; `expected_version` guards
against a lost update. An update is one write: an append and the other fields
land together or not at all, under the same `expected_version` and
`idempotency_key`. `append_description` and `description` in one request are a
400. There are no DELETE endpoints by design.

An `idempotency_key` on an issue create or a comment makes a repeat return the
stored issue or comment (200 rather than 201) instead of adding another: a key
names the thing, not the request text, so a repeat whose other fields differ
still returns what the key first stored. That holds for the same writer only,
the name the first write was recorded under. A key another writer has used is a
409 `conflict`, and so is a comment key already used on another issue, because
returning what is stored would drop this write.

The writes that change something already there take an `idempotency_key` too:
an append (`POST /api/v1/issues/{key}/description`), an issue update
(`PATCH /api/v1/issues/{key}`, and each item of a batch) and a comment edit
(`PATCH /api/v1/comments/{id}`). The key is kept on the audit event the write
records. A repeat carrying it writes nothing, records nothing, and answers 200
with the issue or comment as it stands now, which may include later changes by
others. The repeat is recognised before `expected_version` is checked, so an
update that succeeded and is sent again is not a `version_conflict` against
its own write. As with a create, the key names the write and not the request
text, so use a fresh key for every write: a later, different write sent under
a key the same writer already used on that issue or comment is taken for a
repeat and skipped. A repeat counts only from the same writer, the name the
first write was recorded under. The same key from any other writer, or on
another issue, another comment or another kind of write, is a 409 `conflict`
and writes nothing. An update that changed nothing recorded no event, so it
did not use its key up. These keys are separate from the create and comment
keys: the same string may name one create and one later write.

The CLI sends a key with every one of these writes, a generated one when the
caller gives none, so it can repeat any of them after a lost reply. A client of
your own should do the same: one fresh key per write, kept across its retries.

`PATCH /api/v1/issues` applies several issue updates in one request:
`{"updates": [{"key": "ACME-1", "status": "Done"}, {"key": "ACME-2",
"add_labels": ["ready"], "expected_version": 4}, ...]}`, at most 100 items,
each carrying a `key` and any fields a single `PATCH /api/v1/issues/{key}`
takes. Items run in order, each exactly as its own PATCH would: same checks,
own transaction, own audit event. It is not all-or-nothing: a refused item
leaves its issue alone and the rest still apply. The answer is 200 with
`{"results": [...]}`, one per item in request order, each either
`{"key", "ok": true, "issue": {...}}` or `{"key", "ok": false, "error",
"code", "status"}` with the code and HTTP status that item would have got on
its own. Only a malformed request as a whole (not JSON, an unknown field, no
updates, more than 100) is an error response. The whole request body is capped
at 1 MiB like any other request, so a large field repeated across many items
can hit the cap before the 100-item limit.

`POST /api/v1/issues/{key}/relations` with `"remove": true` is idempotent: it
answers 200 with `{"relations": [...], "removed": true}` when there was a
relation to remove, and `"removed": false` when there was not, so a retry is
safe. The `removed` field is on a removal only, never on an add or a listing
(the CLI's `--json` always prints one, `false` on an add).
Idempotent is not lax: both issue keys and the relation type still have to be
real, so a typo is a 404 or a 400 rather than a quiet `"removed": false`.

## Request bodies

A write body is one JSON object. A field its route does not list is a 400
`validation`, and so is anything after the object. Dates are `YYYY-MM-DD`. In a
`PATCH`, a field left out is left alone.

### `POST /api/v1/issues`

Answers 201 with the issue, or 200 for a repeat of a used `idempotency_key`.

| Field | Type | What it does |
|---|---|---|
| `title` | string | Required |
| `description` | string | Markdown, up to 256 KiB |
| `status` | string | Status name (default `Triage`) |
| `priority` | integer | 0 none (the default), 1 urgent, 2 high, 3 medium, 4 low |
| `project` | string | Project slug |
| `parent` | string | Parent issue key |
| `assignee` | string | A person or an agent |
| `milestone` | string | Milestone name or id within `project`, which it needs |
| `due_date` | string | Due date |
| `labels` | array of strings | Labels to apply; each must exist |
| `idempotency_key` | string | Makes a repeat of this write safe ([Writes](#writes)) |
| `actor` | string | The name to record, as at the top of this page |

### `PATCH /api/v1/issues/{key}`

Answers 200 with the issue.

| Field | Type | What it does |
|---|---|---|
| `title` | string | The new title |
| `description` | string | Replaces the description; needs `replace_description` when one is already written |
| `append_description` | string | Added to the end of the description after a blank line, in the same write as the other fields; not with `description` |
| `replace_description` | boolean | Permits that overwrite; `admin` token only |
| `status` | string | Status name |
| `priority` | integer | 0 to 4 |
| `project` | string | Project slug; `""` clears it. A move clears the milestone unless the patch sets one |
| `parent` | string | Parent issue key; `""` clears it |
| `assignee` | string | A person or an agent; `""` clears it |
| `milestone` | string | Milestone name or id within the issue's project; `""` clears it |
| `due_date` | string | Due date; `""` clears it |
| `labels` | array of strings | Replaces the whole set; `[]` empties it |
| `add_labels`, `remove_labels` | array of strings | Amend the set; not with `labels` |
| `expected_version` | integer | Refuses the write (409 `version_conflict`) unless the issue is still at this version |
| `archived` | boolean | `true` archives, `false` brings it back |
| `idempotency_key` | string | Makes a repeat of this write safe ([Writes](#writes)) |
| `actor` | string | The name to record, as at the top of this page |

### `PATCH /api/v1/issues`

| Field | Type | What it does |
|---|---|---|
| `updates` | array of objects | 1 to 100 items, each a `key` (the issue key, required) and any fields of the table above |

### `POST /api/v1/issues/{key}/description`

Answers 200 with the issue.

| Field | Type | What it does |
|---|---|---|
| `append` | string | Required; added to the end of the description after a blank line |
| `idempotency_key` | string | Makes a repeat of this write safe ([Writes](#writes)) |
| `actor` | string | The name to record, as at the top of this page |

### `POST /api/v1/issues/{key}/comments`

Answers 201 with the comment, or 200 for a repeat of a used `idempotency_key`.

| Field | Type | What it does |
|---|---|---|
| `body` | string | Required; markdown, up to 256 KiB |
| `parent_id` | integer | Id of the comment this one replies to, on the same issue |
| `idempotency_key` | string | Makes a repeat of this write safe ([Writes](#writes)) |
| `actor` | string | The name to record, as at the top of this page |

### `PATCH /api/v1/comments/{id}`

Answers 200 with the comment.

| Field | Type | What it does |
|---|---|---|
| `body` | string | Required; replaces the comment, and the audit trail keeps the original |
| `idempotency_key` | string | Makes a repeat of this write safe ([Writes](#writes)) |
| `actor` | string | The name to record, as at the top of this page |

### `POST /api/v1/issues/{key}/relations`

Answers 200 with the issue's relations.

| Field | Type | What it does |
|---|---|---|
| `related` | string | Required; key of the other issue, which cannot be the same one |
| `type` | string | Required; `blocks`, `relates` or `duplicate` |
| `remove` | boolean | `true` removes the relation instead of adding it |
| `actor` | string | The name to record, as at the top of this page |

### `POST /api/v1/projects`

Answers 201 with the project.

| Field | Type | What it does |
|---|---|---|
| `name` | string | Required; unique, compared without case |
| `slug` | string | Unique; made from the name when left out, and fixed from then on |
| `description` | string | Markdown, up to 256 KiB |
| `status` | string | `backlog` (the default), `planned`, `started`, `paused`, `completed` or `canceled` |
| `labels` | array of strings | Labels to apply; each must exist |
| `start_date` | string | Start date |
| `target_date` | string | Target date |
| `actor` | string | The name to record, as at the top of this page |

### `PATCH /api/v1/projects/{slug}`

Answers 200 with the project.

| Field | Type | What it does |
|---|---|---|
| `name` | string | The new name |
| `description` | string | Replaces the description, for any `agent` token; `""` clears it |
| `status` | string | One of the six above |
| `labels` | array of strings | Replaces the whole set; `[]` empties it |
| `add_labels`, `remove_labels` | array of strings | Amend the set; not with `labels` |
| `start_date` | string | Start date; `""` clears it |
| `target_date` | string | Target date; `""` clears it |
| `archived` | boolean | `true` archives, `false` brings it back |
| `actor` | string | The name to record, as at the top of this page |

### `POST /api/v1/milestones`

Answers 201 with the milestone.

| Field | Type | What it does |
|---|---|---|
| `project` | string | Required; slug of the project it belongs to |
| `name` | string | Required; unique among the project's unarchived milestones |
| `description` | string | Up to 256 KiB |
| `target_date` | string | Target date |
| `actor` | string | The name to record, as at the top of this page |

### `PATCH /api/v1/milestones/{id}`

Answers 200 with the milestone.

| Field | Type | What it does |
|---|---|---|
| `name` | string | The new name |
| `description` | string | Replaces the description, for any `agent` token; `""` clears it |
| `target_date` | string | Target date; `""` clears it |
| `archived` | boolean | `true` archives and frees the name, `false` brings it back |
| `actor` | string | The name to record, as at the top of this page |

### `POST /api/v1/labels`

Answers 201 with the label, whether or not it was already there.

| Field | Type | What it does |
|---|---|---|
| `name` | string | Required |
| `color` | string | `#rgb` or `#rrggbb`; left out, an existing label keeps its own |
| `actor` | string | The name to record, as at the top of this page |

### `POST /api/v1/views`

Answers 201 with the view.

| Field | Type | What it does |
|---|---|---|
| `name` | string | Required; up to 60 characters, without `/`, `?` or `#` |
| `description` | string | What the view is for |
| `filter` | object | Required; the fields listed under [Views](#views), at least one of them a filter and not only `order_by` |
| `quick_actions` | array of objects | Up to four, as under [Views](#views) |
| `shared` | boolean | `false` makes the view private (default `true`) |
| `actor` | string | The name to record, and the view's owner |

### `PATCH /api/v1/views/{name}`

Answers 200 with the view.

| Field | Type | What it does |
|---|---|---|
| `name` | string | The new name |
| `description` | string | The new description; `""` clears it |
| `filter` | object | Replaces the whole filter |
| `quick_actions` | array of objects | Replaces the whole set; `[]` empties it |
| `shared` | boolean | Shared with every token, or private |
| `archived` | boolean | `true` archives, `false` restores |
| `actor` | string | The name to record, as at the top of this page |

## Errors

Errors are always `{"error": "human message", "code": "..."}`. The code set is
closed, and every code the server can emit is here with the status it comes
with and the exit code the CLI turns it into.

| Code | HTTP | CLI exit | When |
|---|---|---|---|
| `validation` | 400 | 2 | The request itself is malformed: an unknown JSON field, an unknown query parameter on a list that checks them, a body that is not JSON or has anything after its one JSON document, a value out of range (a priority outside 0-4 on a create or an update included), a date that is not `YYYY-MM-DD`, a comment body or the description of an issue, project or milestone over 256 KiB, a label name, assignee or `actor` over 100 characters or holding a control character, a patch with nothing in it, `description` together with `append_description`, an unknown enum value such as a relation type or a project status |
| `unauthorized` | 401 | 4 | No bearer token, or one that is unknown or revoked. A database fault while the token is checked is `busy` or `internal`, never this |
| `forbidden` | 403 | 4 | A real write this token may not make (the table under [Roles](#roles)): any change by a `read-only` token, replacing or clearing an issue's description needs an `admin` token, changing a view needs its owner or an `admin` token, editing a comment needs the token that wrote it (the one whose name is the comment's `actor`) or an `admin` token, and with `actor_from_token` on, naming an `actor` other than the token's own needs an `admin` token |
| `not_found` | 404 | 3 | The issue, project, milestone, comment or view does not exist, or a view is private to another token or archived |
| `conflict` | 409 | 5 | A uniqueness or exclusivity rule: a project name or slug already taken, a milestone name already used in its project, a view name already in use, two labels from one exclusive group, an issue-create or comment `idempotency_key` already used by another writer, a comment one already used on another issue, an append, update or comment-edit `idempotency_key` already used on another write or by another writer |
| `version_conflict` | 409 | 5 | `expected_version` did not match, so another writer got there first |
| `description_replace` | 409 | 5 | The update would overwrite a non-empty description and did not carry `replace_description` |
| `invalid_ref` | 422 | 2 | A value that has to resolve or has a fixed shape does not: a status, project, milestone, parent or label that names nothing; a priority outside 0-4 in a list filter, a view or a quick action; a title or name that is empty or over 500 characters; a label `color` that is not `#rgb` or `#rrggbb`; a view with an empty filter, a bad `updated_within` window, or a quick action that changes nothing |
| `busy` | 503 | 6 | SQLite was busy. The response carries `Retry-After: 1` and the CLI retries on its own |
| `internal` | 500 | 6 | A fault in trackd or the machine under it. The detail goes to the server log, never into the body |

An unmatched route answers 404 and a method a path does not accept answers 405,
both in this same shape with `not_found`.

Titles and names (`title` on an issue, `name` on a project or milestone) are
trimmed before they are stored, and are rejected as `invalid_ref` when the
trimmed value is empty or longer than 500 characters. A label name and an
`assignee` may be at most 100 characters and hold no control character, and are
rejected as `validation` otherwise. Neither limit is configurable, and an import
is exempt from the 100.

## Health

`GET /healthz` is unauthenticated and reports
`{"status": "ok"|"degraded", "version", "schema", "backup": {...},
"integrity": {...}}`. Status is `degraded`, and the HTTP status 503, when the
integrity check failed, the last backup errored or is older than twice the
configured interval, or the scheduler is off. The body carries no filesystem
paths: after a failed backup, `backup.error` is always `last backup failed; see
the server log`, and the log has the reason.

`backup` reports the server's own scheduled snapshots in `--backup-dir`, and
nothing else. A copy taken by another tool, on a schedule of its own or into
another directory, never reaches this counter, so a stale `last_at` here means
"the scheduler has not run", not "there is no recent backup". If an external job
is your real backup, point it at `--backup-dir` or monitor it separately, and
read this number as what it is: the health of the scheduler.

## MCP

Streamable HTTP at `/mcp`, same bearer auth. It works behind a reverse proxy:
trackd does not check the `Host` header, and the bearer token is the guard. A
tool's failure reads `[code] message`, with the codes under [Errors](#errors);
an `internal` one says only `internal error`, and the server log has the
detail. A `read-only` token is offered
the eight read tools only ([Roles](#roles)). Fourteen tools: `list_issues`,
`get_issue` (returns the issue with comments and relations), `save_issue`,
`add_comment`, `list_projects`, `save_project`, `list_milestones`,
`save_milestone`, `list_labels`, `list_statuses`, `save_relation`,
`list_views`, `save_view`, `list_activity`. `list_issues` takes `view` to
start from a saved view's filter, plus `priorities` and `created_by`, and
returns `next_offset` beside the issues as the REST envelope does;
`list_activity` takes `keys` to read chosen issues' events in one call;
`save_view` takes a required `mode` of `create` or `update` like `save_issue`,
and is refused to a token that is neither the view's owner nor an admin. `save_relation` with `remove` is idempotent in the same way as
the REST endpoint and reports `removed` alongside the relations.
`save_issue` takes a required `mode` of `create` or `update`, so
a missing key can never turn an update into a new issue, and carries the same
`append_description`, `add_labels`, `remove_labels`, `replace_description`
(admin tokens only, as over REST), `expected_version` and `idempotency_key`
fields as the API. An update is one write: `append_description` and the other
fields land together or not at all, `expected_version` guards all of it, and
`idempotency_key` covers all of it, so a repeat of a keyed update changes
nothing. `append_description` and `description` cannot be sent together. The
read tools are
annotated read-only, and nothing in the tool set is destructive. `save_issue`
and `add_comment` are annotated as not idempotent: a create, an
`append_description` or a comment sent without an `idempotency_key` adds again
when called twice.

For Claude Code, add to `.mcp.json`:

```json
{
  "mcpServers": {
    "trackd": {
      "type": "http",
      "url": "http://your-host:8484/mcp",
      "headers": { "Authorization": "Bearer td_..." }
    }
  }
}
```
