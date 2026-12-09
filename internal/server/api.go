package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/epiclabs-cc/ctmgr/internal/config"
	"github.com/epiclabs-cc/ctmgr/internal/core"
	"github.com/epiclabs-cc/ctmgr/internal/store"
)

// statusResponse is the daemon's self-status (GET /api/v1/status).
type statusResponse struct {
	Version       string `json:"version"`
	Uptime        string `json:"uptime"`
	UptimeSeconds int64  `json:"uptime_seconds"`
	Hosts         int    `json:"hosts"`
	Users         int    `json:"users"`
	// RelWatch reports whether the RelWatch read-integration is configured
	// (ADR-0013): the flag only, never the token.
	RelWatch bool `json:"relwatch_configured"`
}

// handleStatus reports the daemon's own state: version, uptime, and the
// counts it can answer from memory/config — no remote probes on this path.
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	users, err := s.store.CountUsers(r.Context())
	if err != nil {
		s.internalError(w, "status: count users", err)
		return
	}
	uptime := time.Since(s.startedAt)
	writeJSON(w, http.StatusOK, statusResponse{
		Version:       s.Version,
		Uptime:        uptime.Round(time.Second).String(),
		UptimeSeconds: int64(uptime.Seconds()),
		Hosts:         len(s.cfg.Hosts),
		Users:         users,
		RelWatch:      s.cfg.Serve.RelWatch != nil && s.cfg.Serve.RelWatch.URL != "",
	})
}

// hostInfo is one entry of GET /api/v1/hosts: the endpoint-adjacent facts
// the dashboard needs, and explicitly NO secrets (no key paths, no
// known_hosts paths, no tokens).
type hostInfo struct {
	Name      string `json:"name"`
	Address   string `json:"address"`
	StacksDir string `json:"stacks_dir"`
}

type hostsResponse struct {
	Hosts []hostInfo `json:"hosts"`
}

// handleHosts lists the configured hosts (ADR-0012: the daemon serves EVERY
// host in the config), sorted by name for a deterministic response.
func (s *Server) handleHosts(w http.ResponseWriter, r *http.Request) {
	hosts := make([]hostInfo, 0, len(s.cfg.Hosts))
	for _, name := range slices.Sorted(maps.Keys(s.cfg.Hosts)) {
		hc := s.cfg.Hosts[name]
		hosts = append(hosts, hostInfo{
			Name:      name,
			Address:   hc.Address,
			StacksDir: hc.StacksDir,
		})
	}
	writeJSON(w, http.StatusOK, hostsResponse{Hosts: hosts})
}

// stacksResponse is the GET /api/v1/hosts/{host}/stacks result.
type stacksResponse struct {
	Host      string   `json:"host"`
	StacksDir string   `json:"stacks_dir"`
	Stacks    []string `json:"stacks"`
}

// handleHostStacks discovers one host's stacks. The SSH connection is made
// SERVER-SIDE, per request, and kept lazy: nothing dials until this route
// is hit. Discovery errors (including transport failures) become 502-style
// JSON errors carrying the actionable message — the daemon cannot answer
// for a host it cannot reach, and 500 would mislabel that as a server bug.
func (s *Server) handleHostStacks(w http.ResponseWriter, r *http.Request) {
	host := r.PathValue("host")
	name, hc, stacksDir, err := s.cfg.SelectHost(host)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	run, err := s.dial(r.Context(), hc)
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("cannot reach host %q: %v", name, err))
		return
	}
	defer func() { _ = run.Close() }()

	stacks, err := core.DiscoverStacks(r.Context(), run, stacksDir)
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("host %q: %v", name, err))
		return
	}
	writeJSON(w, http.StatusOK, stacksResponse{
		Host:      name,
		StacksDir: stacksDir,
		Stacks:    itemsOrEmpty(stacks),
	})
}

