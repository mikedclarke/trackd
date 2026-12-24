package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mikedclarke/trackd/internal/store"
)

// mcpHandler serves MCP over streamable HTTP. It sits behind the same bearer
// auth as the REST API; the MCP server is built per request (stateless mode)
// so each tool handler closes over the authenticated token's actor and role.
func (s *Server) mcpHandler() http.Handler {
	return mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		tokenActor, role := "", ""
		if t, ok := r.Context().Value(tokenKey).(*store.Token); ok {
			tokenActor, role = t.Name, t.Role
		}
		return s.newMCPServer(tokenActor, role)
	}, &mcp.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
		// The SDK refuses a public Host header on a loopback connection, which
		// is what every request through a reverse proxy looks like. The bearer
		// token in front of this endpoint is the guard: a page that rebinds
		// its own host name to this address has no token to send.
		DisableLocalhostProtection: true,
	})
}

// Annotation values the SDK models as pointers because their spec default is
// true. Nothing trackd exposes destroys data or reaches outside the database,
// so both are false on every tool.
var (
	notDestructive = false
	closedWorld    = false
)

func readOnlyTool() *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{ReadOnlyHint: true, DestructiveHint: &notDestructive, OpenWorldHint: &closedWorld}
}

// writeTool marks a mutating tool. idempotent says whether calling it twice
// with the same arguments leaves the same state: true for the tools addressed
// by a key, slug or id, false for one that appends a new row each call.
func writeTool(idempotent bool) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{
		IdempotentHint:  idempotent,
		DestructiveHint: &notDestructive,
		OpenWorldHint:   &closedWorld,
	}
}

// enumSchema infers a tool's input schema and pins enum values onto the named
// properties. The jsonschema struct tag carries only a description, so
// amending the inferred schema is the only way to publish an enum; a bad
// property name here is a programming error and panics at server
// construction, which every MCP test exercises.
func enumSchema[In any](enums map[string][]any) *jsonschema.Schema {
	schema, err := jsonschema.For[In](nil)
	if err != nil {
		panic(fmt.Sprintf("infer mcp input schema: %v", err))
	}
	for name, values := range enums {
		prop, ok := schema.Properties[name]
		if !ok {
			panic("enum on unknown property " + name)
		}
		prop.Enum = values
	}
	return schema
}

// mcpError prefixes the error class onto the message, so an agent reading a
// tool failure can tell a bad reference from a conflict without parsing prose.
// An internal failure is logged here and reported without its detail, as
// storeErrorBody does for REST.
func mcpError(err error) error {
	if err == nil {
		return nil
	}
	_, code := classify(err)
	if code == codeInternal {
		log.Printf("mcp: internal error: %v", err)
		return fmt.Errorf("[%s] internal error", code)
	}
	return fmt.Errorf("[%s] %s", code, err.Error())
}

type mcpListIssuesIn struct {
	Statuses       []string `json:"statuses,omitempty" jsonschema:"status names to include, e.g. Todo or In Progress; any match"`
	StatusTypes    []string `json:"status_types,omitempty" jsonschema:"status types to include: triage, backlog, unstarted, started, completed, canceled; any match"`
	Project        string   `json:"project,omitempty" jsonschema:"project slug"`
	Labels         []string `json:"labels,omitempty" jsonschema:"label names the issue must all carry"`
	ExcludeLabels  []string `json:"exclude_labels,omitempty" jsonschema:"label names that exclude an issue"`
	Parent         string   `json:"parent,omitempty" jsonschema:"parent issue key"`
	Assignee       string   `json:"assignee,omitempty" jsonschema:"assignee name"`
	Milestone      string   `json:"milestone,omitempty" jsonschema:"milestone name"`
	Query          string   `json:"query,omitempty" jsonschema:"substring search over key, title, description and comment bodies"`
	Priorities     []int    `json:"priorities,omitempty" jsonschema:"priorities to include, 0-4; any match"`
	CreatedBy      string   `json:"created_by,omitempty" jsonschema:"only issues created by this actor"`
	View           string   `json:"view,omitempty" jsonschema:"name of a saved view whose filter applies underneath; any field given here narrows or re-sorts it"`
	UpdatedSince   string   `json:"updated_since,omitempty" jsonschema:"only issues updated at or after this RFC3339 timestamp"`
	CompletedSince string   `json:"completed_since,omitempty" jsonschema:"only issues completed at or after this RFC3339 timestamp"`
	Archived       string   `json:"archived,omitempty" jsonschema:"archived issues: empty excludes them, true includes them, only returns just them"`
	OrderBy        string   `json:"order_by,omitempty" jsonschema:"sort order: updated (newest first, the default), created (oldest first) or priority"`
	Limit          int      `json:"limit,omitempty" jsonschema:"maximum results, default 100, capped at 500"`
	Offset         int      `json:"offset,omitempty" jsonschema:"skip this many results; pass the previous page's next_offset to read the next one"`
}

