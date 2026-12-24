// Package server exposes the store over HTTP: a bearer-token-authenticated
// JSON API under /api/v1, an unauthenticated /healthz, an MCP endpoint, a
// web UI (the board, saved views and an issue page; its writes go through
// the store like the API's), and the background backup and integrity
// checkers.
package server

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"modernc.org/sqlite"

	"github.com/mikedclarke/trackd/internal/store"
)

// Timeouts the API expects on the http.Server that wraps Handler. They live
// here so the transport settings travel with the handler they protect; main
// owns the http.Server and wires them.
const (
	// ReadTimeout bounds a whole request, body included, so a body sent a
	// byte at a time cannot hold a connection open forever.
	ReadTimeout    = 30 * time.Second
	WriteTimeout   = 60 * time.Second
	IdleTimeout    = 120 * time.Second
	ShutdownBudget = 10 * time.Second
)

// schemaVersion is the store's migration count, reported by /healthz so a
// client can tell which contract it is talking to. It is derived from the
// embedded migrations, so adding one bumps it with no hand edit here.
var schemaVersion = store.SchemaVersion()

// healthCheckEvery is how often the background checker runs PRAGMA
// quick_check. Cheap on a database this size, and rare enough that a wedged
// filesystem shows up in /healthz within ten minutes rather than never.
const healthCheckEvery = 10 * time.Minute

// defaultBackupEvery is the fallback when the configured interval is zero or
// negative: a mistyped flag must not mean "back up in a tight loop".
const defaultBackupEvery = 24 * time.Hour

type Server struct {
	store   *store.Store
	version string

	mu            sync.Mutex
	lastBackup    backupStatus
	integrity     integrityStatus
	backupDir     string
	backupEvery   time.Duration
	healthRunning bool
}

type backupStatus struct {
	At    time.Time
	Error string
}

type integrityStatus struct {
	At time.Time
	OK bool
}

func New(st *store.Store, version string) *Server {
	return &Server{store: st, version: version}
}