// handleStackStatus reports ONE stack's status (core.StackStatuses with a
// filter) as JSON. Same lazy per-request SSH discipline as handleHostStacks.
func (s *Server) handleStackStatus(w http.ResponseWriter, r *http.Request) {
	host := r.PathValue("host")
	stack := r.PathValue("stack")

	view, err := s.cfg.HostView(host)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	run, err := s.dial(r.Context(), view.Host)
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("cannot reach host %q: %v", host, err))
		return
	}
	defer func() { _ = run.Close() }()

	statuses, err := core.StackStatuses(r.Context(), run, view, stack)
	if err != nil {
		// core.StackStatuses carries "stack not found" as a formatted error
		// (no sentinel yet); a filter that names nothing is a client-facing
		// 404, every other failure is the 502 "cannot answer for this host".
		if strings.HasPrefix(err.Error(), fmt.Sprintf("stack %q not found in %s", stack, view.StacksDir)) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusBadGateway, fmt.Sprintf("host %q: %v", host, err))
		return
	}
	if len(statuses) != 1 {
		// Unreachable with a matching filter; defensive so the JSON shape
		// never lies.
		writeError(w, http.StatusBadGateway, fmt.Sprintf("host %q: stack %q: %d statuses returned for one stack", host, stack, len(statuses)))
		return
	}
	writeJSON(w, http.StatusOK, toStackStatusJSON(statuses[0], s.relwatchByStack(r.Context(), statuses)[statuses[0].Stack].JSON))
}

// serviceImageJSON is one RUNNING-column entry.
type serviceImageJSON struct {
	Service string `json:"service"`
	Image   string `json:"image"`
}

// stackStatusJSON is the JSON projection of core.StackStatus (GET
// /api/v1/hosts/{host}/stacks/{stack}/status). The projection lives here,
// not in core: core's types are CLI-facing (State is a Go enum), and the
// API shape — state as its human string, empty arrays not nulls — is the
// daemon's contract. RelWatch (pass 5, ADR-0013) is the per-repo
// availability map when serve.relwatch is configured AND matched; the key
// is absent entirely when RelWatch is unconfigured, unreachable, or matched
// nothing (degrade to absent, never an error).
type stackStatusJSON struct {
	Stack         string                      `json:"stack"`
	ComposeFile   string                      `json:"compose_file"`
	State         string                      `json:"state"`
	Configured    bool                        `json:"configured"`
	ConfiguredTag string                      `json:"configured_tag"`
	TrackedVars   []string                    `json:"tracked_vars"`
	VarValues     map[string]string           `json:"var_values"`
	VarSatisfied  map[string]bool             `json:"var_satisfied"`
	VarDetails    []string                    `json:"var_details"`
	Note          string                      `json:"note"`
	Running       []serviceImageJSON          `json:"running"`
	Detail        string                      `json:"detail"`
	RelWatch      map[string]relwatchRepoJSON `json:"relwatch,omitempty"`
}

// toStackStatusJSON converts one core.StackStatus row; rw is the stack's
// RelWatch projection (nil = absent).
func toStackStatusJSON(st core.StackStatus, rw map[string]relwatchRepoJSON) stackStatusJSON {
	running := make([]serviceImageJSON, 0, len(st.Running))
	for _, si := range st.Running {
		running = append(running, serviceImageJSON{Service: si.Service, Image: si.Image})
	}
	return stackStatusJSON{
		Stack:         st.Stack,
		ComposeFile:   st.ComposeFile,
		State:         st.State.String(),
		Configured:    st.Configured,
		ConfiguredTag: st.ConfiguredTag,
		TrackedVars:   itemsOrEmpty(st.TrackedVars),
		VarValues:     st.VarValues,
		VarSatisfied:  st.VarSatisfied,
		VarDetails:    itemsOrEmpty(st.VarDetails),
		Note:          st.Note,
		Running:       running,
		Detail:        st.Detail,
		RelWatch:      rw,
	}
}

// backupRunJSON is one backup-history entry.
type backupRunJSON struct {
	ID          int64  `json:"id"`
	Host        string `json:"host"`
	Stack       string `json:"stack"`
	TarballPath string `json:"tarball_path"`
	Outcome     string `json:"outcome"`
	Detail      string `json:"detail"`
	StartedAt   string `json:"started_at"`
	FinishedAt  string `json:"finished_at"`
}