type mcpIssuesOut struct {
	Issues []store.Issue `json:"issues"`
	// NextOffset is the offset to ask for next, and null when this page was
	// the last, as in the REST envelope.
	NextOffset *int `json:"next_offset"`
}

type mcpGetIssueIn struct {
	Key string `json:"key" jsonschema:"issue key, e.g. TSK-42"`
}

type mcpIssueDetailOut struct {
	Issue     store.Issue      `json:"issue"`
	Comments  []store.Comment  `json:"comments"`
	Relations []store.Relation `json:"relations"`
}

type mcpSaveIssueIn struct {
	Mode               string    `json:"mode" jsonschema:"create a new issue or update an existing one: create requires title and rejects key, update requires key"`
	Key                string    `json:"key,omitempty" jsonschema:"issue key to update; required with mode update, rejected with mode create"`
	Title              *string   `json:"title,omitempty" jsonschema:"issue title; required with mode create"`
	Description        *string   `json:"description,omitempty" jsonschema:"issue description in markdown; on update it needs replace_description, because descriptions are append-only"`
	AppendDescription  string    `json:"append_description,omitempty" jsonschema:"text to add to the end of the description, the safe way to add to another agent's notes; it is written together with the other fields of the update or not at all"`
	ReplaceDescription bool      `json:"replace_description,omitempty" jsonschema:"allow description to overwrite an existing description instead of appending; admin tokens only"`
	Status             *string   `json:"status,omitempty" jsonschema:"a status name; list_statuses gives the set"`
	Priority           *int      `json:"priority,omitempty" jsonschema:"priority 0-4: 0 none, 1 urgent, 2 high, 3 medium, 4 low"`
	Project            *string   `json:"project,omitempty" jsonschema:"project slug; empty string clears"`
	Parent             *string   `json:"parent,omitempty" jsonschema:"parent issue key; empty string clears"`
	Assignee           *string   `json:"assignee,omitempty" jsonschema:"assignee name (person or agent); empty string clears"`
	Milestone          *string   `json:"milestone,omitempty" jsonschema:"milestone name within the issue's project; empty string clears"`
	DueDate            *string   `json:"due_date,omitempty" jsonschema:"due date YYYY-MM-DD; empty string clears"`
	Labels             *[]string `json:"labels,omitempty" jsonschema:"replaces the whole label set; an empty array needs clear_labels, and every name must already exist"`
	ClearLabels        bool      `json:"clear_labels,omitempty" jsonschema:"confirm that an empty labels array really means remove every label"`
	AddLabels          []string  `json:"add_labels,omitempty" jsonschema:"label names to add, which cannot be combined with labels"`
	RemoveLabels       []string  `json:"remove_labels,omitempty" jsonschema:"label names to remove, which cannot be combined with labels"`
	ExpectedVersion    *int64    `json:"expected_version,omitempty" jsonschema:"fail with a version conflict unless the issue is still at this version"`
	IdempotencyKey     string    `json:"idempotency_key,omitempty" jsonschema:"on create, a repeat with the same key returns the original issue instead of a duplicate; on update, a repeat with the same key changes nothing and returns the issue as it stands"`
	Archived           *bool     `json:"archived,omitempty" jsonschema:"archive or unarchive the issue"`
	Actor              string    `json:"actor,omitempty" jsonschema:"actor recorded on the audit trail; defaults to the API token's name"`
}

type mcpAddCommentIn struct {
	Key            string `json:"key" jsonschema:"issue key to comment on"`
	Body           string `json:"body" jsonschema:"comment body in markdown"`
	ParentID       int64  `json:"parent_id,omitempty" jsonschema:"id of a comment on the same issue, to reply in a thread"`
	IdempotencyKey string `json:"idempotency_key,omitempty" jsonschema:"a repeat with the same key returns the original comment instead of a duplicate"`
	Actor          string `json:"actor,omitempty" jsonschema:"actor recorded on the comment; defaults to the API token's name"`
}