func (s *Server) Handler() http.Handler {
	api := http.NewServeMux()
	for _, rt := range s.apiRoutes() {
		api.HandleFunc(rt.pattern, allow(rt.action, rt.handler))
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	// Browsers ask for /favicon.ico on every board visit; answer once with No
	// Content so it does not fill the request log with 404s.
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.Handle("/api/", s.auth(api))
	// The endpoint itself is open to every role; newMCPServer decides which
	// tools the caller's role is given.
	mux.Handle("/mcp", s.auth(s.mcpHandler()))
	crossSite := s.crossSiteGuard()
	for _, rt := range s.uiRoutes() {
		page := s.uiAuth(uiAllow(rt.action, rt.handler))
		if strings.HasPrefix(rt.pattern, "POST ") {
			page = crossSite(page)
		}
		mux.HandleFunc(rt.pattern, page)
	}
	// Signing in and out, and the stylesheet, come before any token is known.
	mux.HandleFunc("GET /ui/login", s.uiLoginForm)
	mux.HandleFunc("POST /ui/login", crossSite(s.uiLoginSubmit))
	mux.HandleFunc("GET /ui/logout", s.uiLogout)
	mux.HandleFunc("GET /ui/static/style.css", s.uiStyle)

	// The integrity checker is half of the health contract, so it starts with
	// the handler rather than waiting for a caller to remember it.
	if s.healthStart() {
		s.checkIntegrity()
		go s.tickHealth(context.Background())
	}
	return logRequests(jsonMuxErrors(http.MaxBytesHandler(mux, maxRequestBody)))
}

// apiRoutes is every REST route with the action it performs. A route is
// reachable only through this list, so none can be added without saying what
// a role needs to use it.
func (s *Server) apiRoutes() []route {
	return []route{
		{"GET /api/v1/issues", actRead, s.handleListIssues},
		{"POST /api/v1/issues", actWrite, s.handleCreateIssue},
		{"PATCH /api/v1/issues", actWrite, s.handleBatchPatchIssues},
		{"GET /api/v1/issues/{key}", actRead, s.handleGetIssue},
		{"PATCH /api/v1/issues/{key}", actWrite, s.handlePatchIssue},
		{"POST /api/v1/issues/{key}/description", actWrite, s.handleAppendDescription},
		{"GET /api/v1/issues/{key}/comments", actRead, s.handleListComments},
		{"POST /api/v1/issues/{key}/comments", actWrite, s.handleAddComment},
		{"PATCH /api/v1/comments/{id}", actWrite, s.handlePatchComment},
		{"GET /api/v1/issues/{key}/relations", actRead, s.handleListRelations},
		{"POST /api/v1/issues/{key}/relations", actWrite, s.handleSetRelation},
		{"GET /api/v1/issues/{key}/events", actRead, s.handleListIssueEvents},
		{"GET /api/v1/events", actRead, s.handleListEvents},
		{"GET /api/v1/projects", actRead, s.handleListProjects},
		{"POST /api/v1/projects", actWrite, s.handleCreateProject},
		{"GET /api/v1/projects/{slug}", actRead, s.handleGetProject},
		{"PATCH /api/v1/projects/{slug}", actWrite, s.handlePatchProject},
		{"GET /api/v1/projects/{slug}/events", actRead, s.handleListProjectEvents},
		{"GET /api/v1/milestones", actRead, s.handleListMilestones},
		{"POST /api/v1/milestones", actWrite, s.handleCreateMilestone},
		{"GET /api/v1/milestones/{id}", actRead, s.handleGetMilestone},
		{"PATCH /api/v1/milestones/{id}", actWrite, s.handlePatchMilestone},
		{"GET /api/v1/milestones/{id}/events", actRead, s.handleListMilestoneEvents},
		{"GET /api/v1/labels", actRead, s.handleListLabels},
		{"POST /api/v1/labels", actWrite, s.handleEnsureLabel},
		{"GET /api/v1/statuses", actRead, s.handleListStatuses},
		{"GET /api/v1/views", actRead, s.handleListViews},
		{"POST /api/v1/views", actWrite, s.handleCreateView},
		{"GET /api/v1/views/{name}", actRead, s.handleGetView},
		{"PATCH /api/v1/views/{name}", actWrite, s.handlePatchView},
	}
}

// uiRoutes is every signed-in web page and form post. The two pages that only
// hold a form for a change are a write, like the posts they lead to.
func (s *Server) uiRoutes() []route {
	return []route{
		{"GET /{$}", actRead, s.uiBoard},
		{"GET /ui/issue/{key}", actRead, s.uiIssue},
		{"POST /ui/issue/{key}/comments", actWrite, s.uiIssueComment},
		{"POST /ui/issue/{key}/action", actWrite, s.uiIssueAction},
		{"GET /ui/views/new", actWrite, s.uiViewNew},
		{"POST /ui/views", actWrite, s.uiViewCreate},
		{"GET /ui/view/{name}", actRead, s.uiView},
		{"GET /ui/view/{name}/edit", actWrite, s.uiViewEdit},
		{"POST /ui/view/{name}", actWrite, s.uiViewUpdate},
	}
}

// maxRequestBody caps every request body, REST, MCP and web form alike, so no
// route can be the one that forgot.
const maxRequestBody = 1 << 20

type ctxKey int

const (
	tokenKey ctxKey = iota
	requestKey
	// uiActorKey carries the signed-in token's name from uiAuth to the UI
	// handlers, so a comment posted from the board is attributed exactly like
	// one posted over the API.
	uiActorKey
	uiRoleKey
)

// requestInfo carries what the log line needs but only the inner handlers
// know. One request runs on one goroutine, so it needs no lock.
type requestInfo struct{ actor string }

func (s *Server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := r.Header.Get("Authorization")
		plaintext, ok := strings.CutPrefix(header, "Bearer ")
		if !ok || plaintext == "" {
			writeAuthError(w, "missing bearer token")
			return
		}
		token, err := s.store.VerifyToken(plaintext)
		if errors.Is(err, store.ErrInvalidToken) {
			writeAuthError(w, "invalid token")
			return
		}
		if err != nil {
			writeStoreError(w, r, err)
			return
		}
		if info, ok := r.Context().Value(requestKey).(*requestInfo); ok {
			info.actor = token.Name
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), tokenKey, token)))
	})
}

