package store

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/epiclabs-cc/ctmgr/internal/backup"
	"github.com/epiclabs-cc/ctmgr/internal/upgrade"
)

// This file is the history WRITE side of ADR-0013 (the read side lives in
// history.go): thin adapters from the library Results — internal/backup and
// internal/upgrade — to the backup_runs / upgrade_runs rows. The CLI and the
// daemon's scheduler call these around every actual run; every caller wraps
// them BEST-EFFORT: a recording failure is a warning, never a reason to
// change the run's own outcome.

// RecordBackupRun inserts one backup_runs row from a library backup.Result:
// outcome maps the ResultState (ok / error / stack-down), TarballPath is the
// pulled local tarball ("" on every pure-failure path), Detail is the
// library's human-readable summary. stack names the row's stack (the
// schedule's or CLI's target); it wins over res.Stack so a host-wide caller
// can record its sentinel. startedAt/finishedAt bracket the run; both are
// stored RFC3339 UTC like every timestamp in the database.
func RecordBackupRun(ctx context.Context, s *Store, host, stack string, res backup.Result, startedAt, finishedAt time.Time) error {
	if stack == "" {
		stack = res.Stack
	}
	if res.Detail == "" && res.State != backup.StateOK {
		// A library error path can carry no Detail (Run also returned a
		// Go error the caller folded elsewhere); an empty detail column
		// is legal, but keep at least the outcome's own word visible.
		res.Detail = res.State.String()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO backup_runs (host, stack, tarball_path, outcome, detail, started_at, finished_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		host, stack, res.LocalPath, res.State.String(), res.Detail,
		startedAt.UTC().Format(time.RFC3339), finishedAt.UTC().Format(time.RFC3339))
	if err != nil {
		return fmt.Errorf("store: record backup run %s/%s: %w", host, stack, err)
	}
	return nil
}

// RecordUpgradeRun inserts one upgrade_runs row from a library
// upgrade.Result. vars is the variable→tag set the run REQUESTED ({"IMG_TAG":
// tag} for the bare-tag compat form); it is stored as vars_json in sorted
// order. from_json/to_json decode the Result's rendered From/To fields (one
// variable → the bare value; several → "VAR=value" pairs) back into objects,
// keyed by the requested variable names — one row, the full variable
// picture. outcome maps the ResultState; Detail is the library's
// human-readable lines verbatim.
func RecordUpgradeRun(ctx context.Context, s *Store, host, stack string, res upgrade.Result, vars map[string]string, startedAt, finishedAt time.Time) error {
	if stack == "" {
		stack = res.Stack
	}
	varsJSON, err := orderedVarsJSON(vars)
	if err != nil {
		return fmt.Errorf("store: record upgrade run %s/%s: %w", host, stack, err)
	}
	fromJSON, err := changeJSON(res.From, vars)
	if err != nil {
		return fmt.Errorf("store: record upgrade run %s/%s: %w", host, stack, err)
	}
	toJSON, err := changeJSON(res.To, vars)
	if err != nil {
		return fmt.Errorf("store: record upgrade run %s/%s: %w", host, stack, err)
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO upgrade_runs (host, stack, vars_json, from_json, to_json, outcome, detail, started_at, finished_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		host, stack, varsJSON, fromJSON, toJSON, res.State.String(), res.Detail,
		startedAt.UTC().Format(time.RFC3339), finishedAt.UTC().Format(time.RFC3339))
	if err != nil {
		return fmt.Errorf("store: record upgrade run %s/%s: %w", host, stack, err)
	}
	return nil
}

// orderedVarsJSON marshals the requested variable set as a JSON object in
// sorted-variable order (the same order the library's edits run in), so a
// row is byte-stable for a given run.
func orderedVarsJSON(vars map[string]string) (string, error) {
	b, err := json.Marshal(sortVars(vars))
	if err != nil {
		return "", fmt.Errorf("encode vars_json: %w", err)
	}
	return string(b), nil
}

// sortVars renders vars as a map with deterministic key order via marshaling
// trickery-free means: encoding/json already sorts map keys, so this is a
// pass-through copy that documents the intent and keeps a nil map encoding
// as {}.
func sortVars(vars map[string]string) map[string]string {
	out := make(map[string]string, len(vars))
	for k, v := range vars {
		out[k] = v
	}
	return out
}

// changeJSON decodes one rendered From/To field (upgrade.Result) into a JSON
// object: "1.2.3" (single variable) keys with the requested variable's name;
// "VAR=value, VAR2=value2" (multi-variable) parses back into pairs — the
// renderChange order is sorted, so the parse is unambiguous. Empty renders
// (the flow stopped before reading/writing the variable) encode as {}.
func changeJSON(rendered string, vars map[string]string) (string, error) {
	m := map[string]string{}
	rendered = strings.TrimSpace(rendered)
	switch {
	case rendered == "":
		// {}: the flow stopped before this value existed.
	case strings.Contains(rendered, "="):
		for _, pair := range strings.Split(rendered, ",") {
			name, tag, _ := strings.Cut(strings.TrimSpace(pair), "=")
			m[strings.TrimSpace(name)] = strings.TrimSpace(tag)
		}
	default:
		m[singleVarName(vars)] = rendered
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", fmt.Errorf("encode change json: %w", err)
	}
	return string(b), nil
}

// singleVarName picks the key for a bare From/To value: the requested
// variables' single name (the bare-tag compat form always requests exactly
// one), sorted first defensively if a multi-variable call ever renders bare.
func singleVarName(vars map[string]string) string {
	names := make([]string, 0, len(vars))
	for k := range vars {
		names = append(names, k)
	}
	if len(names) == 0 {
		return "value"
	}
	sort.Strings(names)
	return names[0]
}