type mcpListProjectsIn struct {
	IncludeArchived bool `json:"include_archived,omitempty" jsonschema:"include archived projects"`
}

type mcpProjectsOut struct {
	Projects []store.Project `json:"projects"`
}

type mcpSaveProjectIn struct {
	Slug         string    `json:"slug,omitempty" jsonschema:"project slug to update; omit to create a new project"`
	Name         *string   `json:"name,omitempty" jsonschema:"project name; required when creating"`
	Description  *string   `json:"description,omitempty" jsonschema:"project description in markdown"`
	Status       *string   `json:"status,omitempty" jsonschema:"project status: backlog, planned, started, paused, completed or canceled"`
	StartDate    *string   `json:"start_date,omitempty" jsonschema:"start date YYYY-MM-DD; empty string clears"`
	TargetDate   *string   `json:"target_date,omitempty" jsonschema:"target date YYYY-MM-DD; empty string clears"`
	Labels       *[]string `json:"labels,omitempty" jsonschema:"replaces the whole label set; an empty array needs clear_labels, and every name must already exist"`
	ClearLabels  bool      `json:"clear_labels,omitempty" jsonschema:"confirm that an empty labels array really means remove every label"`
	AddLabels    []string  `json:"add_labels,omitempty" jsonschema:"label names to add, which cannot be combined with labels"`
	RemoveLabels []string  `json:"remove_labels,omitempty" jsonschema:"label names to remove, which cannot be combined with labels"`
	Archived     *bool     `json:"archived,omitempty" jsonschema:"archive or unarchive the project"`
	Actor        string    `json:"actor,omitempty" jsonschema:"actor recorded on the audit trail; defaults to the API token's name"`
}

type mcpLabelsOut struct {
	Labels []store.Label `json:"labels"`
}

type mcpStatusesOut struct {
	Statuses []store.Status `json:"statuses"`
}

type mcpListMilestonesIn struct {
	Project         string `json:"project,omitempty" jsonschema:"filter by project slug"`
	IncludeArchived bool   `json:"include_archived,omitempty" jsonschema:"include archived milestones"`
}

type mcpMilestonesOut struct {
	Milestones []store.Milestone `json:"milestones"`
}

type mcpSaveMilestoneIn struct {
	ID          int64   `json:"id,omitempty" jsonschema:"milestone id to update; omit to create a new milestone"`
	Project     string  `json:"project,omitempty" jsonschema:"project slug the milestone belongs to; required when creating"`
	Name        *string `json:"name,omitempty" jsonschema:"milestone name; required when creating"`
	Description *string `json:"description,omitempty" jsonschema:"milestone description"`
	TargetDate  *string `json:"target_date,omitempty" jsonschema:"target date YYYY-MM-DD; empty string clears"`
	Archived    *bool   `json:"archived,omitempty" jsonschema:"archive or unarchive the milestone"`
	Actor       string  `json:"actor,omitempty" jsonschema:"actor recorded on the audit trail; defaults to the API token's name"`
}

type mcpSaveRelationIn struct {
	Key     string `json:"key" jsonschema:"issue key the relation starts from"`
	Related string `json:"related" jsonschema:"issue key the relation points at"`
	Type    string `json:"type" jsonschema:"relation type: blocks, relates or duplicate"`
	Remove  bool   `json:"remove,omitempty" jsonschema:"remove this relation instead of adding it"`
	Actor   string `json:"actor,omitempty" jsonschema:"actor recorded on the audit trail; defaults to the API token's name"`
}

type mcpRelationsOut struct {
	Relations []store.Relation `json:"relations"`
	// Removed answers a removal only: false says there was no such relation,
	// which is still a success because removal is idempotent.
	Removed *bool `json:"removed,omitempty"`
}

type mcpListViewsIn struct {
	IncludeArchived bool `json:"include_archived,omitempty" jsonschema:"include archived views"`
}

type mcpViewsOut struct {
	Views []store.View `json:"views"`
}