func writeAuthError(w http.ResponseWriter, msg string) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	writeError(w, http.StatusUnauthorized, codeUnauthorized, msg)
}

// tokenRole is the authenticating token's role. Every route that reaches a
// handler sits behind auth, so an absent token is not a caller with fewer
// rights, it is a programming error, and it reads as the least privilege
// there is.
func tokenRole(r *http.Request) string {
	if t, ok := r.Context().Value(tokenKey).(*store.Token); ok {
		return t.Role
	}
	return ""
}

// agentLabel appends the operator-configured agent_label to a create's labels
// when the caller is a non-admin token, so an operator can mark every
// agent-created issue without the agent naming the label itself. It is a no-op
// when the setting is empty or the caller is an admin, and never adds a label a
// caller already passed. The label is created if missing, as a write by the
// calling token, because a create rejects labels that do not already exist.
func (s *Server) agentLabel(actor, role string, labels []string) ([]string, error) {
	name, err := s.store.Setting("agent_label")
	if err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	if name == "" || role == roleAdmin {
		return labels, nil
	}
	label, err := s.store.EnsureLabel(name, "", actor)
	if err != nil {
		return nil, err
	}
	for _, l := range labels {
		if strings.EqualFold(l, label.Name) {
			return labels, nil
		}
	}
	return append(labels, label.Name), nil
}

// tokenName is the authenticating token's name, for the reads and ownership
// checks that go by who is asking.
func tokenName(r *http.Request) string {
	if t, ok := r.Context().Value(tokenKey).(*store.Token); ok {
		return t.Name
	}
	return ""
}

// actor resolves attribution for a REST write; resolveActor holds the rule.
func (s *Server) actor(r *http.Request, explicit string) (string, error) {
	return s.resolveActor(tokenName(r), tokenRole(r), explicit)
}

// maxActorLength caps a name given as actor, in characters, as the store caps
// a label or an assignee.
const maxActorLength = 100

// validActor refuses a name that is too long to be one or that would break the
// line it is printed on.
func validActor(name string) error {
	if n := utf8.RuneCountInString(name); n > maxActorLength {
		return fmt.Errorf("actor is %d characters, over the %d character limit", n, maxActorLength)
	}
	if strings.ContainsFunc(name, unicode.IsControl) {
		return errors.New("actor cannot contain a control character, such as a tab or a line break")
	}
	return nil
}

// resolveActor resolves attribution for a write, REST or MCP: an explicit
// actor in the request wins, otherwise the token's own name is used. With the
// actor_from_token setting on, only an admin token may name someone else. Any
// other token naming another actor is refused rather than quietly rewritten,
// so a caller that expected that name on the record finds out it will not be
// there. Naming itself is always fine, so a script that passes its own name
// keeps working when the setting is turned on.
func (s *Server) resolveActor(name, role, explicit string) (string, error) {
	if explicit == "" || explicit == name {
		return name, nil
	}
	if err := validActor(explicit); err != nil {
		return "", err
	}
	if role == roleAdmin {
		return explicit, nil
	}
	on, err := s.store.Setting("actor_from_token")
	if err != nil {
		return "", err
	}
	if on == "true" {
		return "", errActorNotSelf
	}
	return explicit, nil
}

type healthResponse struct {
	Status    string          `json:"status"`
	Version   string          `json:"version"`
	Schema    int             `json:"schema"`
	Backup    healthBackup    `json:"backup"`
	Integrity healthIntegrity `json:"integrity"`
}

// healthBackup deliberately carries no filesystem path: /healthz is
// unauthenticated, and where the snapshots live is not the public's business.
type healthBackup struct {
	LastAt     string `json:"last_at"`
	AgeSeconds *int   `json:"age_seconds"`
	Error      string `json:"error,omitempty"`
}