// handleHistoryBackups lists backup_runs (store-backed; the rows stay
// empty until the scheduler's history-write wiring lands with scheduling).
func (s *Server) handleHistoryBackups(w http.ResponseWriter, r *http.Request) {
	runs, err := s.store.ListBackupRuns(r.Context())
	if err != nil {
		s.internalError(w, "history: list backup runs", err)
		return
	}
	items := make([]backupRunJSON, 0, len(runs))
	for _, run := range runs {
		items = append(items, backupRunJSON{
			ID:          run.ID,
			Host:        run.Host,
			Stack:       run.Stack,
			TarballPath: run.TarballPath,
			Outcome:     run.Outcome,
			Detail:      run.Detail,
			StartedAt:   run.StartedAt.Format(time.RFC3339),
			FinishedAt:  run.FinishedAt.Format(time.RFC3339),
		})
	}
	writeJSON(w, http.StatusOK, itemsResponse[backupRunJSON]{Items: items})
}

// upgradeRunJSON is one upgrade-history entry.
type upgradeRunJSON struct {
	ID         int64  `json:"id"`
	Host       string `json:"host"`
	Stack      string `json:"stack"`
	VarsJSON   string `json:"vars_json"`
	FromJSON   string `json:"from_json"`
	ToJSON     string `json:"to_json"`
	Outcome    string `json:"outcome"`
	Detail     string `json:"detail"`
	StartedAt  string `json:"started_at"`
	FinishedAt string `json:"finished_at"`
}

// handleHistoryUpgrades lists upgrade_runs (store-backed; empty until the
// history-write wiring lands with scheduling).
func (s *Server) handleHistoryUpgrades(w http.ResponseWriter, r *http.Request) {
	runs, err := s.store.ListUpgradeRuns(r.Context())
	if err != nil {
		s.internalError(w, "history: list upgrade runs", err)
		return
	}
	items := make([]upgradeRunJSON, 0, len(runs))
	for _, run := range runs {
		items = append(items, upgradeRunJSON{
			ID:         run.ID,
			Host:       run.Host,
			Stack:      run.Stack,
			VarsJSON:   run.VarsJSON,
			FromJSON:   run.FromJSON,
			ToJSON:     run.ToJSON,
			Outcome:    run.Outcome,
			Detail:     run.Detail,
			StartedAt:  run.StartedAt.Format(time.RFC3339),
			FinishedAt: run.FinishedAt.Format(time.RFC3339),
		})
	}
	writeJSON(w, http.StatusOK, itemsResponse[upgradeRunJSON]{Items: items})
}

// scheduleJSON is one schedule entry; Stack is null for a host-wide
// schedule.
type scheduleJSON struct {
	ID             int64   `json:"id"`
	Host           string  `json:"host"`
	Stack          *string `json:"stack"`
	Cron           string  `json:"cron"`
	RunOnNextStart bool    `json:"run_on_next_start"`
	Enabled        bool    `json:"enabled"`
	CreatedAt      string  `json:"created_at"`
}

// toScheduleJSON projects one store.Schedule row.
func toScheduleJSON(sc *store.Schedule) scheduleJSON {
	return scheduleJSON{
		ID:             sc.ID,
		Host:           sc.Host,
		Stack:          sc.Stack,
		Cron:           sc.Cron,
		RunOnNextStart: sc.RunOnNextStart,
		Enabled:        sc.Enabled,
		CreatedAt:      sc.CreatedAt.Format(time.RFC3339),
	}
}

// handleSchedules lists the backup schedules.
func (s *Server) handleSchedules(w http.ResponseWriter, r *http.Request) {
	schedules, err := s.store.ListSchedules(r.Context())
	if err != nil {
		s.internalError(w, "schedules: list", err)
		return
	}
	items := make([]scheduleJSON, 0, len(schedules))
	for _, sc := range schedules {
		items = append(items, toScheduleJSON(&sc))
	}
	writeJSON(w, http.StatusOK, itemsResponse[scheduleJSON]{Items: items})
}

// scheduleInput is a create/update schedule request body. Every field is a
// pointer so PATCH can distinguish "absent" (keep the stored value) from a
// zero value (merge semantics — store.UpdateSchedule replaces the three
// writable fields). Host and Stack are accepted at creation only: moving a
// schedule to another host or stack is remove + recreate (ids change, which
// keeps the daemon's tick loop simple).
type scheduleInput struct {
	Host           *string `json:"host"`
	Stack          *string `json:"stack"`
	Cron           *string `json:"cron"`
	RunOnNextStart *bool   `json:"run_on_next_start"`
	Enabled        *bool   `json:"enabled"`
}