type mcpSaveViewIn struct {
	Mode         string               `json:"mode" jsonschema:"create a new view or update an existing one; both need name"`
	Name         string               `json:"name" jsonschema:"view name, unique among live views, case-insensitively"`
	Rename       *string              `json:"rename,omitempty" jsonschema:"on update, the new name"`
	Description  *string              `json:"description,omitempty" jsonschema:"what the view is for"`
	Filter       *store.ViewFilter    `json:"filter,omitempty" jsonschema:"the issue filter: statuses, status_types, project, labels, exclude_labels, assignee, milestone, priorities, updated_within (7d, 48h), created_by, query, order_by; required on create, replaced whole on update"`
	QuickActions *[]store.QuickAction `json:"quick_actions,omitempty" jsonschema:"one-click patches offered on every row of the view, each a name plus status, priority, add_labels or remove_labels; up to 4, replaced whole on update"`
	Shared       *bool                `json:"shared,omitempty" jsonschema:"visible to every token (the default) or only to the owner and admins"`
	Archived     *bool                `json:"archived,omitempty" jsonschema:"on update, archive the view (frees its name) or restore it"`
	Actor        string               `json:"actor,omitempty" jsonschema:"actor recorded on the audit trail; defaults to the API token's name"`
}

type mcpListActivityIn struct {
	Since   string   `json:"since,omitempty" jsonschema:"only events at or after this RFC3339 timestamp"`
	AfterID int64    `json:"after_id,omitempty" jsonschema:"only events with an id above this, the cursor for paging forward"`
	Entity  string   `json:"entity,omitempty" jsonschema:"restrict to one entity kind: issue, project, milestone, label, token, setting or view"`
	Keys    []string `json:"keys,omitempty" jsonschema:"issue keys whose events to read, up to 100, so several issues' histories come back in one call"`
	Limit   int      `json:"limit,omitempty" jsonschema:"maximum events, default 100, capped at 1000"`
}

type mcpActivityOut struct {
	Events []mcpEvent `json:"events"`
}

// mcpEvent restates store.Event with its before and after states as free-form
// JSON. The store carries them as json.RawMessage, whose Go type is a byte
// slice, and the schema inference would publish that as an array of numbers.
type mcpEvent struct {
	ID        int64  `json:"id"`
	Entity    string `json:"entity"`
	EntityID  int64  `json:"entity_id"`
	EntityKey string `json:"entity_key,omitempty"`
	Actor     string `json:"actor,omitempty"`
	Action    string `json:"action"`
	Before    any    `json:"before,omitempty"`
	After     any    `json:"after,omitempty"`
	CreatedAt string `json:"created_at"`
}

func toMCPEvents(events []store.Event) ([]mcpEvent, error) {
	out := make([]mcpEvent, 0, len(events))
	for _, e := range events {
		m := mcpEvent{
			ID: e.ID, Entity: e.Entity, EntityID: e.EntityID, EntityKey: e.EntityKey,
			Actor: e.Actor, Action: e.Action, CreatedAt: e.CreatedAt,
		}
		for _, conv := range []struct {
			raw json.RawMessage
			dst *any
		}{{e.Before, &m.Before}, {e.After, &m.After}} {
			if len(conv.raw) == 0 {
				continue
			}
			if err := json.Unmarshal(conv.raw, conv.dst); err != nil {
				return nil, err
			}
		}
		out = append(out, m)
	}
	return out, nil
}