type healthIntegrity struct {
	CheckedAt string `json:"checked_at"`
	OK        bool   `json:"ok"`
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	body := healthResponse{Status: "ok", Version: s.version, Schema: schemaVersion}
	degraded := s.store.Ping() != nil

	s.mu.Lock()
	backup, integrity := s.lastBackup, s.integrity
	dir, every := s.backupDir, s.backupEvery
	s.mu.Unlock()

	body.Integrity = healthIntegrity{OK: integrity.OK}
	if !integrity.At.IsZero() {
		body.Integrity.CheckedAt = integrity.At.UTC().Format(time.RFC3339)
	}
	if !integrity.OK {
		degraded = true
	}
	if backup.Error != "" {
		// The error itself can name a folder; RunBackups has logged it.
		body.Backup.Error = "last backup failed; see the server log"
		degraded = true
	}
	if !backup.At.IsZero() {
		age := int(time.Since(backup.At).Seconds())
		body.Backup.LastAt = backup.At.UTC().Format(time.RFC3339)
		body.Backup.AgeSeconds = &age
		// Twice the interval means a tick was missed outright, not that one
		// ran a few seconds late.
		if every > 0 && time.Since(backup.At) > 2*every {
			degraded = true
		}
	}
	// No scheduler at all is the worst backup state there is, so it reads as
	// degraded even though nothing has failed.
	if dir == "" {
		degraded = true
	}

	code := http.StatusOK
	if degraded {
		body.Status = "degraded"
		code = http.StatusServiceUnavailable
	}
	writeJSON(w, code, body)
}

// healthStart reports whether this caller is the one that starts the
// background integrity checker; a second caller is told to stand down.
func (s *Server) healthStart() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.healthRunning {
		return false
	}
	s.healthRunning = true
	return true
}

func (s *Server) tickHealth(ctx context.Context) {
	ticker := time.NewTicker(healthCheckEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.checkIntegrity()
		}
	}
}

func (s *Server) checkIntegrity() {
	err := s.store.QuickCheck()
	s.mu.Lock()
	s.integrity = integrityStatus{At: time.Now(), OK: err == nil}
	s.mu.Unlock()
	if err != nil {
		log.Printf("integrity check failed: %v", err)
	}
}

type BackupConfig struct {
	Dir   string
	Every time.Duration
	Keep  int
	// Timeout bounds each backup run; 0 means a 10 minute default. A run that
	// exceeds it is abandoned and recorded as a failure: it must never block
	// the next run or, via the store, API traffic.
	Timeout time.Duration
}

// RunBackups snapshots the database immediately and then on every tick until
// ctx is canceled. Failures are recorded for /healthz and logged, never fatal.
func (s *Server) RunBackups(ctx context.Context, cfg BackupConfig) {
	every := cfg.Every
	if every <= 0 {
		every = defaultBackupEvery
	}
	// Recorded even when the scheduler is off: /healthz reports "no scheduler"
	// as a degraded state, and it can only know from here.
	s.mu.Lock()
	s.backupDir, s.backupEvery = cfg.Dir, every
	s.mu.Unlock()
	if cfg.Dir == "" {
		return
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	run := func() {
		runCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		path, err := s.store.BackupContext(runCtx, cfg.Dir)
		s.mu.Lock()
		status := backupStatus{At: time.Now()}
		if err != nil {
			// Keep the last successful snapshot's time visible in /healthz
			// alongside the error, so a failing scheduler is diagnosable.
			status = s.lastBackup
			status.Error = err.Error()
		}
		s.lastBackup = status
		s.mu.Unlock()
		if err != nil {
			log.Printf("backup failed: %v", err)
			return
		}
		log.Printf("backup written: %s", path)
		if cfg.Keep > 0 {
			if _, err := store.PruneBackups(cfg.Dir, cfg.Keep); err != nil {
				log.Printf("backup prune failed: %v", err)
			}
		}
		// The snapshot is safe on disk, so this is the quiet moment to fold
		// the write-ahead log back in and shrink it to nothing.
		if err := s.store.Checkpoint(); err != nil {
			log.Printf("%v", err)
		}
	}
	// A service that restarts often must not fill the backup directory with
	// near-identical snapshots, so a recent one stands in for the startup run.
	if age, ok := store.NewestBackupAge(cfg.Dir); ok && age < every/4 {
		s.mu.Lock()
		s.lastBackup = backupStatus{At: time.Now().Add(-age)}
		s.mu.Unlock()
		log.Printf("backup skipped: newest snapshot is %s old", age.Round(time.Second))
		// The interval belongs to the snapshots, not to this process: waiting a
		// full interval after a restart would leave a gap of almost twice the
		// interval and trip a backup-age alarm that has nothing wrong to report.
		timer := time.NewTimer(firstBackupDelay(every, age))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			run()
		}
	} else {
		run()
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}

// firstBackupDelay is how long to wait for the first scheduled run when the
// startup run was skipped: what is left of the interval the existing snapshot
// has already spent. A snapshot older than the interval is due now.
func firstBackupDelay(every, age time.Duration) time.Duration {
	if age >= every {
		return 0
	}
	return every - age
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		info := &requestInfo{}
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r.WithContext(context.WithValue(r.Context(), requestKey, info)))
		name := info.actor
		if name == "" {
			name = "-"
		}
		log.Printf("%s %s %d %s actor=%s", r.Method, r.URL.EscapedPath(), rec.status,
			time.Since(start).Round(time.Millisecond), name)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// jsonMuxErrors gives the mux's own 404 and 405 replies the JSON error body
// the rest of the API uses. The mux writes them itself, so there is no handler
// to change: they are caught on the way out, and only under the API paths. A
// browser hitting a bad UI URL still gets the plain page, and /mcp keeps
// whatever shape the protocol's own transport chose.
func jsonMuxErrors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") && r.URL.Path != "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(&jsonErrorWriter{ResponseWriter: w}, r)
	})
}