// scheduleBodyMaxBytes is the request-body cap for the schedule endpoints
// (review L4): a schedule body is a handful of short strings — anything
// beyond 64 KiB is abuse (a memory-exhaustion attempt through json.Decode's
// unbounded read), so it is refused before a byte is decoded.
const scheduleBodyMaxBytes = 64 << 10

// decodeScheduleInput decodes one request body, mapping malformed JSON to
// the client-facing 400. The body is wrapped in an http.MaxBytesReader
// (review L4) so an oversized body is refused before decoding, not streamed
// into memory. r.Body is closed by the mux machinery's implicit handling; a
// JSON envelope that is not an object ("null", a bare number) decodes into
// the zero struct and is rejected by the field validation below.
func decodeScheduleInput(w http.ResponseWriter, r *http.Request) (scheduleInput, bool) {
	var in scheduleInput
	r.Body = http.MaxBytesReader(w, r.Body, scheduleBodyMaxBytes)
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
		return in, false
	}
	return in, true
}

// apiStackNameRe mirrors the unexported stack-name allowlists —
// config.stackKeyRe (internal/config), backup.stackNameRe
// (internal/backup), upgrade.stackNameRe (internal/upgrade): the same
// ^[A-Za-z0-9._-]+$ charset, because a schedule's stack becomes those
// packages' input and they would reject it anyway. The regex is
// deliberately replicated here with this comment as the cross-reference:
// the other regexes are unexported by design, and exporting one would drag
// an internal-package import across a layer boundary for one pattern.
var apiStackNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// validateScheduleStack checks a schedule body's non-empty "stack" field:
// the stack-name charset ^[A-Za-z0-9._-]+ and never "." or ".." — the two
// path-only names the charset alone does not exclude (both are all dots).
func validateScheduleStack(stack string) error {
	if stack == "." || stack == ".." {
		return fmt.Errorf("stack %q is not a valid stack name: \".\" and \"..\" are reserved", stack)
	}
	if !apiStackNameRe.MatchString(stack) {
		return fmt.Errorf("stack %q is not a valid stack name: names may contain only letters, digits, dot, underscore, dash (^[A-Za-z0-9._-]+$)", stack)
	}
	return nil
}

// unknownHostMessage builds the 400 text for a schedule naming a host the
// daemon's config does not define: the sorted configured names, so the
// operator can pick one without opening the config file.
func (s *Server) unknownHostMessage(host string) string {
	return fmt.Sprintf("unknown host %q: the daemon's configured hosts are %s (pick one of those, or add the host to the config and restart the daemon)",
		host, strings.Join(slices.Sorted(maps.Keys(s.cfg.Hosts)), ", "))
}

