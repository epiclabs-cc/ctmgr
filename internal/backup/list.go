package backup

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/epiclabs-cc/ctmgr/internal/config"
)

// BackupEntry is one pulled tarball on the control host: its file name, size
// in bytes, and modification time.
type BackupEntry struct {
	Name    string
	Size    int64
	ModTime time.Time
}

// StackBackups is one stack's group of local backups on one container host.
// Groups are per (hostname, stack): the local backup dir is host-major —
// <backup.dir>/<hostname>/<stack>/ — so backups pulled from several hosts
// aggregate without colliding (ADR-0004). Entries are sorted by Name — for
// our tarball names (<host>_<stack>_<YYYYMMDD-HHmm>_<TZ>.tar.gz) lexical
// order equals chronological order, the same invariant the retention prune
// relies on. TotalSize is the sum of the entries' sizes.
type StackBackups struct {
	Host      string
	Stack     string
	Entries   []BackupEntry
	TotalSize int64
}

// LocalBackups lists pulled backups under cfg.Backup.Dir (already expanded
// by config.Load), one group per (hostname, stack) directory pair. Purely
// local: no SSH, no connection — it works when the container host is
// unreachable (that is the point of the command).
//
// The traversal is two-level: <dir>/<hostname>/<stack>/*.tar.gz. Group
// order is host-major (lexical hostname, then lexical stack — os.ReadDir
// sorts). host filters the HOSTNAME DIRECTORIES: the container host's own
// hostname as reported at pull time (SanitizeHostname), which for the legacy
// single-host default equals <dir>/default's remote hostname — NOT the
// config's hosts: entry names (ADR-0012; the mapping runs over ssh, not
// locally). host == "" lists every host; host != "" lists only that
// hostname's directory, missing or not (a miss yields zero groups). stack
// == "" lists every stack across every host; a stack filter matches stack
// directories across hosts (the same stack name under two hosts yields two
// groups). A missing backup dir, an unknown/nonexistent stack filter, a
// host directory containing no stack directories, or a stack without
// backups yields ZERO groups — an empty listing is not an error (the caller
// renders an informative message). Only regular files with the .tar.gz
// suffix are collected: this is a listing tool, not a validator, so foreign
// files (.tar, stray READMEs, partial uploads) are ignored rather than
// flagged. A real filesystem failure (e.g. an unreadable directory) is a
// wrapped error naming the path.
func LocalBackups(cfg config.Config, host, stack string) ([]StackBackups, error) {
	dir := cfg.Backup.Dir
	var hostDirs []string
	if host != "" {
		// The host filter prunes the traversal at the hostname level: only
		// that one directory is visited, whether or not it exists (a miss
		// stays a zero-group, not-an-error listing).
		hostDirs = []string{host}
	} else {
		var err error
		hostDirs, err = listSubDirs(dir)
		if err != nil {
			return nil, err
		}
	}
	return collectGroups(dir, hostDirs, stack)
}

// collectGroups walks the given hostname directories under dir and collects
// the (hostname, stack) groups with a non-empty tarball listing, filtered to
// stack when stack != "". Shared by the filtered and unfiltered traversal.
func collectGroups(dir string, hostDirs []string, stack string) ([]StackBackups, error) {
	var groups []StackBackups
	for _, h := range hostDirs {
		stacks, err := listSubDirs(filepath.Join(dir, h))
		if err != nil {
			return nil, err
		}
		for _, s := range stacks {
			if stack != "" && s != stack {
				continue
			}
			entries, err := listTarballs(filepath.Join(dir, h, s))
			if err != nil {
				return nil, err
			}
			if len(entries) == 0 {
				continue // a stack without backups is not a group
			}
			var total int64
			for _, e := range entries {
				total += e.Size
			}
			groups = append(groups, StackBackups{Host: h, Stack: s, Entries: entries, TotalSize: total})
		}
	}
	return groups, nil
}

// listSubDirs returns the subdirectories of dir, sorted (os.ReadDir sorts
// lexically). Used at both traversal levels: the hostname dirs under the
// backup dir, and the stack dirs under a hostname dir. A missing dir is "no
// backups yet", not an error; any other read failure (e.g. permission
// denied) is a real error.
func listSubDirs(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("cannot read backup dir %q: %w", dir, err)
	}
	var stacks []string
	for _, e := range entries {
		if e.IsDir() {
			stacks = append(stacks, e.Name())
		}
	}
	return stacks, nil
}

// listTarballs collects the .tar.gz regular files in stackDir, sorted by
// name. Entries whose FileInfo cannot be read are skipped: a listing tool
// must not die on a racing removal.
func listTarballs(stackDir string) ([]BackupEntry, error) {
	entries, err := os.ReadDir(stackDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("cannot read backup dir %q: %w", stackDir, err)
	}
	var out []BackupEntry
	for _, e := range entries {
		if !e.Type().IsRegular() || !hasTarGzSuffix(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, BackupEntry{Name: e.Name(), Size: info.Size(), ModTime: info.ModTime()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// hasTarGzSuffix reports whether name ends in ".tar.gz" (a ".gz" file that is
// not ".tar.gz", e.g. "dump.tar.gz.old" or "x.tgz", is not a backup).
func hasTarGzSuffix(name string) bool {
	const suffix = ".tar.gz"
	return len(name) > len(suffix) && name[len(name)-len(suffix):] == suffix
}