type jsonErrorWriter struct {
	http.ResponseWriter
	swallow bool
}

func (w *jsonErrorWriter) WriteHeader(status int) {
	// http.Error, which is what the mux uses for both replies, sets the plain
	// text content type before the status; anything else on the way out is a
	// real handler's response and is left alone.
	if (status != http.StatusNotFound && status != http.StatusMethodNotAllowed) ||
		!strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		w.ResponseWriter.WriteHeader(status)
		return
	}
	w.swallow = true
	msg := "no route for this path"
	if status == http.StatusMethodNotAllowed {
		msg = "method not allowed for this path"
	}
	w.Header().Set("Content-Type", "application/json")
	w.ResponseWriter.WriteHeader(status)
	body, err := json.Marshal(errorBody{Error: msg, Code: codeNotFound})
	if err != nil {
		return
	}
	if _, err := w.ResponseWriter.Write(append(body, '\n')); err != nil {
		log.Printf("write response: %v", err)
	}
}

func (w *jsonErrorWriter) Write(b []byte) (int, error) {
	if w.swallow {
		return len(b), nil
	}
	return w.ResponseWriter.Write(b)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("write response: %v", err)
	}
}

// The machine-readable half of an error body. Clients switch on these, so the
// set is closed: a new class needs a new name here and in the CLI's mapping.
const (
	codeNotFound           = "not_found"
	codeInvalidRef         = "invalid_ref"
	codeConflict           = "conflict"
	codeVersionConflict    = "version_conflict"
	codeDescriptionReplace = "description_replace"
	codeBusy               = "busy"
	codeValidation         = "validation"
	codeInternal           = "internal"
	codeUnauthorized       = "unauthorized"
	codeForbidden          = "forbidden"
)

// errActorNotSelf refuses a non-admin write that names another actor while the
// operator has actor_from_token on.
var errActorNotSelf = errors.New("naming another actor needs an admin token while actor_from_token is on; omit actor to write as this token")

// errCommentAuthor refuses an edit of someone else's comment. The comment
// keeps its author's name, so an edit by anyone else would put words in it.
var errCommentAuthor = errors.New("only the comment's author or an admin token can edit it")

type errorBody struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, errorBody{Error: msg, Code: code})
}

// writeValidation is the answer to a request this package rejected before the
// store ever saw it.
func writeValidation(w http.ResponseWriter, msg string) {
	writeError(w, http.StatusBadRequest, codeValidation, msg)
}

