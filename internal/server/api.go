package server

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/epiclabs-cc/ctmgr/internal/core"
	"github.com/epiclabs-cc/ctmgr/internal/ssh"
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
		writeError(w, http.StatusInternalServerError, "server: "+err.Error())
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
	run, err := ssh.Connect(r.Context(), hc)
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
	run, err := ssh.Connect(r.Context(), view.Host)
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
	writeJSON(w, http.StatusOK, toStackStatusJSON(statuses[0]))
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
// daemon's contract.
type stackStatusJSON struct {
	Stack         string             `json:"stack"`
	ComposeFile   string             `json:"compose_file"`
	State         string             `json:"state"`
	Configured    bool               `json:"configured"`
	ConfiguredTag string             `json:"configured_tag"`
	TrackedVars   []string           `json:"tracked_vars"`
	VarValues     map[string]string  `json:"var_values"`
	VarSatisfied  map[string]bool    `json:"var_satisfied"`
	VarDetails    []string           `json:"var_details"`
	Note          string             `json:"note"`
	Running       []serviceImageJSON `json:"running"`
	Detail        string             `json:"detail"`
}

// toStackStatusJSON converts one core.StackStatus row.
func toStackStatusJSON(st core.StackStatus) stackStatusJSON {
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
		writeError(w, http.StatusInternalServerError, "server: "+err.Error())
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
		writeError(w, http.StatusInternalServerError, "server: "+err.Error())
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

// handleSchedules lists the backup schedules (store-backed; CRUD lands with
// scheduling — v0.3.0 is read-only per ADR-0013's trust boundary).
func (s *Server) handleSchedules(w http.ResponseWriter, r *http.Request) {
	schedules, err := s.store.ListSchedules(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server: "+err.Error())
		return
	}
	items := make([]scheduleJSON, 0, len(schedules))
	for _, sc := range schedules {
		items = append(items, scheduleJSON{
			ID:             sc.ID,
			Host:           sc.Host,
			Stack:          sc.Stack,
			Cron:           sc.Cron,
			RunOnNextStart: sc.RunOnNextStart,
			Enabled:        sc.Enabled,
			CreatedAt:      sc.CreatedAt.Format(time.RFC3339),
		})
	}
	writeJSON(w, http.StatusOK, itemsResponse[scheduleJSON]{Items: items})
}