// handleScheduleCreate creates one schedule (POST /api/v1/schedules).
// Validation is pre-checked in the handler (400, actionable) with the same
// store rules — host allowlist, empty stack, cron grammar — so a success
// path failure is a genuine server error (500), never a mislabeled client
// mistake. A duplicate (host, stack-or-null) pair is 409 with the store's
// actionable fix text.
func (s *Server) handleScheduleCreate(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	in, ok := decodeScheduleInput(w, r)
	if !ok {
		return
	}
	if in.Host == nil || *in.Host == "" {
		writeError(w, http.StatusBadRequest,
			`create schedule requires a "host" field: the container host name whose stacks the schedule backs up`)
		return
	}
	if err := config.ValidateHostName(*in.Host); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// The host must be one the daemon actually serves (review M3): a
	// schedule for an unconfigured host would sit enabled in the store and
	// only surface as a failed-run row at fire time.
	if _, known := s.cfg.Hosts[*in.Host]; !known {
		writeError(w, http.StatusBadRequest, s.unknownHostMessage(*in.Host))
		return
	}
	if in.Stack != nil && *in.Stack == "" {
		writeError(w, http.StatusBadRequest,
			`"stack" is empty; omit "stack" (or send null) for a host-wide schedule, or name a stack`)
		return
	}
	if in.Stack != nil && *in.Stack != "" {
		if err := validateScheduleStack(*in.Stack); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if in.Cron == nil || *in.Cron == "" {
		writeError(w, http.StatusBadRequest,
			`create schedule requires a "cron" field: a standard 5-field cron expression with a minimum interval of 5 minutes, e.g. "0 3 * * *" (03:00 every day) or "*/5 * * * *" (every 5 minutes)`)
		return
	}
	if err := store.ValidateCronExpr(*in.Cron); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Enabled is not settable at creation: a schedule starts enabled —
	// disabling it is a PATCH decision on a row that exists.
	id, err := s.store.CreateSchedule(r.Context(), *in.Host, in.Stack, *in.Cron, in.RunOnNextStart != nil && *in.RunOnNextStart)
	if err != nil {
		if errors.Is(err, store.ErrScheduleDuplicate) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		s.internalError(w, "schedules: create", err)
		return
	}
	sc, err := s.store.GetSchedule(r.Context(), id)
	if err != nil {
		s.internalError(w, "schedules: get after create", err)
		return
	}
	writeJSON(w, http.StatusCreated, toScheduleJSON(sc))
}

// handleScheduleUpdate patches one schedule (PATCH /api/v1/schedules/{id}).
// Merge semantics: absent fields keep the stored value, present fields
// replace it. An unknown (or non-numeric) id is 404 via
// store.ErrScheduleNotFound.
func (s *Server) handleScheduleUpdate(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	id, ok := schedulePathID(w, r)
	if !ok {
		return
	}
	existing, err := s.store.GetSchedule(r.Context(), id)
	if err != nil {
		s.scheduleStoreError(w, err)
		return
	}
	in, ok := decodeScheduleInput(w, r)
	if !ok {
		return
	}
	// PATCH parity with create (review M3): the update path rewrites cron,
	// run_on_next_start, and enabled only — host and stack are fixed for a
	// schedule's lifetime — but a body that SENDS them must still be
	// validated with the same rules, so a bad value is a client-facing 400
	// rather than silently ignored garbage that a later extension might
	// persist.
	if in.Host != nil {
		if err := config.ValidateHostName(*in.Host); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if _, known := s.cfg.Hosts[*in.Host]; !known {
			writeError(w, http.StatusBadRequest, s.unknownHostMessage(*in.Host))
			return
		}
	}
	if in.Stack != nil && *in.Stack == "" {
		writeError(w, http.StatusBadRequest,
			`"stack" is empty; omit "stack" (or send null) for a host-wide schedule, or name a stack`)
		return
	}
	if in.Stack != nil && *in.Stack != "" {
		if err := validateScheduleStack(*in.Stack); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	cron := existing.Cron
	if in.Cron != nil {
		if err := store.ValidateCronExpr(*in.Cron); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		cron = *in.Cron
	}
	runNext := existing.RunOnNextStart
	if in.RunOnNextStart != nil {
		runNext = *in.RunOnNextStart
	}
	enabled := existing.Enabled
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	if err := s.store.UpdateSchedule(r.Context(), id, cron, runNext, enabled); err != nil {
		s.scheduleStoreError(w, err)
		return
	}
	updated, err := s.store.GetSchedule(r.Context(), id)
	if err != nil {
		s.internalError(w, "schedules: get after update", err)
		return
	}
	writeJSON(w, http.StatusOK, toScheduleJSON(updated))
}

// handleScheduleDelete removes one schedule (DELETE /api/v1/schedules/{id}).
// 204 with no body on success; an unknown (or non-numeric) id is 404.
func (s *Server) handleScheduleDelete(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	id, ok := schedulePathID(w, r)
	if !ok {
		return
	}
	if err := s.store.RemoveSchedule(r.Context(), id); err != nil {
		s.scheduleStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// schedulePathID parses the {id} path value. A non-numeric segment names no
// schedule that can exist, so it is the 404 — never a 500.
func schedulePathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusNotFound, fmt.Sprintf("schedule %q not found", r.PathValue("id")))
		return 0, false
	}
	return id, true
}

// scheduleStoreError maps one store schedule error to its client-facing
// status: not-found → 404, duplicate → 409, anything else → the generic
// 500 with the detail logged (internalError, review L3).
func (s *Server) scheduleStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrScheduleNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, store.ErrScheduleDuplicate):
		writeError(w, http.StatusConflict, err.Error())
	default:
		s.internalError(w, "schedules: store", err)
	}
}
