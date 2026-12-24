package server

import (
	"errors"
	"net/http"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mikedclarke/trackd/internal/store"
)

// This file is the role rule table and the only code that decides what a
// token's role may do. Every REST route and web page names its action where it
// is registered (apiRoutes, uiRoutes) and every MCP tool where it is added
// (addTool), so a request is checked at the door, before its handler runs.
//
// Three rules sit elsewhere because they turn on who owns the thing being
// changed, not on the role alone, and an admin token passes each of them: a
// view is changed by its owner (canEditView), a comment is edited by its
// author (errCommentAuthor), and with actor_from_token on a write carries the
// token's own name (resolveActor).

const (
	roleAdmin    = store.RoleAdmin
	roleAgent    = store.RoleAgent
	roleReadOnly = store.RoleReadOnly
)

// action is what a request does, as far as a role is concerned.
type action int

const (
	// actRead changes nothing: every GET, the MCP read tools, the board's pages.
	actRead action = iota
	// actWrite is any change: creating or updating an issue, project,
	// milestone, label or view, appending, commenting, linking, archiving, and
	// the board's forms.
	actWrite
	// actReplaceDescription overwrites or clears a description that is already
	// written. It arrives inside an issue update, so the update paths check it
	// once they have read the request.
	actReplaceDescription
)

// errAdminOnly refuses a description overwrite. The append-only default
// already makes an accidental overwrite impossible; this puts the deliberate
// one behind an identity a person holds, because the agent that erased a
// runbook is not the one who notices.
var errAdminOnly = errors.New("replacing a description needs an admin token; agents use append")

// errReadOnly refuses any change by a read-only token.
var errReadOnly = errors.New("a read-only token cannot make changes; this needs an agent or admin token")

// errNoRole refuses a caller whose role the table does not know, and an action
// it does not list. Every route sits behind auth and names its action, so
// either is a programming error, and it reads as the least privilege there is.
var errNoRole = errors.New("this token's role allows nothing")

// roleRules is the table: for each action, the roles that may perform it and
// the refusal everyone else gets.
var roleRules = map[action]struct {
	roles   []string
	refusal error
}{
	actRead:               {[]string{roleReadOnly, roleAgent, roleAdmin}, errNoRole},
	actWrite:              {[]string{roleAgent, roleAdmin}, errReadOnly},
	actReplaceDescription: {[]string{roleAdmin}, errAdminOnly},
}

// permit reports whether a role may perform an action: nil, or the refusal,
// which classify answers with 403 forbidden. An action with no row in the
// table is refused to every role, so forgetting one closes a route.
func permit(role string, a action) error {
	rule, ok := roleRules[a]
	if !ok {
		return errNoRole
	}
	if slices.Contains(rule.roles, role) {
		return nil
	}
	if slices.Contains(roleRules[actRead].roles, role) {
		return rule.refusal
	}
	return errNoRole
}

// route is one REST route or web page with the action it performs.
type route struct {
	pattern string
	action  action
	handler http.HandlerFunc
}

// allow gates an API handler on its route's action.
func allow(a action, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := permit(tokenRole(r), a); err != nil {
			writeStoreError(w, r, err)
			return
		}
		next(w, r)
	}
}

// uiAllow gates a web page or form post on its route's action. It runs inside
// uiAuth, which is what puts the signed-in token's role on the request.
func uiAllow(a action, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, role := uiIdentity(r)
		if err := permit(role, a); err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

// addTool registers an MCP tool for a role that may perform its action. A tool
// the role may not use is left out, so it is neither listed nor callable.
func addTool[In, Out any](srv *mcp.Server, role string, a action, tool *mcp.Tool, handler mcp.ToolHandlerFor[In, Out]) {
	if permit(role, a) != nil {
		return
	}
	mcp.AddTool(srv, tool, handler)
}