// newMCPServer builds the tool set for one caller. addTool leaves out every
// tool the caller's role may not use, so a read-only token is offered the
// read tools and nothing else.
func (s *Server) newMCPServer(tokenActor, role string) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "trackd", Title: "trackd", Version: s.version}, nil)
	resolve := func(explicit string) (string, error) {
		return s.resolveActor(tokenActor, role, explicit)
	}

	addTool(srv, role, actRead, &mcp.Tool{
		Name:        "list_issues",
		Annotations: readOnlyTool(),
		Description: "List issues filtered by any combination of status names, status types (triage, backlog, unstarted, started, completed, canceled), project, labels, parent, assignee, milestone, priorities, creator, text query and timestamps, ordered by updated, created or priority; or pass view to start from a saved view's filter. A full page carries next_offset: pass it as offset to read the next page; null means there are no more.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in mcpListIssuesIn) (*mcp.CallToolResult, mcpIssuesOut, error) {
		filter, err := s.applyView(in.View, tokenActor, role, store.IssueFilter{
			Statuses:       in.Statuses,
			StatusTypes:    in.StatusTypes,
			Project:        in.Project,
			Labels:         in.Labels,
			ExcludeLabels:  in.ExcludeLabels,
			Parent:         in.Parent,
			Assignee:       in.Assignee,
			Milestone:      in.Milestone,
			Query:          in.Query,
			Priorities:     in.Priorities,
			CreatedBy:      in.CreatedBy,
			UpdatedSince:   in.UpdatedSince,
			CompletedSince: in.CompletedSince,
			Archived:       in.Archived,
			OrderBy:        in.OrderBy,
			Limit:          in.Limit,
			Offset:         in.Offset,
		})
		if err != nil {
			return nil, mcpIssuesOut{}, mcpError(err)
		}
		issues, err := s.store.ListIssues(filter)
		if err != nil {
			return nil, mcpIssuesOut{}, mcpError(err)
		}
		return nil, mcpIssuesOut{Issues: issues, NextOffset: nextOffset(filter, len(issues))}, nil
	})

	addTool(srv, role, actRead, &mcp.Tool{
		Name:        "get_issue",
		Annotations: readOnlyTool(),
		Description: "Get one issue by key together with its comments and its relations.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in mcpGetIssueIn) (*mcp.CallToolResult, mcpIssueDetailOut, error) {
		var out mcpIssueDetailOut
		issue, err := s.store.GetIssue(in.Key)
		if err != nil {
			return nil, out, mcpError(err)
		}
		comments, err := s.store.ListComments(in.Key)
		if err != nil {
			return nil, out, mcpError(err)
		}
		relations, err := s.store.ListRelations(in.Key)
		if err != nil {
			return nil, out, mcpError(err)
		}
		if comments == nil {
			comments = []store.Comment{}
		}
		if relations == nil {
			relations = []store.Relation{}
		}
		return nil, mcpIssueDetailOut{Issue: *issue, Comments: comments, Relations: relations}, nil
	})

	addTool(srv, role, actWrite, &mcp.Tool{
		Name: "save_issue",
		// Not idempotent: a create or an append_description without an
		// idempotency key adds each time it is called.
		Annotations: writeTool(false),
		Description: "Create an issue with mode create (title required, key rejected) or change one with mode update (key required); only the fields you pass change, descriptions are append-only unless replace_description is set (which needs an admin token), and every label name must already exist.",
		InputSchema: enumSchema[mcpSaveIssueIn](map[string][]any{"mode": {"create", "update"}}),
	}, func(ctx context.Context, req *mcp.CallToolRequest, in mcpSaveIssueIn) (*mcp.CallToolResult, store.Issue, error) {
		act, err := resolve(in.Actor)
		if err != nil {
			return nil, store.Issue{}, mcpError(err)
		}
		labels, err := mcpLabels(in.Labels, in.ClearLabels)
		if err != nil {
			return nil, store.Issue{}, mcpError(err)
		}
		switch in.Mode {
		case "create":
			if in.Key != "" {
				return nil, store.Issue{}, mcpError(errors.New("mode create does not take a key"))
			}
			if in.AppendDescription != "" {
				return nil, store.Issue{}, mcpError(errors.New("mode create takes description, not append_description"))
			}
			createLabels, err := s.agentLabel(tokenActor, role, sliceOr(labels))
			if err != nil {
				return nil, store.Issue{}, mcpError(err)
			}
			issue, _, err := s.store.CreateIssue(store.IssueInput{
				Title:          strOr(in.Title),
				Description:    strOr(in.Description),
				Status:         strOr(in.Status),
				Priority:       intOr(in.Priority),
				Project:        strOr(in.Project),
				Parent:         strOr(in.Parent),
				Assignee:       strOr(in.Assignee),
				Milestone:      strOr(in.Milestone),
				DueDate:        strOr(in.DueDate),
				Labels:         createLabels,
				IdempotencyKey: in.IdempotencyKey,
			}, act)
			if err != nil {
				return nil, store.Issue{}, mcpError(err)
			}
			return nil, *issue, nil
		case "update":
			if in.Key == "" {
				return nil, store.Issue{}, mcpError(errors.New("mode update needs a key"))
			}
			if in.ReplaceDescription {
				if err := permit(role, actReplaceDescription); err != nil {
					return nil, store.Issue{}, mcpError(err)
				}
			}
			// The append travels in the patch, so it and the other fields
			// are one transaction under one expected_version.
			patch := store.IssuePatch{
				Title:              in.Title,
				Description:        in.Description,
				ReplaceDescription: in.ReplaceDescription,
				Status:             in.Status,
				Priority:           in.Priority,
				Project:            in.Project,
				Parent:             in.Parent,
				Assignee:           in.Assignee,
				Milestone:          in.Milestone,
				DueDate:            in.DueDate,
				Labels:             labels,
				AddLabels:          in.AddLabels,
				RemoveLabels:       in.RemoveLabels,
				ExpectedVersion:    in.ExpectedVersion,
				Archived:           in.Archived,
				Append:             in.AppendDescription,
				IdempotencyKey:     in.IdempotencyKey,
			}
			if mcpPatchEmpty(patch) {
				return nil, store.Issue{}, mcpError(errors.New("nothing to update: pass at least one field"))
			}
			updated, err := s.store.UpdateIssue(in.Key, patch, act)
			if err != nil {
				return nil, store.Issue{}, mcpError(err)
			}
			return nil, *updated, nil
		default:
			return nil, store.Issue{}, mcpError(fmt.Errorf("mode must be create or update, got %q", in.Mode))
		}
	})

	addTool(srv, role, actWrite, &mcp.Tool{
		Name: "add_comment",
		// A repeat without an idempotency key adds a second comment, so this
		// one is honestly not idempotent.
		Annotations: writeTool(false),
		Description: "Add a comment to an issue, optionally as a reply to another comment on the same issue.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in mcpAddCommentIn) (*mcp.CallToolResult, store.Comment, error) {
		act, err := resolve(in.Actor)
		if err != nil {
			return nil, store.Comment{}, mcpError(err)
		}
		comment, _, err := s.store.AddComment(in.Key, store.CommentInput{
			Body:           in.Body,
			ParentID:       in.ParentID,
			IdempotencyKey: in.IdempotencyKey,
		}, act)
		if err != nil {
			return nil, store.Comment{}, mcpError(err)
		}
		return nil, *comment, nil
	})

	addTool(srv, role, actRead, &mcp.Tool{
		Name:        "list_projects",
		Annotations: readOnlyTool(),
		Description: "List projects with their status, labels and dates, optionally including archived ones.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in mcpListProjectsIn) (*mcp.CallToolResult, mcpProjectsOut, error) {
		projects, err := s.store.ListProjects(in.IncludeArchived)
		if err != nil {
			return nil, mcpProjectsOut{}, mcpError(err)
		}
		if projects == nil {
			projects = []store.Project{}
		}
		return nil, mcpProjectsOut{Projects: projects}, nil
	})

	addTool(srv, role, actWrite, &mcp.Tool{
		Name:        "save_project",
		Annotations: writeTool(true),
		Description: "Create a project (omit slug, pass name) or change one (pass slug), where status is one of backlog, planned, started, paused, completed or canceled and only the fields you pass change.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in mcpSaveProjectIn) (*mcp.CallToolResult, store.Project, error) {
		act, err := resolve(in.Actor)
		if err != nil {
			return nil, store.Project{}, mcpError(err)
		}
		labels, err := mcpLabels(in.Labels, in.ClearLabels)
		if err != nil {
			return nil, store.Project{}, mcpError(err)
		}
		if in.Slug == "" {
			project, err := s.store.CreateProject(store.ProjectInput{
				Name:        strOr(in.Name),
				Description: strOr(in.Description),
				Status:      strOr(in.Status),
				StartDate:   strOr(in.StartDate),
				TargetDate:  strOr(in.TargetDate),
				Labels:      sliceOr(labels),
			}, act)
			if err != nil {
				return nil, store.Project{}, mcpError(err)
			}
			return nil, *project, nil
		}
		project, err := s.store.UpdateProject(in.Slug, store.ProjectPatch{
			Name:         in.Name,
			Description:  in.Description,
			Status:       in.Status,
			StartDate:    in.StartDate,
			TargetDate:   in.TargetDate,
			Labels:       labels,
			AddLabels:    in.AddLabels,
			RemoveLabels: in.RemoveLabels,
			Archived:     in.Archived,
		}, act)
		if err != nil {
			return nil, store.Project{}, mcpError(err)
		}
		return nil, *project, nil
	})

	addTool(srv, role, actRead, &mcp.Tool{
		Name:        "list_milestones",
		Annotations: readOnlyTool(),
		Description: "List milestones with their target dates, optionally narrowed to one project or including archived ones.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in mcpListMilestonesIn) (*mcp.CallToolResult, mcpMilestonesOut, error) {
		milestones, err := s.store.ListMilestones(in.Project, in.IncludeArchived)
		if err != nil {
			return nil, mcpMilestonesOut{}, mcpError(err)
		}
		if milestones == nil {
			milestones = []store.Milestone{}
		}
		return nil, mcpMilestonesOut{Milestones: milestones}, nil
	})

	addTool(srv, role, actWrite, &mcp.Tool{
		Name:        "save_milestone",
		Annotations: writeTool(true),
		Description: "Create a milestone (omit id, pass project and name) or change one (pass id), where only the fields you pass change.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in mcpSaveMilestoneIn) (*mcp.CallToolResult, store.Milestone, error) {
		act, err := resolve(in.Actor)
		if err != nil {
			return nil, store.Milestone{}, mcpError(err)
		}
		if in.ID == 0 {
			milestone, err := s.store.CreateMilestone(store.MilestoneInput{
				Project:     in.Project,
				Name:        strOr(in.Name),
				Description: strOr(in.Description),
				TargetDate:  strOr(in.TargetDate),
			}, act)
			if err != nil {
				return nil, store.Milestone{}, mcpError(err)
			}
			return nil, *milestone, nil
		}
		milestone, err := s.store.UpdateMilestone(in.ID, store.MilestonePatch{
			Name:        in.Name,
			Description: in.Description,
			TargetDate:  in.TargetDate,
			Archived:    in.Archived,
		}, act)
		if err != nil {
			return nil, store.Milestone{}, mcpError(err)
		}
		return nil, *milestone, nil
	})

	addTool(srv, role, actWrite, &mcp.Tool{
		Name:        "save_relation",
		Annotations: writeTool(true),
		Description: "Link two issues with a relation of type blocks, relates or duplicate, or unlink them by passing remove. Unlinking is idempotent: removed reports whether there was a relation there.",
		InputSchema: enumSchema[mcpSaveRelationIn](map[string][]any{"type": {"blocks", "relates", "duplicate"}}),
	}, func(ctx context.Context, req *mcp.CallToolRequest, in mcpSaveRelationIn) (*mcp.CallToolResult, mcpRelationsOut, error) {
		act, err := resolve(in.Actor)
		if err != nil {
			return nil, mcpRelationsOut{}, mcpError(err)
		}
		var removed *bool
		if in.Remove {
			var gone bool
			gone, err = s.store.RemoveRelation(in.Key, in.Related, in.Type, act)
			removed = &gone
		} else {
			err = s.store.AddRelation(in.Key, in.Related, in.Type, act)
		}
		if err != nil {
			return nil, mcpRelationsOut{}, mcpError(err)
		}
		relations, err := s.store.ListRelations(in.Key)
		if err != nil {
			return nil, mcpRelationsOut{}, mcpError(err)
		}
		if relations == nil {
			relations = []store.Relation{}
		}
		return nil, mcpRelationsOut{Relations: relations, Removed: removed}, nil
	})

	addTool(srv, role, actRead, &mcp.Tool{
		Name:        "list_labels",
		Annotations: readOnlyTool(),
		Description: "List every label that exists, which is the set an issue or project write may draw on.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, mcpLabelsOut, error) {
		labels, err := s.store.ListLabels()
		if err != nil {
			return nil, mcpLabelsOut{}, mcpError(err)
		}
		if labels == nil {
			labels = []store.Label{}
		}
		return nil, mcpLabelsOut{Labels: labels}, nil
	})

	addTool(srv, role, actRead, &mcp.Tool{
		Name:        "list_statuses",
		Annotations: readOnlyTool(),
		Description: "List the workflow statuses in board order with the type of each: triage, backlog, unstarted, started, completed or canceled.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, mcpStatusesOut, error) {
		statuses, err := s.store.ListStatuses()
		if err != nil {
			return nil, mcpStatusesOut{}, mcpError(err)
		}
		if statuses == nil {
			statuses = []store.Status{}
		}
		return nil, mcpStatusesOut{Statuses: statuses}, nil
	})

	addTool(srv, role, actRead, &mcp.Tool{
		Name:        "list_views",
		Annotations: readOnlyTool(),
		Description: "List the saved views this token may open: every shared view plus its own private ones. Pass a view's name to list_issues to apply it.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in mcpListViewsIn) (*mcp.CallToolResult, mcpViewsOut, error) {
		views, err := s.store.ListViews(tokenActor, role == roleAdmin, in.IncludeArchived)
		if err != nil {
			return nil, mcpViewsOut{}, mcpError(err)
		}
		return nil, mcpViewsOut{Views: views}, nil
	})

	addTool(srv, role, actWrite, &mcp.Tool{
		Name:        "save_view",
		Annotations: writeTool(true),
		Description: "Create a saved view with mode create (name and filter required) or change one with mode update (name required; filter and quick_actions are replaced whole; only the owner or an admin may change a view). A view is a named issue filter anyone can open by name, with optional quick actions offered on each of its rows in the web board.",
		InputSchema: enumSchema[mcpSaveViewIn](map[string][]any{"mode": {"create", "update"}}),
	}, func(ctx context.Context, req *mcp.CallToolRequest, in mcpSaveViewIn) (*mcp.CallToolResult, store.View, error) {
		act, err := resolve(in.Actor)
		if err != nil {
			return nil, store.View{}, mcpError(err)
		}
		switch in.Mode {
		case "create":
			if in.Filter == nil {
				return nil, store.View{}, mcpError(fmt.Errorf("mode create needs a filter: %w", store.ErrInvalidRef))
			}
			view, err := s.store.CreateView(store.ViewInput{
				Name:         in.Name,
				Description:  strOr(in.Description),
				Filter:       *in.Filter,
				QuickActions: sliceOrQuick(in.QuickActions),
				Shared:       in.Shared,
			}, act)
			if err != nil {
				return nil, store.View{}, mcpError(err)
			}
			return nil, *view, nil
		case "update":
			view, err := s.visibleView(in.Name, tokenActor, role)
			if err != nil {
				return nil, store.View{}, mcpError(err)
			}
			if !canEditView(view, tokenActor, role) {
				return nil, store.View{}, mcpError(errViewOwner)
			}
			if in.Rename == nil && in.Description == nil && in.Filter == nil && in.QuickActions == nil && in.Shared == nil && in.Archived == nil {
				return nil, store.View{}, mcpError(errors.New("nothing to update: pass at least one field"))
			}
			updated, err := s.store.UpdateView(view.Name, store.ViewPatch{
				Name:         in.Rename,
				Description:  in.Description,
				Filter:       in.Filter,
				QuickActions: in.QuickActions,
				Shared:       in.Shared,
				Archived:     in.Archived,
			}, act)
			if err != nil {
				return nil, store.View{}, mcpError(err)
			}
			return nil, *updated, nil
		default:
			return nil, store.View{}, mcpError(fmt.Errorf("mode must be create or update, got %q", in.Mode))
		}
	})

	addTool(srv, role, actRead, &mcp.Tool{
		Name:        "list_activity",
		Annotations: readOnlyTool(),
		Description: "Read the audit feed oldest first, filtered by timestamp, entity kind (issue, project, milestone, label, token, setting, view), issue keys or an after_id cursor, so a caller can page forward without missing an event.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in mcpListActivityIn) (*mcp.CallToolResult, mcpActivityOut, error) {
		events, err := s.store.ListAllEvents(store.EventFilter{
			Since:     in.Since,
			AfterID:   in.AfterID,
			Entity:    in.Entity,
			IssueKeys: in.Keys,
			Limit:     in.Limit,
			Viewer:    tokenActor,
			AllViews:  role == roleAdmin,
		})
		if err != nil {
			return nil, mcpActivityOut{}, mcpError(err)
		}
		out, err := toMCPEvents(events)
		if err != nil {
			return nil, mcpActivityOut{}, mcpError(err)
		}
		return nil, mcpActivityOut{Events: out}, nil
	})

	return srv
}