// classify maps a store failure, or one of this package's own refusals, onto
// its HTTP status and machine code.
//
// The two specific conflicts are tested first because both also satisfy
// ErrConflict. Beyond the sentinels the store reports its own validation
// failures (an unknown enum value, an empty body, a malformed date) as plain
// errors, so the practical rule is: anything that is not a sentinel is the
// caller's fault and answers 400, except an error carrying a driver or
// filesystem failure, which is ours and answers 500 with the detail kept in
// the log rather than the body.
func classify(err error) (int, string) {
	switch {
	case errors.Is(err, store.ErrVersionConflict):
		return http.StatusConflict, codeVersionConflict
	case errors.Is(err, store.ErrDescriptionReplace):
		return http.StatusConflict, codeDescriptionReplace
	case errors.Is(err, store.ErrConflict):
		return http.StatusConflict, codeConflict
	case errors.Is(err, store.ErrInvalidRef):
		return http.StatusUnprocessableEntity, codeInvalidRef
	case errors.Is(err, store.ErrNotFound):
		return http.StatusNotFound, codeNotFound
	case errors.Is(err, store.ErrBusy):
		return http.StatusServiceUnavailable, codeBusy
	case errors.Is(err, errAdminOnly), errors.Is(err, errReadOnly), errors.Is(err, errNoRole),
		errors.Is(err, errViewOwner), errors.Is(err, errActorNotSelf), errors.Is(err, errCommentAuthor):
		return http.StatusForbidden, codeForbidden
	case isInternal(err):
		return http.StatusInternalServerError, codeInternal
	default:
		return http.StatusBadRequest, codeValidation
	}
}

// isInternal reports whether an unclassified error came from the machine
// rather than the request: a SQLite fault, a damaged or too-new database, a
// lock another process holds, or the filesystem refusing to co-operate.
func isInternal(err error) bool {
	var se *sqlite.Error
	if errors.As(err, &se) {
		return true
	}
	// A request that died, a transaction the driver gave up on, or a value
	// the encoder could not write is the server's fault, not the caller's:
	// a 400 here would tell an agent not to retry.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, sql.ErrTxDone) || errors.Is(err, sql.ErrConnDone) || errors.Is(err, driver.ErrBadConn) {
		return true
	}
	if errors.As(err, new(*json.MarshalerError)) || errors.As(err, new(*json.UnsupportedTypeError)) ||
		errors.As(err, new(*json.UnsupportedValueError)) {
		return true
	}
	// database/sql keeps this one unexported. A request still running when the
	// store closes meets it.
	if strings.HasSuffix(err.Error(), "sql: database is closed") {
		return true
	}
	if errors.Is(err, store.ErrIntegrity) || errors.Is(err, store.ErrSchemaNewer) || errors.Is(err, store.ErrLocked) {
		return true
	}
	return errors.As(err, new(*fs.PathError)) ||
		errors.As(err, new(*os.LinkError)) ||
		errors.As(err, new(*os.SyscallError))
}

func writeStoreError(w http.ResponseWriter, r *http.Request, err error) {
	status, body := storeErrorBody(r, err)
	if status == http.StatusServiceUnavailable {
		// The CLI retries a busy database rather than reporting a failure.
		w.Header().Set("Retry-After", "1")
	}
	writeJSON(w, status, body)
}

// storeErrorBody is the status and error body a failure answers with. An
// internal failure is logged here and reported without its detail.
func storeErrorBody(r *http.Request, err error) (int, errorBody) {
	status, code := classify(err)
	if status == http.StatusInternalServerError {
		log.Printf("%s %s: internal error: %v", r.Method, r.URL.EscapedPath(), err)
		return status, errorBody{Error: "internal error", Code: code}
	}
	return status, errorBody{Error: err.Error(), Code: code}
}

// decodeBody strictly decodes a JSON request body, rejecting unknown fields so
// agent typos fail loudly instead of being silently ignored, and anything after
// the first document, which would otherwise be dropped. The size cap is
// Handler's, so an oversized body fails here as "request body too large".
func decodeBody(r *http.Request, v any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid request body: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("invalid request body: unexpected data after the JSON document")
	}
	return nil
}
