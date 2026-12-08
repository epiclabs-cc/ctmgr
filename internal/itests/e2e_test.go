//go:build integration

package itests

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/epiclabs-cc/ctmgr/internal/backup"
	"github.com/epiclabs-cc/ctmgr/internal/config"
	"github.com/epiclabs-cc/ctmgr/internal/core"
	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

// The M5 lifecycle end-to-end tests: backup (both modes), retention pruning,
// and upgrade/rollback — each driven through the REAL ctmgr binary against
// the REAL fixture host, engine, and registry.
//
// Order-independence: every test (re)deploys the web stack into the exact
// state it needs (deployWebStack) and never assumes another test ran first,
// so `go test -tags=integration -shuffle=on` passes in any order. Tests that
// run a real backup each point backup.remote_dir at their OWN remote
// directory (a per-stack override on a derived config — see
// stackBackupOverrideConfig): tarball names carry minute granularity, and the
// binary refuses a same-minute overwrite by design, so two backups of the
// same stack into one remote dir within the same minute would fail loudly
// regardless of test order. Distinct remote dirs keep every test's backup and
// retention domain self-contained.

// writeStackFile writes one file of the web stack directory on the stacks
// mount. Remote-side rewrites (upgrade's sed -i, the sidecar cp) run as the
// container's root, which leaves root-owned files on the bind mount; a plain
// overwrite from the non-root test process would then fail with EACCES.
// Removing first only needs write access to the (test-user-owned) directory,
// so any test can always re-establish its stack state.
func writeStackFile(t *testing.T, fx *fixture, name, content string) {
	t.Helper()
	path := filepath.Join(fx.stacksDir, "web", name)
	_ = os.Remove(path)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// deployWebStack (re)deploys the fixture's web stack at the given tag through
// the SSH layer — with the same strict known_hosts verification ctmgr applies
// (config.Load + ssh.Connect). ctmgr v1 has no deploy verb, so tests deploy
// the way a user's own tooling would: the stack directory is written on the
// shared stacks mount, then the exact command core.ComposeCommand builds for
// the stacks ctmgr manages is run — cd '<dir>' && docker compose -f '<file>'
// up -d. Idempotent: compose recreates only when the image tag changed, so
// any test can establish its own stack state no matter what a previous test
// left running. The compose file follows the documented stack convention
// (docs/deployment.md §4): image registry:5000/itests/web:${IMG_TAG}, so
// rewriting IMG_TAG (what upgrade does) is what changes the running image.
func deployWebStack(t *testing.T, fx *fixture, tag string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(fx.stacksDir, "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The documented stack convention (docs/deployment.md §4): the compose
	// file interpolates ${IMG_TAG} from the stack's .env, so rewriting
	// IMG_TAG (what upgrade does) is what changes the running image.
	writeStackFile(t, fx, "compose.yml",
		"services:\n"+
			"  web:\n"+
			"    image: registry:5000/itests/web:${IMG_TAG}\n"+
			"    command: [\"sleep\", \"100000000\"]\n")
	writeStackFile(t, fx, ".env", "IMG_TAG="+tag+"\n")

	cfg, err := config.Load(fx.cfgPath)
	if err != nil {
		t.Fatalf("load fixture config: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	client, err := ssh.Connect(ctx, cfg.Host)
	if err != nil {
		t.Fatalf("ssh connect: %v", err)
	}
	defer func() { _ = client.Close() }()

	res, err := client.Run(ctx, core.ComposeCommand(cfg.StacksDir+"/web", "compose.yml", "up -d"))
	if err != nil {
		t.Fatalf("deploy: %v (stderr: %s)", err, strings.TrimSpace(res.Stderr))
	}
	if res.ExitCode != 0 {
		t.Fatalf("deploy exit = %d, want 0 (stderr: %s)", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
}

// TestBackupLiveE2E runs `ctmgr backup web` (live mode, the default) through
// the real binary and asserts the full ADR-0004 artifact contract, local AND
// remote: exit 0; a local tarball under <backup.dir>/<hostname>/web/ whose
// name matches the production naming pattern, mode 0600, holding the stack's
// compose.yml and .env (the "non-trivial size" proof, made byte-exact by
// content); and the remote half — the copy present in backup.remote_dir on
// the container host with its own permission contract (M5.2 review M1): the
// tarball 0600 inside a 0700 dir, not the remote umask's 0644-in-0755; and
// `ctmgr list backups web` rendering the group.
func TestBackupLiveE2E(t *testing.T) {
	fx := suite(t)
	deployWebStack(t, fx, "1.0")
	hostname := remoteHostname(t, fx)

	out, stderr, code := fx.runBinary(t, "backup", "web")
	if code != 0 {
		t.Fatalf("ctmgr backup web exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out, stderr)
	}
	if !strings.Contains(out, "✓ web ") || !strings.Contains(out, "1 ok, 0 failed") {
		t.Errorf("backup output does not read as a successful single-stack backup:\n%s", out)
	}

	name := assertLocalTarball(t, fx, hostname, "web", "1.0")
	assertRemoteCopy(t, fx, "~/backups/ctmgr", name)
	assertListBackupsGroup(t, fx, hostname, "web", name)
}

// TestBackupStopStartE2E runs `ctmgr backup web --mode stop-start` and proves
// the mode is what it claims (ADR-0004): the running container was actually
// restarted (docker inspect StartedAt changed across the backup) and the
// stack is UP afterward, with the same tarball artifact contract as the live
// mode.
func TestBackupStopStartE2E(t *testing.T) {
	fx := suite(t)
	deployWebStack(t, fx, "1.0")
	hostname := remoteHostname(t, fx)
	// A private remote backup dir for this run: the live-mode test uses the
	// default one, and two real backups of the same stack into the same
	// remote dir within one minute would collide loudly (see the file
	// comment) no matter the test order.
	cfgPath := stackBackupOverrideConfig(t, fx, "stopstart", "web",
		"remote_dir: ~/backups/ctmgr-stopstart")

	before := webContainerField(t, fx, "{{.State.StartedAt}}")

	out, stderr, code := fx.runBinaryConfig(t, cfgPath, "backup", "web", "--mode", "stop-start")
	if code != 0 {
		t.Fatalf("ctmgr backup web --mode stop-start exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out, stderr)
	}

	after := webContainerField(t, fx, "{{.State.StartedAt}}")
	if after == before {
		t.Errorf("web container StartedAt unchanged (%s): stop-start mode did not actually restart the stack", before)
	}
	// Default `docker compose ps` lists only running containers, so the
	// image line implies the stack came back up (and ctmgr's own
	// restartAndVerify did not lie).
	assertStackUp(t, fx, "registry:5000/itests/web:1.0")

	name := assertLocalTarball(t, fx, hostname, "web", "1.0")
	assertRemoteCopy(t, fx, "~/backups/ctmgr-stopstart", name)
	assertListBackupsGroup(t, fx, hostname, "web", name)
}

// TestRetentionE2E proves remote retention pruning against the real host:
// the remote backup dir is seeded with fake OLDER tarballs whose names match
// the production naming regex (empty files, past timestamps, the real
// hostname so the anchored matcher accepts them), a real backup runs with
// keep_remote: 2, and exactly two matching tarballs survive — the newest real
// one plus the newest seed — with the older seeds pruned. Seeding, not a run
// of real backups, is what exercises the prune path honestly: real tarball
// names only change per minute, so manufacturing older real ones would mean
// clock games that seeds do not need.
func TestRetentionE2E(t *testing.T) {
	fx := suite(t)
	deployWebStack(t, fx, "1.0")
	hostname := remoteHostname(t, fx)

	const remoteDir = "~/backups/ctmgr-retain"
	cfgPath := stackBackupOverrideConfig(t, fx, "retention", "web",
		"remote_dir: "+remoteDir,
		"keep_remote: 2",
	)

	// Three older seeds, oldest first. Names carry no <TZ> suffix — the
	// production matcher keeps that part optional (legacy names prune too).
	// Each seed is created at its full remote path (remote_dir + "/" + name,
	// exactly the shape remoteFilePath builds — a bare name would land in
	// the exec session's working directory instead of the backup dir).
	seeds := []string{
		hostname + "_web_20261101-0900.tar.gz",
		hostname + "_web_20261102-0900.tar.gz",
		hostname + "_web_20261103-0900.tar.gz",
	}
	paths := make([]string, len(seeds))
	for i, s := range seeds {
		paths[i] = remoteDir + "/" + ssh.QuotePOSIX(s)
	}
	seedScript := "mkdir -p " + remoteDir + " && touch " + strings.Join(paths, " ")
	if out, err := fx.hostExec(context.Background(), seedScript); err != nil {
		t.Fatalf("seed remote retention dir: %v\n%s", err, out)
	}
	preSeeded := fxExec(t, fx, "ls -1 "+remoteDir)
	if got := strings.Count(strings.TrimSpace(preSeeded), "\n") + 1; got != len(seeds) {
		t.Fatalf("seeding %s produced %d entries, want %d:\n%s", remoteDir, got, len(seeds), preSeeded)
	}

	out, stderr, code := fx.runBinaryConfig(t, cfgPath, "backup", "web")
	if code != 0 {
		t.Fatalf("retention backup exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out, stderr)
	}

	// The real backup's tarball name: identical remotely and locally (one
	// name builder, one sanitizer).
	realName := filepath.Base(newestLocalTarball(t, fx, hostname, "web"))

	// Every entry left in the remote dir — not just regex-matching names, so
	// nothing (a misplaced seed, a stray file) can hide from the count.
	lsOut := fxExec(t, fx, "ls -1 "+remoteDir)
	var kept []string
	for _, line := range strings.Split(lsOut, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			kept = append(kept, line)
		}
	}
	re := tarballNamePattern(hostname, "web")
	for _, name := range kept {
		if !re.MatchString(name) {
			t.Errorf("remote retention dir holds a non-tarball entry %q; listing:\n%s", name, lsOut)
		}
	}
	if len(kept) != 2 {
		t.Errorf("want exactly keep_remote=2 tarballs kept in %s, got %d:\n%s", remoteDir, len(kept), lsOut)
	}
	assertIn(t, "remote retention dir after the backup", kept, realName)
	assertIn(t, "remote retention dir after the backup", kept, seeds[2])
	assertNotIn(t, "remote retention dir after the backup", kept, seeds[0])
	assertNotIn(t, "remote retention dir after the backup", kept, seeds[1])
}

// TestUpgradeRollbackE2E drives the full ADR-0005 lifecycle against the real
// registry: upgrade 1.0 → 2.0 (pull-as-verify success, sidecar kept at 0600,
// status OK at the new tag), rollback (running image back at 1.0, sidecar
// consumed), and a bad tag 999.9 (exit 1; the pull fails, .env is restored to
// 1.0, the sidecar is removed, and the running stack is provably untouched —
// the pull-as-verify guarantee proven against a registry that really lacks
// the tag). It finishes by re-upgrading to 2.0 and LEAVING THE STACK AT 2.0 —
// a deliberate, documented final state; every other test in the package
// (re)deploys its own stack state first, so the choice cannot surprise them.
func TestUpgradeRollbackE2E(t *testing.T) {
	fx := suite(t)
	deployWebStack(t, fx, "1.0")

	// ---- upgrade 1.0 → 2.0 ----
	out, stderr, code := fx.runBinary(t, "upgrade", "web", "2.0")
	if code != 0 {
		t.Fatalf("ctmgr upgrade web 2.0 exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out, stderr)
	}
	if !strings.Contains(out, "✓ web 1.0 → 2.0") {
		t.Errorf("upgrade output lacks the success line:\n%s", out)
	}
	if got := webRunningImage(t, fx); got != "registry:5000/itests/web:2.0" {
		t.Errorf("running image after upgrade = %q, want registry:5000/itests/web:2.0", got)
	}
	if env := remoteEnv(t, fx); !strings.Contains(env, "IMG_TAG=2.0") {
		t.Errorf(".env after upgrade lacks IMG_TAG=2.0; content:\n%s", env)
	}
	if !remoteSidecarExists(t, fx) {
		t.Errorf("rollback sidecar .ctmgr-rollback.env missing after a successful upgrade")
	} else if mode := remoteSidecarMode(t, fx); mode != "600" {
		t.Errorf("rollback sidecar mode = %q, want 600", mode)
	}
	sout, code := fx.statusRetry(t, 5)
	if code != 0 {
		t.Fatalf("ctmgr status after upgrade exit = %d, want 0\nstdout:\n%s", code, sout)
	}
	assertRow(t, sout, "web", "2.0", "OK")

	// ---- rollback 2.0 → 1.0 ----
	out, stderr, code = fx.runBinary(t, "rollback", "web")
	if code != 0 {
		t.Fatalf("ctmgr rollback web exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out, stderr)
	}
	if !strings.Contains(out, "rollback sidecar consumed") {
		t.Errorf("rollback output lacks the consumed notice:\n%s", out)
	}
	if got := webRunningImage(t, fx); got != "registry:5000/itests/web:1.0" {
		t.Errorf("running image after rollback = %q, want registry:5000/itests/web:1.0", got)
	}
	if env := remoteEnv(t, fx); !strings.Contains(env, "IMG_TAG=1.0") {
		t.Errorf(".env after rollback lacks IMG_TAG=1.0; content:\n%s", env)
	}
	if remoteSidecarExists(t, fx) {
		t.Errorf("rollback sidecar still present after a successful rollback (must be consumed)")
	}

	// ---- bad tag: the pull-as-verify guarantee against a real registry ----
	out, stderr, code = fx.runBinary(t, "upgrade", "web", "999.9")
	if code != 1 {
		t.Fatalf("ctmgr upgrade web 999.9 exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, out, stderr)
	}
	if !strings.Contains(out, "not pullable") {
		t.Errorf("bad-tag upgrade output does not name the pull failure:\n%s", out)
	}
	if env := remoteEnv(t, fx); !strings.Contains(env, "IMG_TAG=1.0") {
		t.Errorf(".env after the failed pull lacks the restored IMG_TAG=1.0; content:\n%s", env)
	}
	if remoteSidecarExists(t, fx) {
		t.Errorf("rollback sidecar present after the failed-pull path (must be removed on restore)")
	}
	if got := webRunningImage(t, fx); got != "registry:5000/itests/web:1.0" {
		t.Errorf("running image after a failed upgrade = %q, want the untouched registry:5000/itests/web:1.0 (pull-as-verify)", got)
	}

	// ---- re-upgrade; leave the stack at 2.0 (documented final state) ----
	out, stderr, code = fx.runBinary(t, "upgrade", "web", "2.0")
	if code != 0 {
		t.Fatalf("re-upgrade exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out, stderr)
	}
	if got := webRunningImage(t, fx); got != "registry:5000/itests/web:2.0" {
		t.Errorf("running image after re-upgrade = %q, want registry:5000/itests/web:2.0", got)
	}
	if env := remoteEnv(t, fx); !strings.Contains(env, "IMG_TAG=2.0") {
		t.Errorf(".env after re-upgrade lacks IMG_TAG=2.0; content:\n%s", env)
	}
}

// deployTwoVarStack (re)deploys the webdb stack — TWO tracked variables,
// web on registry:5000/itests/web:${IMG_TAG} and db on
// registry:5000/itests/db:${IMG_TAG_DB} — at the given tags, through the
// same deploy path deployWebStack uses (the stack directory written on the
// shared stacks mount, then the exact command core.ComposeCommand builds
// run over the SSH layer). Both registry tags are seeded by the suite
// fixture. Idempotent: compose recreates only when an image tag changed.
func deployTwoVarStack(t *testing.T, fx *fixture, imgTag, dbTag string) {
	t.Helper()
	dir := filepath.Join(fx.stacksDir, "webdb")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Same remove-first discipline as writeStackFile: remote-side rewrites
	// (upgrade's sed -i) leave root-owned files on the bind mount, and a
	// plain overwrite from the non-root test process would fail with EACCES.
	for _, w := range []struct{ name, content string }{
		{"compose.yml",
			"services:\n" +
				"  web:\n" +
				"    image: registry:5000/itests/web:${IMG_TAG}\n" +
				"    command: [\"sleep\", \"100000000\"]\n" +
				"  db:\n" +
				"    image: registry:5000/itests/db:${IMG_TAG_DB}\n" +
				"    command: [\"sleep\", \"100000000\"]\n"},
		{".env", "IMG_TAG=" + imgTag + "\nIMG_TAG_DB=" + dbTag + "\n"},
	} {
		path := filepath.Join(dir, w.name)
		_ = os.Remove(path)
		if err := os.WriteFile(path, []byte(w.content), 0o644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	cfg, err := config.Load(fx.cfgPath)
	if err != nil {
		t.Fatalf("load fixture config: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	client, err := ssh.Connect(ctx, cfg.Host)
	if err != nil {
		t.Fatalf("ssh connect: %v", err)
	}
	defer func() { _ = client.Close() }()

	res, err := client.Run(ctx, core.ComposeCommand(cfg.StacksDir+"/webdb", "compose.yml", "up -d"))
	if err != nil {
		t.Fatalf("deploy: %v (stderr: %s)", err, strings.TrimSpace(res.Stderr))
	}
	if res.ExitCode != 0 {
		t.Fatalf("deploy exit = %d, want 0 (stderr: %s)", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
}

// TestTwoVarStatusE2E proves the per-var status rule (ADR-0003, amended
// 2026-12-08) end to end against the real binary, host, engine, and
// registry, on a stack with TWO tracked variables (web ${IMG_TAG}, db
// ${IMG_TAG_DB}):
//
//  1. upgraded to IMG_TAG=2.0 + IMG_TAG_DB=16.5 → both vars satisfied,
//     status OK with the `↳ IMG_TAG_DB=16.5: satisfied` line (IMG_TAG gets
//     none — its value IS the CONFIGURED cell);
//  2. IMG_TAG_DB bumped back to 16.4 in .env WITHOUT redeploying → DRIFT
//     (informational, exit 0) naming the stale variable: the summary
//     `:16.4 (IMG_TAG_DB)` and the per-var line
//     `↳ IMG_TAG_DB=16.4: no running image ends in :16.4`, while IMG_TAG's
//     line still reads satisfied — per-var drift, not stack-wide.
//
// Cleanup brings the webdb project down and redeploys the fixture's web
// stack at 1.0, leaving the shared fixture in the state the other tests
// assume; every test redeploys its own state first anyway.
func TestTwoVarStatusE2E(t *testing.T) {
	fx := suite(t)
	deployTwoVarStack(t, fx, "1.0", "16.4")

	// ---- upgrade both vars in one shot (the VAR=TAG pairs form) ----
	out, stderr, code := fx.runBinary(t, "upgrade", "webdb", "IMG_TAG=2.0", "IMG_TAG_DB=16.5")
	if code != 0 {
		t.Fatalf("ctmgr upgrade webdb IMG_TAG=2.0 IMG_TAG_DB=16.5 exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out, stderr)
	}
	if env := remoteStackEnv(t, fx, "webdb"); !strings.Contains(env, "IMG_TAG=2.0") || !strings.Contains(env, "IMG_TAG_DB=16.5") {
		t.Errorf(".env after the two-var upgrade lacks IMG_TAG=2.0/IMG_TAG_DB=16.5; content:\n%s", env)
	}

	// ---- status: both satisfied → OK, with IMG_TAG_DB's per-var line ----
	sout, code := fx.statusRetry(t, 5)
	if code != 0 {
		t.Fatalf("ctmgr status after the two-var upgrade exit = %d, want 0\nstdout:\n%s", code, sout)
	}
	assertRow(t, sout, "webdb", "2.0", "OK")
	if strings.Contains(sout, "DRIFT") {
		t.Errorf("status reported DRIFT with every tracked var satisfied:\n%s", sout)
	}
	if !strings.Contains(sout, "↳ IMG_TAG_DB=16.5: satisfied") {
		t.Errorf("status lacks the IMG_TAG_DB satisfied line:\n%s", sout)
	}
	if strings.Contains(sout, "IMG_TAG=2.0: satisfied") {
		t.Errorf("IMG_TAG got a per-var line; its value IS the CONFIGURED cell:\n%s", sout)
	}
	// The RUNNING column shows both fresh tags (web 2.0, db 16.5); the
	// column joins compose's container order, so accept either order.
	if !strings.Contains(sout, "2.0,16.5") && !strings.Contains(sout, "16.5,2.0") {
		t.Errorf("status RUNNING column lacks both running tags (2.0 and 16.5):\n%s", sout)
	}

	// ---- bump IMG_TAG_DB in .env without redeploying: per-var drift ----
	// The .env is root-owned on the mount (upgrade's sed -i rewrote it), so
	// the bump runs remotely, as root, the way a user's tooling would.
	revert := "sed -i 's/^IMG_TAG_DB=.*/IMG_TAG_DB=16.4/' " + ssh.QuotePOSIX("containers/webdb/.env")
	if o, c := runSSH(t, fx, revert); c != 0 {
		t.Fatalf("sed IMG_TAG_DB revert exit = %d\n%s", c, o)
	}

	// status: DRIFT (informational — exit 0) naming the stale var only.
	out, stderr, code = fx.runBinary(t, "status")
	if code != 0 {
		t.Fatalf("ctmgr status after the IMG_TAG_DB bump exit = %d, want 0 (drift is informational)\nstdout:\n%s\nstderr:\n%s", code, out, stderr)
	}
	assertRow(t, out, "webdb", "2.0", "DRIFT")
	if !strings.Contains(out, "no running image ends in :16.4 (IMG_TAG_DB)") {
		t.Errorf("drift summary does not name the stale variable IMG_TAG_DB:\n%s", out)
	}
	if !strings.Contains(out, "↳ IMG_TAG_DB=16.4: no running image ends in :16.4") {
		t.Errorf("status lacks the IMG_TAG_DB unsatisfied line:\n%s", out)
	}
	// Per-var, not stack-wide: IMG_TAG=2.0 is still satisfied and therefore
	// never named — neither in the drift summary nor as a per-var line
	// (IMG_TAG gets no line at all; its value IS the CONFIGURED cell).
	if strings.Contains(out, "IMG_TAG=2.0") && strings.Contains(out, "no running image ends in :2.0") {
		t.Errorf("drift names IMG_TAG, which is still satisfied (drift must be per-var):\n%s", out)
	}

	// ---- cleanup: webdb down, the fixture web stack back at 1.0 ----
	out2, code := runSSH(t, fx, core.ComposeCommand("containers/webdb", "compose.yml", "down"))
	if code != 0 {
		t.Fatalf("webdb compose down exit = %d, want 0\n%s", code, out2)
	}
	deployWebStack(t, fx, "1.0")
}

// TestStatusStoppedE2E proves the ADR-0003 amendment (2026-12-08) end to
// end: a deliberately stopped stack is its own state, NOT drift. The web
// stack is deployed, verified OK, stopped through the exact compose
// invocation production builds, and `ctmgr status` must then report
// STOPPED (informational: exit 0) with the last-run image still shown in
// the RUNNING column — `ps -a` sees exited containers that a running-only
// ps would hide.
func TestStatusStoppedE2E(t *testing.T) {
	fx := suite(t)
	deployWebStack(t, fx, "1.0")

	// Sanity: the deployed stack reports OK (statusRetry absorbs the
	// up -d → compose ps race).
	out, code := fx.statusRetry(t, 5)
	if code != 0 {
		t.Fatalf("ctmgr status after deploy exit = %d, want 0\nstdout:\n%s", code, out)
	}
	assertRow(t, out, "web", "1.0", "OK")

	// Stop the stack the way a user would: the exact command shape
	// core.ComposeCommand builds for the stacks ctmgr manages.
	out2, code := runSSH(t, fx, core.ComposeCommand("containers/web", "compose.yml", "stop"))
	if code != 0 {
		t.Fatalf("docker compose stop exit = %d, want 0\n%s", code, out2)
	}

	// status: STOPPED, never drift, and exit 0 (informational, like drift).
	out, stderr, code := fx.runBinary(t, "status")
	if code != 0 {
		t.Fatalf("ctmgr status after stop exit = %d, want 0 (stopped is informational)\nstdout:\n%s\nstderr:\n%s", code, out, stderr)
	}
	assertRow(t, out, "web", "1.0", "STOPPED")
	if strings.Contains(out, "DRIFT") {
		t.Errorf("status reported DRIFT for a deliberately stopped stack:\n%s", out)
	}
	if !strings.Contains(out, "no running containers (stack stopped)") {
		t.Errorf("status output lacks the stopped detail:\n%s", out)
	}
	// The last-run image (ps -a reports the exited container) stays visible.
	if !strings.Contains(out, "1.0") {
		t.Errorf("STOPPED row lost the last-run tag 1.0:\n%s", out)
	}

	// Leave the stack stopped: every test (re)deploys its own state first,
	// so no other test depends on what this one leaves behind.
}

// TestMultiHostSelectionE2E proves --host selection end to end (ADR-0012)
// against the real binary and the real fixture host: a two-host config
// (ct-a/ct-b — two names for the SAME endpoint, so selection, not routing,
// is what is under test) must
//
//   - refuse an implicit selection: `status` with no --host exits 1 with
//     the re-wrapped ambiguity hint naming both entries;
//   - select and succeed per name for the host-touching commands: `status
//     --host ct-a` reports the deployed web stack OK, `backup web --host
//     ct-a` runs, and `host check --host ct-b` is green;
//   - keep the purely local `list backups` keyed by the REMOTE-HOSTNAME
//     directory the pull created (the container host's own `uname -n`, as
//     every other backup test asserts), NEVER the ct-a/ct-b aliases — that
//     entry→hostname mapping runs over ssh (`uname -n` at pull time), and a
//     listing never does, so no ct-a directory can exist under backup.dir;
//     `list backups --host ct-a` therefore names the empty miss.
//
// Order-independence: the test writes its OWN two-host config (the shared
// fixture config stays legacy single-host) pointing both entries at the
// fixture's endpoint, key, and known_hosts, and gives backup its own local
// dir and remote_dir (~/backups/ctmgr-multihost) — no other test's backup
// or retention domain is touched, and no other test reads this config.
// Final stack state: web deployed and left RUNNING at 1.0 (as deployWebStack
// leaves it) — every other test (re)deploys its own stack state first, so
// this cannot surprise them either.
func TestMultiHostSelectionE2E(t *testing.T) {
	fx := suite(t)
	deployWebStack(t, fx, "1.0")
	hostname := remoteHostname(t, fx)

	// The two-host config. Both entries share the fixture's endpoint, key,
	// and known_hosts (config.Load existence-checks those files, and they
	// already exist); backup gets its own local dir under the fixture temp
	// dir and its own remote_dir, keeping this test's backup and retention
	// domain private (see the file comment on same-minute collisions).
	cfgPath := filepath.Join(fx.tmp, "config-multihost.yaml")
	keyAbs := filepath.Join(fx.keysDir, "id_ed25519")
	knownHosts := filepath.Join(fx.tmp, "known_hosts")
	multiDir := filepath.Join(fx.tmp, "backups-multihost")
	entry := func(name string) string {
		return fmt.Sprintf("  %s:\n"+
			"    address: 127.0.0.1:%d\n"+
			"    user: root\n"+
			"    key: %s\n"+
			"    known_hosts: %s\n", name, fx.sshPort, keyAbs, knownHosts)
	}
	cfgYAML := "hosts:\n" + entry("ct-a") + entry("ct-b") +
		"stacks_dir: containers\n" +
		"backup:\n" +
		"  dir: " + multiDir + "\n" +
		"  remote_dir: ~/backups/ctmgr-multihost\n"
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	// ---- no flag: implicit selection is ambiguous → exit 1 + the hint ----
	_, stderr, code := fx.runBinaryConfig(t, cfgPath, "status")
	if code != 1 {
		t.Fatalf("status without --host on a two-host config exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, stderr, stderr)
	}
	// The hint is re-wrapped at the cmd layer (selectHostView) around
	// config.ErrAmbiguousHost, naming the configured entries in the exact
	// --host a|b form a user can copy.
	if !strings.Contains(stderr, "config defines multiple hosts") ||
		!strings.Contains(stderr, "--host ct-a|ct-b") {
		t.Errorf("ambiguity error lacks the actionable --host hint:\nstderr:\n%s", stderr)
	}

	// ---- --host ct-a: status selects and reports the deployed stack ----
	var sout string
	var statusExit int
	for i := 0; ; i++ {
		sout, _, statusExit = fx.runBinaryConfig(t, cfgPath, "status", "--host", "ct-a")
		if statusExit == 0 || i == 4 {
			break
		}
		t.Logf("status --host ct-a attempt %d exit = %d, retrying to absorb the up -d → compose ps race:\n%s", i+1, statusExit, sout)
		time.Sleep(2 * time.Second)
	}
	if statusExit != 0 {
		t.Fatalf("status --host ct-a exit = %d, want 0\nstdout:\n%s", statusExit, sout)
	}
	assertRow(t, sout, "web", "1.0", "OK")

	// ---- backup web --host ct-a: the selection reaches the backup flow ----
	out, stderr, code := fx.runBinaryConfig(t, cfgPath, "backup", "web", "--host", "ct-a")
	if code != 0 {
		t.Fatalf("backup web --host ct-a exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out, stderr)
	}
	if !strings.Contains(out, "✓ web ") || !strings.Contains(out, "1 ok, 0 failed") {
		t.Errorf("backup output does not read as a successful single-stack backup:\n%s", out)
	}
	name := filepath.Base(newestTarballUnder(t, filepath.Join(multiDir, hostname, "web"), hostname, "web"))
	assertRemoteCopy(t, fx, "~/backups/ctmgr-multihost", name)

	// ---- list backups: the LOCAL view is hostname-keyed, never aliased ----
	// The tarball was pulled into <backup.dir>/<uname -n>/web/ — the remote
	// hostname captured at pull time. The config's ct-a alias never enters
	// that path: it exists only in the config, and mapping it to a hostname
	// would require SSH that a purely local listing refuses to do.
	lout, lstderr, lcode := fx.runBinaryConfig(t, cfgPath, "list", "backups")
	if lcode != 0 {
		t.Fatalf("list backups exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", lcode, lout, lstderr)
	}
	if !strings.Contains(lout, hostname+"/web:") || !strings.Contains(lout, name) {
		t.Errorf("list backups does not show the remote-hostname group with its tarball (want %s/web: and %s):\n%s", hostname, name, lout)
	}
	if strings.Contains(lout, "ct-a/") {
		t.Errorf("list backups shows a ct-a/ group; the config alias must never appear as a backup directory:\n%s", lout)
	}
	// And filtering by the alias names the miss (the alias is not a local
	// directory name — the zero-groups message says so, exit 0).
	mout, mstderr, mcode := fx.runBinaryConfig(t, cfgPath, "list", "backups", "--host", "ct-a")
	if mcode != 0 {
		t.Fatalf("list backups --host ct-a exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", mcode, mout, mstderr)
	}
	if !strings.Contains(mout, "no backups for host 'ct-a'") {
		t.Errorf("list backups --host ct-a does not name the empty miss:\n%s", mout)
	}

	// ---- host check --host ct-b: the second entry selects and is green ----
	hout, _, hcode := fx.runBinaryConfig(t, cfgPath, "host", "check", "--host", "ct-b")
	if hcode != 0 {
		t.Fatalf("host check --host ct-b exit = %d, want 0\nstdout:\n%s", hcode, hout)
	}
	for _, want := range []string{"✓ whoami", "✓ docker CLI", "✓ docker compose", "✓ stacks dir", "✓ tar"} {
		if !strings.Contains(hout, want) {
			t.Errorf("host check --host ct-b output lacks %q:\n%s", want, hout)
		}
	}
	if strings.Contains(hout, "✗") {
		t.Errorf("host check --host ct-b reported a failed probe:\n%s", hout)
	}
}

// ---- fixture-facing helpers ----

// fxExec runs a shell script in the fixture host container (hostExec) with a
// fresh timeout, failing the test on transport error and returning stdout.
func fxExec(t *testing.T, fx *fixture, script string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	out, err := fx.hostExec(ctx, script)
	if err != nil {
		t.Fatalf("hostExec %q: %v\n%s", script, err, out)
	}
	return out
}

// runSSH runs a script on the fixture host through the same SSH layer the
// real binary uses (config.Load + ssh.Connect). Transport errors fail the
// test; the remote exit code is returned for the caller to assert (probe
// commands deliberately use non-zero exits as their "no" answer).
func runSSH(t *testing.T, fx *fixture, script string) (string, int) {
	t.Helper()
	cfg, err := config.Load(fx.cfgPath)
	if err != nil {
		t.Fatalf("load fixture config: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	client, err := ssh.Connect(ctx, cfg.Host)
	if err != nil {
		t.Fatalf("ssh connect: %v", err)
	}
	defer func() { _ = client.Close() }()
	res, err := client.Run(ctx, script)
	if err != nil {
		t.Fatalf("ssh run %q: %v (stderr: %s)", script, err, strings.TrimSpace(res.Stderr))
	}
	return res.Stdout, res.ExitCode
}

// remoteHostname reads the fixture host's hostname the way the backup flow
// does — `uname -n` via hostExec (the same container SSH sessions land in) —
// and sanitizes it with the production sanitizer, so test expectations and
// binary-built tarball names always agree.
func remoteHostname(t *testing.T, fx *fixture) string {
	t.Helper()
	host := backup.SanitizeHostname(strings.TrimSpace(fxExec(t, fx, "uname -n")), "")
	if host == "" || host == "unknown-host" {
		t.Fatalf("unexpected fixture hostname output")
	}
	return host
}

// remoteEnv reads the web stack's remote .env through the SSH layer (the
// same relative stacks_dir path production commands use).
func remoteEnv(t *testing.T, fx *fixture) string {
	t.Helper()
	out, code := runSSH(t, fx, "cat "+ssh.QuotePOSIX("containers/web/.env"))
	if code != 0 {
		t.Fatalf("cat containers/web/.env exit = %d\n%s", code, out)
	}
	return out
}

// remoteStackEnv reads any stack's remote .env through the SSH layer (the
// same relative stacks_dir path production commands use) — the
// stack-parameterized generalization of remoteEnv.
func remoteStackEnv(t *testing.T, fx *fixture, stack string) string {
	t.Helper()
	out, code := runSSH(t, fx, "cat "+ssh.QuotePOSIX("containers/"+stack+"/.env"))
	if code != 0 {
		t.Fatalf("cat containers/%s/.env exit = %d\n%s", stack, code, out)
	}
	return out
}

// remoteSidecarExists reports whether the web stack's rollback sidecar
// exists on the container host.
func remoteSidecarExists(t *testing.T, fx *fixture) bool {
	t.Helper()
	_, code := runSSH(t, fx, "test -e "+ssh.QuotePOSIX("containers/web/.ctmgr-rollback.env"))
	return code == 0
}

// remoteSidecarMode returns the sidecar's remote permission bits (stat -c %a).
func remoteSidecarMode(t *testing.T, fx *fixture) string {
	t.Helper()
	out, code := runSSH(t, fx, "stat -c '%a' "+ssh.QuotePOSIX("containers/web/.ctmgr-rollback.env"))
	if code != 0 {
		t.Fatalf("stat on the rollback sidecar exit = %d\n%s", code, out)
	}
	return strings.TrimSpace(out)
}

// webContainerField inspects the running web container (located by its
// compose project/service labels on the dind engine) and returns one field
// via the given Go template.
func webContainerField(t *testing.T, fx *fixture, format string) string {
	t.Helper()
	script := "cid=$(docker ps -q --filter 'label=com.docker.compose.project=web' --filter 'label=com.docker.compose.service=web' | head -n 1); " +
		"[ -n \"$cid\" ] || { echo 'no running web container on the fixture engine' >&2; exit 1; }; " +
		"docker inspect --format '" + format + "' \"$cid\""
	return strings.TrimSpace(fxExec(t, fx, script))
}

// webRunningImage returns the image reference the running web container was
// created from.
func webRunningImage(t *testing.T, fx *fixture) string {
	t.Helper()
	return webContainerField(t, fx, "{{.Config.Image}}")
}

// assertStackUp proves the web stack is running again through the exact
// compose invocation shape production uses.
func assertStackUp(t *testing.T, fx *fixture, image string) {
	t.Helper()
	out, code := runSSH(t, fx, core.ComposeCommand("containers/web", "compose.yml", "ps"))
	if code != 0 {
		t.Fatalf("docker compose ps exit = %d, want 0\n%s", code, out)
	}
	if !strings.Contains(out, image) {
		t.Errorf("docker compose ps after the backup does not show running %s:\n%s", image, out)
	}
}

// stackBackupOverrideConfig writes a derived fixture config carrying a
// per-stack backup override for stack (raw YAML field lines under
// stacks.<stack>.backup) and returns its path. The shared fixture config
// stays untouched, so the override scopes one test's backup run (its own
// remote retention domain) without changing what any other test sees.
func stackBackupOverrideConfig(t *testing.T, fx *fixture, name, stack string, fields ...string) string {
	t.Helper()
	base, err := os.ReadFile(fx.cfgPath)
	if err != nil {
		t.Fatalf("read fixture config: %v", err)
	}
	var b strings.Builder
	b.Write(base)
	b.WriteString("stacks:\n  " + stack + ":\n    backup:\n")
	for _, f := range fields {
		b.WriteString("      " + f + "\n")
	}
	path := filepath.Join(fx.tmp, "config-"+name+".yaml")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(path); err != nil {
		t.Fatalf("derived config %s does not load: %v", path, err)
	}
	return path
}

// tarballNamePattern mirrors the production matcher (internal/backup's
// tarballNameRe): an anchored <host>_<stack>_<YYYYMMDD-HHmm>[_<TZ>].tar.gz.
// Tests assert against the same shape so a naming change breaks loudly here
// too.
func tarballNamePattern(hostname, stack string) *regexp.Regexp {
	return regexp.MustCompile(`^` +
		regexp.QuoteMeta(hostname) + `_` +
		regexp.QuoteMeta(stack) + `_` +
		`\d{8}-\d{4}(_(UTC|[A-Za-z][A-Za-z0-9+-]*|[-+]\d{4}))?\.tar\.gz$`)
}

// newestLocalTarball returns the most recently modified local tarball under
// <backup.dir>/<hostname>/<stack>/ whose name matches the production naming
// pattern — the tarball the just-finished backup pulled (earlier tests may
// have left older ones behind; the newest is this test's). Tests with their
// own backup dir (the multi-host e2e config) use newestTarballUnder.
func newestLocalTarball(t *testing.T, fx *fixture, hostname, stack string) string {
	t.Helper()
	return newestTarballUnder(t, filepath.Join(fx.backupsDir, hostname, stack), hostname, stack)
}

// newestTarballUnder is newestLocalTarball over an explicit backup tree
// (<dir> is already the per-host, per-stack level).
func newestTarballUnder(t *testing.T, dir, hostname, stack string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("list local backup dir %s: %v", dir, err)
	}
	re := tarballNamePattern(hostname, stack)
	best, bestMod := "", time.Time{}
	for _, e := range entries {
		if e.IsDir() || !re.MatchString(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		if best == "" || info.ModTime().After(bestMod) {
			best, bestMod = filepath.Join(dir, e.Name()), info.ModTime()
		}
	}
	if best == "" {
		t.Fatalf("no tarball matching the naming pattern under %s", dir)
	}
	return best
}

// assertLocalTarball asserts the on-disk guarantees one real backup makes
// (ADR-0004) and returns the tarball's file name: a file under
// <backup.dir>/<hostname>/<stack>/ whose name matches the naming pattern,
// mode 0600 (the .env may hold plaintext secrets), non-empty, and containing
// the stack's compose.yml (image line intact) and .env (expected IMG_TAG
// inside). The "non-trivial size" requirement is made byte-exact by content
// rather than a size floor: a gzip of a two-file stack dir is far too small
// for a stable byte threshold, but a missing or gutted member is a real
// defect the content assertions catch.
func assertLocalTarball(t *testing.T, fx *fixture, hostname, stack, wantTag string) string {
	t.Helper()
	path := newestLocalTarball(t, fx, hostname, stack)
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o600 {
		t.Errorf("local tarball %s mode = %04o, want 0600", path, got)
	}
	if fi.Size() <= 0 {
		t.Errorf("local tarball %s is empty", path)
	}
	members := tarGzMembers(t, path)
	compose, hasCompose := members["compose.yml"]
	if !hasCompose {
		t.Errorf("local tarball %s lacks a compose.yml member; members: %s", path, memberList(members))
	} else if !strings.Contains(compose, "registry:5000/itests/web") {
		t.Errorf("tarball compose.yml lost the image line; content:\n%s", compose)
	}
	env, hasEnv := members[".env"]
	if !hasEnv {
		t.Errorf("local tarball %s lacks a .env member; members: %s", path, memberList(members))
	} else if !strings.Contains(env, "IMG_TAG="+wantTag) {
		t.Errorf("tarball .env lacks IMG_TAG=%s; content: %q", wantTag, env)
	}
	return filepath.Base(path)
}

// tarGzMembers reads a .tar.gz locally and returns its regular-file members
// by base name with their content (stack dirs hold small text files).
func tarGzMembers(t *testing.T, path string) map[string]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("%s is not a gzip stream: %v", path, err)
	}
	defer func() { _ = zr.Close() }()
	tr := tar.NewReader(zr)
	members := map[string]string{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("reading %s: %v", path, err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		content, err := io.ReadAll(io.LimitReader(tr, 1<<20))
		if err != nil {
			t.Fatalf("reading member %s of %s: %v", hdr.Name, path, err)
		}
		members[filepath.Base(hdr.Name)] = string(content)
	}
	if len(members) == 0 {
		t.Fatalf("%s contains no regular files", path)
	}
	return members
}

// memberList renders a tar member map's names for error messages.
func memberList(m map[string]string) string {
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// assertRemoteCopy asserts the container host holds the remote copy of the
// backup, with the same permission contract the local copy carries
// (ADR-0004; M5.2 review M1): the remote backup dir lists the tarball name,
// the tarball itself is 0600 (plaintext secrets must not inherit the remote
// umask's world-read), and the backup dir is 0700. The remote layout is
// flat — remoteFilePath joins remote_dir and the tarball name (the local
// layout is the host-major <hostname>/<stack>/ tree).
func assertRemoteCopy(t *testing.T, fx *fixture, remoteDir, name string) {
	t.Helper()
	out := fxExec(t, fx, "ls -1 "+remoteDir)
	if !strings.Contains(out, name) {
		t.Errorf("remote backup dir %s does not list %s; listing:\n%s", remoteDir, name, out)
	}
	// The remote tarball's mode: exactly 0600 (the umask-077 subshell that
	// created it), never 0644.
	if mode := fxExec(t, fx, "stat -c '%a' "+remoteDir+"/"+ssh.QuotePOSIX(name)); strings.TrimSpace(mode) != "600" {
		t.Errorf("remote tarball %s/%s mode = %q, want 600 (CWE-732: plaintext secrets)", remoteDir, name, strings.TrimSpace(mode))
	}
	// The remote backup dir's mode: exactly 0700 (mkdir -m 700 -p).
	if mode := fxExec(t, fx, "stat -c '%a' "+remoteDir); strings.TrimSpace(mode) != "700" {
		t.Errorf("remote backup dir %s mode = %q, want 700 (CWE-732)", remoteDir, strings.TrimSpace(mode))
	}
}

// assertListBackupsGroup asserts `ctmgr list backups <stack>` renders the
// (hostname, stack) group header and the tarball entry.
func assertListBackupsGroup(t *testing.T, fx *fixture, hostname, stack, name string) {
	t.Helper()
	out, stderr, code := fx.runBinary(t, "list", "backups", stack)
	if code != 0 {
		t.Fatalf("ctmgr list backups %s exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", stack, code, out, stderr)
	}
	if !strings.Contains(out, hostname+"/"+stack+":") {
		t.Errorf("list backups output lacks the %s/%s group header:\n%s", hostname, stack, out)
	}
	if !strings.Contains(out, name) {
		t.Errorf("list backups output lacks tarball %s:\n%s", name, out)
	}
}

// assertIn fails the test unless want appears (as an exact element) in list.
func assertIn(t *testing.T, what string, list []string, want string) {
	t.Helper()
	for _, s := range list {
		if s == want {
			return
		}
	}
	t.Errorf("%s: %q missing (kept: %s)", what, want, strings.Join(list, ", "))
}

// assertNotIn fails the test if unwanted appears (as an exact element) in
// list.
func assertNotIn(t *testing.T, what string, list []string, unwanted string) {
	t.Helper()
	for _, s := range list {
		if s == unwanted {
			t.Errorf("%s: %q should have been pruned (kept: %s)", what, unwanted, strings.Join(list, ", "))
			return
		}
	}
}