// mcpLabels guards the one destructive thing a label field can do. An omitted
// labels field leaves the set alone; an empty array would silently strip every
// label, so it only counts when the caller says it meant it.
func mcpLabels(labels *[]string, clear bool) (*[]string, error) {
	if labels == nil {
		return nil, nil
	}
	if len(*labels) == 0 && !clear {
		return nil, errors.New("labels: an empty array removes every label; pass clear_labels true to confirm")
	}
	return labels, nil
}

// mcpPatchEmpty reports whether an update would change nothing, which is worth
// saying out loud rather than recording an audit event for a no-op.
func mcpPatchEmpty(p store.IssuePatch) bool {
	return p.Title == nil && p.Description == nil && p.Status == nil && p.Priority == nil &&
		p.Project == nil && p.Parent == nil && p.Assignee == nil && p.Milestone == nil &&
		p.DueDate == nil && p.Labels == nil && p.Archived == nil &&
		len(p.AddLabels) == 0 && len(p.RemoveLabels) == 0 && p.Append == ""
}

func strOr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func intOr(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

func sliceOrQuick(p *[]store.QuickAction) []store.QuickAction {
	if p == nil {
		return nil
	}
	return *p
}

func sliceOr(p *[]string) []string {
	if p == nil {
		return nil
	}
	return *p
}
