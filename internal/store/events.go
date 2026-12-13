package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// eventEntities are the entity kinds the audit trail records. A comment and a
// relation are recorded against the issue they belong to, so neither is a kind
// of its own and neither is a filter value.
var eventEntities = []string{"issue", "project", "milestone", "label", "token", "setting", "view"}

func recordEvent(tx *sql.Tx, entity string, entityID int64, actor, action string, before, after any) error {
	return recordKeyedEvent(tx, entity, entityID, actor, action, before, after, "")
}

// recordKeyedEvent records an event that carries the idempotency key of the
// write it describes, which is what keyedWriteDone looks for on a repeat.
func recordKeyedEvent(tx *sql.Tx, entity string, entityID int64, actor, action string, before, after any, idempotencyKey string) error {
	var beforeJSON, afterJSON any
	if before != nil {
		b, err := json.Marshal(before)
		if err != nil {
			return err
		}
		beforeJSON = string(b)
	}
	if after != nil {
		b, err := json.Marshal(after)
		if err != nil {
			return err
		}
		afterJSON = string(b)
	}
	_, err := tx.Exec(
		"INSERT INTO events (entity, entity_id, actor, action, before_json, after_json, created_at, idempotency_key) VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
		entity, entityID, actor, action, beforeJSON, afterJSON, now(), nullable(idempotencyKey),
	)
	return err
}

// keyedWriteDone reports whether an idempotency key has already recorded this
// write: an event of the given action by the given actor on the given issue
// and, for a comment edit, on the given comment. A key names one write, so
// finding it on any other is a conflict: answering as if this write had
// happened would report a change that was never made. The actor is part of
// the match because a repeat is the same request again, so it comes from the
// same writer; two writers who happen to pick one key must not have the
// second one's write dropped in silence.
func keyedWriteDone(tx *sql.Tx, idempotencyKey, action, actor string, issueID, commentID int64) (bool, error) {
	if idempotencyKey == "" {
		return false, nil
	}
	var entity, gotAction, gotActor string
	var entityID, subjectID int64
	err := tx.QueryRow(
		"SELECT entity, entity_id, action, actor, COALESCE(json_extract(after_json, '$.id'), 0) FROM events WHERE idempotency_key = ?",
		idempotencyKey,
	).Scan(&entity, &entityID, &gotAction, &gotActor, &subjectID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if entity != "issue" || entityID != issueID || gotAction != action || gotActor != actor ||
		(commentID != 0 && subjectID != commentID) {
		return false, fmt.Errorf("idempotency key %q was already used on another write: %w", idempotencyKey, ErrConflict)
	}
	return true, nil
}

// entity_key is resolved at read time rather than stored, so an event still
// names its subject after a rename.
const eventSelect = `
	SELECT e.id, e.entity, e.entity_id, e.actor, e.action,
	       COALESCE(e.before_json, ''), COALESCE(e.after_json, ''), e.created_at,
	       COALESCE(CASE e.entity
	           WHEN 'issue' THEN (SELECT i.key FROM issues i WHERE i.id = e.entity_id)
	           WHEN 'project' THEN (SELECT p.slug FROM projects p WHERE p.id = e.entity_id)
	           WHEN 'milestone' THEN (SELECT p.slug || '/' || m.name FROM milestones m
	                                  JOIN projects p ON p.id = m.project_id WHERE m.id = e.entity_id)
	           WHEN 'label' THEN (SELECT l.name FROM labels l WHERE l.id = e.entity_id)
	           WHEN 'setting' THEN json_extract(e.after_json, '$.key')
	           WHEN 'view' THEN (SELECT v.name FROM views v WHERE v.id = e.entity_id)
	       END, '')
	FROM events e`

func scanEvent(r rowScanner) (*Event, error) {
	var e Event
	var before, after string
	if err := r.Scan(&e.ID, &e.Entity, &e.EntityID, &e.Actor, &e.Action, &before, &after, &e.CreatedAt, &e.EntityKey); err != nil {
		return nil, err
	}
	if before != "" {
		e.Before = json.RawMessage(before)
	}
	if after != "" {
		e.After = json.RawMessage(after)
	}
	return &e, nil
}

// ListEvents is one entity's feed, newest first.
func (s *Store) ListEvents(entity string, entityID int64, limit int) ([]Event, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.Query(
		eventSelect+" WHERE e.entity = ? AND e.entity_id = ? ORDER BY e.id DESC LIMIT ?",
		entity, entityID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *e)
	}
	return out, rows.Err()
}

// MaxEventIssueKeys bounds EventFilter.IssueKeys: enough for a session's
// working set, small enough that the IN list stays a cheap query.
const MaxEventIssueKeys = 100

// ListAllEvents is the workspace-wide activity feed. It runs oldest first so a
// consumer can page forward with after_id and never miss a row.
func (s *Store) ListAllEvents(f EventFilter) ([]Event, error) {
	where := []string{"1=1"}
	var args []any
	if f.Since != "" {
		since, err := ParseTimestamp(f.Since)
		if err != nil {
			return nil, err
		}
		where, args = append(where, "e.created_at >= ?"), append(args, since)
	}
	if f.AfterID > 0 {
		where, args = append(where, "e.id > ?"), append(args, f.AfterID)
	}
	if f.Entity != "" {
		if !containsFold(eventEntities, f.Entity) {
			return nil, fmt.Errorf("unknown entity %q, want issue, project, milestone, label, token, setting or view: %w", f.Entity, ErrNotFound)
		}
		where, args = append(where, "e.entity = ?"), append(args, f.Entity)
	}
	if !f.AllViews {
		// A view's events carry the whole view, so a private one's are
		// filtered here, in the query, where a hidden row cannot shorten a
		// page and end a caller's paging early. Visibility is the view's as
		// it stands now, the rule a direct read applies.
		where = append(where, "(e.entity <> 'view' OR EXISTS (SELECT 1 FROM views v WHERE v.id = e.entity_id AND (v.shared = 1 OR v.owner = ?)))")
		args = append(args, f.Viewer)
	}
	if len(f.IssueKeys) > 0 {
		if f.Entity != "" && !strings.EqualFold(f.Entity, "issue") {
			return nil, fmt.Errorf("issue keys narrow the issue events; entity %q cannot be combined with them", f.Entity)
		}
		if len(f.IssueKeys) > MaxEventIssueKeys {
			return nil, fmt.Errorf("at most %d issue keys per request, got %d", MaxEventIssueKeys, len(f.IssueKeys))
		}
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	out := []Event{}
	err := s.tx(func(tx *sql.Tx) error {
		where, args := where, args
		if len(f.IssueKeys) > 0 {
			// Each key resolves first, like any other filter value that names
			// something: a typo is an error, not a quietly shorter history.
			ids := make([]any, 0, len(f.IssueKeys))
			for _, key := range f.IssueKeys {
				id, err := issueIDByKey(tx, key)
				if err != nil {
					return err
				}
				ids = append(ids, id)
			}
			where = append(where, "e.entity = 'issue'", "e.entity_id IN ("+placeholders(len(ids))+")")
			args = append(args, ids...)
		}
		args = append(args, limit)
		rows, err := tx.Query(
			eventSelect+" WHERE "+strings.Join(where, " AND ")+" ORDER BY e.id ASC LIMIT ?",
			args...,
		)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			e, err := scanEvent(rows)
			if err != nil {
				return err
			}
			out = append(out, *e)
		}
		return rows.Err()
	})
	return out, err
}
