# trackd REST API

Everything lives under `/api/v1` with bearer auth (`Authorization: Bearer td_...`). Mint tokens with `trackd token add <name>`.

Every write body takes an optional `actor`, the name recorded on the audit event (and on a comment, or as a new view's owner); left out, it is the token's name. With the `actor_from_token` setting on, an `agent` token may only name itself: an `actor` naming anyone else is a 403 `forbidden` and nothing is written, on these routes and on the MCP tools alike. An `admin` token may name anyone either way. In a batch update the refusal is that item's result, as for any other per-item error.

## Roles

Every token has one role: `agent` (the default), `admin` or `read-only`, set by
`trackd token add <name> --role ...`.

| What a token may do | `read-only` | `agent` | `admin` |
|---|---|---|---|
| Read: every `GET`, the MCP read tools, the web board's pages | yes | yes | yes |
| Change: create and update issues, projects, milestones, labels and views; append to a description, comment, link and unlink issues; archive and unarchive; the board's forms | no | yes | yes |
| Replace or clear a description that is already written | no | no | yes |

Under `/api/v1` every `GET` is a read and every `POST` and `PATCH` is a
change, so a `read-only` token gets 403 `forbidden` from each of them: issue
create, update, batch update, append, comment, comment edit and relations;
project, milestone, label and view create and update. The check runs before
the request body is read, so a refused request writes nothing and records no
event. `GET /healthz` needs no token.

Replacing or clearing a description is the one change an `agent` token is
refused: `replace_description` on `PATCH /api/v1/issues/{key}`, on a batch item
(where the 403 is that item's result) and on MCP `save_issue`.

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
`GET/POST /api/v1/views`, `GET/PATCH /api/v1/views/{name}`.

`POST /api/v1/labels` creates a label or recolors an existing one. `color` is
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
unknown parameter is a 400. A filter value that names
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
so it is the same rule); `expected_version` guards against a lost update. There
are no DELETE endpoints by design.

An `idempotency_key` on an issue create or a comment makes a repeat return the
stored issue or comment (200 rather than 201) instead of adding another: a key
names the thing, not the request text, so a repeat whose other fields differ
still returns what the key first stored. A comment key already used on another
issue is a 409 `conflict`, because returning that comment would drop this one.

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
safe. The `removed` field is on a removal only, never on an add or a listing.
Idempotent is not lax: both issue keys and the relation type still have to be
real, so a typo is a 404 or a 400 rather than a quiet `"removed": false`.

## Errors

Errors are always `{"error": "human message", "code": "..."}`. The code set is
closed, and every code the server can emit is here with the status it comes
with and the exit code the CLI turns it into.

| Code | HTTP | CLI exit | When |
|---|---|---|---|
| `validation` | 400 | 2 | The request itself is malformed: an unknown JSON field or query parameter, a body that is not JSON, a value out of range, a comment body or issue description over 256 KiB, a patch with nothing in it, an unknown enum value such as a relation type or a project status |
| `unauthorized` | 401 | 4 | No bearer token, or one that is unknown or revoked |
| `forbidden` | 403 | 4 | A real write this token may not make (the table under [Roles](#roles)): any change by a `read-only` token, replacing or clearing a description needs an `admin` token, changing a view needs its owner or an `admin` token, editing a comment needs the token that wrote it (the one whose name is the comment's `actor`) or an `admin` token, and with `actor_from_token` on, naming an `actor` other than the token's own needs an `admin` token |
| `not_found` | 404 | 3 | The issue, project, milestone, comment or view does not exist, or a view is private to another token or archived |
| `conflict` | 409 | 5 | A uniqueness or exclusivity rule: a project name or slug already taken, a milestone name already used in its project, a view name already in use, two labels from one exclusive group, a comment `idempotency_key` already used on another issue, an append, update or comment-edit `idempotency_key` already used on another write or by another writer |
| `version_conflict` | 409 | 5 | `expected_version` did not match, so another writer got there first |
| `description_replace` | 409 | 5 | The update would overwrite a non-empty description and did not carry `replace_description` |
| `invalid_ref` | 422 | 2 | A value that has to resolve or has a fixed shape does not: a status, project, milestone, parent or label that names nothing; a priority outside 0-4; a title or name that is empty or over 500 characters; a label `color` that is not `#rgb` or `#rrggbb`; a view with an empty filter, a bad `updated_within` window, or a quick action that changes nothing |
| `busy` | 503 | 6 | SQLite was busy. The response carries `Retry-After: 1` and the CLI retries on its own |
| `internal` | 500 | 6 | A fault in trackd or the machine under it. The detail goes to the server log, never into the body |

An unmatched route answers 404 and a method a path does not accept answers 405,
both in this same shape with `not_found`.

Titles and names (`title` on an issue, `name` on a project or milestone) are
trimmed before they are stored, and are rejected as `invalid_ref` when the
trimmed value is empty or longer than 500 characters. The limit is not
configurable.

## Health

`GET /healthz` is unauthenticated and reports
`{"status": "ok"|"degraded", "version", "schema", "backup": {...},
"integrity": {...}}`. Status is `degraded`, and the HTTP status 503, when the
integrity check failed, the last backup errored or is older than twice the
configured interval, or the scheduler is off. The body carries no filesystem
paths.

`backup` reports the server's own scheduled snapshots in `--backup-dir`, and
nothing else. A copy taken by another tool, on a schedule of its own or into
another directory, never reaches this counter, so a stale `last_at` here means
"the scheduler has not run", not "there is no recent backup". If an external job
is your real backup, point it at `--backup-dir` or monitor it separately, and
read this number as what it is: the health of the scheduler.

## MCP

Streamable HTTP at `/mcp`, same bearer auth. A `read-only` token is offered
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
