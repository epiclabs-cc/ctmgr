package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/epiclabs-cc/ctmgr/internal/config"
)

// The stop-start command contract. Every path derived from config or remote
// output is QuotePOSIX-quoted; the ps command string is exactly the one
// core.ProjectImages issues (ps -a, ADR-0003 amendment) — and since the
// M5.2-review-L5 fix it is ONE shared command: the pre-stop drift/status
// probe (ps -a: a stopped stack must be visible as its own state) and the
// post-restart verification (ps -a, but requiring a container whose State is
// "running": a crash-looping container is still LISTED while restarting and
// must not verify) issue the same string. The distinction lives in the
// parsing, not the command. The ps appears once as the status probe (before
// the stop) and once per verification attempt after the restart, so the fake
// answers the FIRST call (the status probe) from a queued one-shot result
// and later calls from their own queued/static answers unless they can share.
const (
	cmdProbeCompose = "if [ -f 'containers/web/compose.yml' ]; then echo compose.yml; elif [ -f 'containers/web/docker-compose.yml' ]; then echo docker-compose.yml; fi"
	cmdLSStacks     = "ls -1 'containers'"
	cmdCatEnv       = "cat 'containers/web/.env'"
	// cmdPs is BOTH the drift/status probe (before the stop) and the
	// post-restart verification: `docker compose ps -a --format json`,
	// parsed by core.ProjectImages.
	cmdPs   = "cd 'containers/web' && docker compose -f 'compose.yml' ps -a --format json"
	cmdStop = "cd 'containers/web' && docker compose -f 'compose.yml' stop"
	cmdUp   = "cd 'containers/web' && docker compose -f 'compose.yml' up -d"
	// cmdUsedVars is the compose-variable scan of the per-var status
	// (ADR-0003 amendment): exactly the command core.UsedVars issues for
	// web's compose.yml, which interpolates ${IMG_TAG}.
	cmdUsedVars = `grep -oE '\$\{[A-Za-z_][A-Za-z0-9_]*\}' 'containers/web/compose.yml'`
)

// stopStartCfg is testCfg with the stop-start mode selected.
func stopStartCfg(t *testing.T) config.Config {
	t.Helper()
	cfg := testCfg(t)
	cfg.Backup.Mode = config.ModeStopStart
	return cfg
}

// psLine is one `docker compose ps -a --format json` object (NDJSON shape)
// with the container running: compose's "State":"running" is what BOTH
// consumers key on now — the status probe treats unknown State as NOT
// running, and the post-restart verification (M5.2 review L5) requires at
// least one running-state container.
func psLine(image string) string {
	return psStateLine(image, "running")
}

// psStateLine is one ps -a object with an explicit State — e.g.
// "restarting" for a crash-looping container, which compose still LISTS but
// which must never pass the restart verification.
func psStateLine(image, state string) string {
	return `{"Service":"web","Name":"web-1","Image":"` + image + `","State":"` + state + `"}` + "\n"
}

// envIMGTag is .env content with a configured tag.
const envIMGTag = "IMG_TAG=1.2.3\n"

// stopStartBase wires the pre-stop part of the flow: the compose-file probe,
// the drift/status probe (ls + re-probe + .env + ps -a). The status probe's
// ps answer is queued via expectOnce (M5.2 review L5: the status probe and
// the post-restart verification share ONE command string, so the status
// probe's answer is a one-shot; the tests' later expect/expectOnce on cmdPs
// answer the verification attempts). psOut must show a running container
// matching the tag (status OK, no advisory). Tests append the
// stop/tar/restart expectations on top.
func stopStartBase(env, psOut string) *fakeRunner {
	return newFakeRunner().
		expect(cmdProbeCompose, result(0, "compose.yml\n", "")).
		expect(cmdLSStacks, result(0, "web\n", "")).
		expect(cmdProbeCompose, result(0, "compose.yml\n", "")). // re-probed by the status discovery
		expectOnce(cmdPs, result(0, psOut, "")).                 // the status probe (one-shot; see above)
		expect(cmdUsedVars, result(0, "${IMG_TAG}\n", "")).
		expect(cmdCatEnv, result(0, env, ""))
}

// wantStopStartSeq is the full happy-path command sequence: compose-file
// probe, status probe (ls, re-probe, .env, ps -a), stop, then the shared
// tar/pull/retention core, then the restart (up -d, ps). The ps appears
// twice — once as the status probe, once as the post-restart verification —
// with the SAME string (M5.2 review L5: one shared command; the parsing,
// not the command, distinguishes the two consumers).
func wantStopStartSeq() []string {
	return []string{
		cmdProbeCompose,
		cmdLSStacks,
		cmdProbeCompose,
		cmdPs,
		cmdUsedVars,
		cmdCatEnv,
		cmdStop,
		cmdUname,
		cmdMkdir,
		cmdTar,
		cmdLn,
		cmdRmPart,
		cmdCat,
		cmdLs,
		cmdUp,
		cmdPs,
	}
}

func TestRunStopStartHappyPath(t *testing.T) {
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := stopStartCfg(t)
	gz := gzBytes(t, []byte("hello tarball\n"))
	psOut := psLine("nginx:1.2.3")

	f := stopStartBase(envIMGTag, psOut).
		expect(cmdStop, result(0, "", "")).
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(cmdTar, result(0, "", "")).
		expect(cmdLn, result(0, "", "")). // the atomic claim wins
		expect(cmdRmPart, result(0, "", "")).
		expectStream(cmdCat, gz).
		expect(cmdLs, result(0, "", "")).
		expect(cmdUp, result(0, "", "")).
		expect(cmdPs, result(0, psOut, "")) // post-restart verification passes (the status probe consumed the queued one-shot)

	res, err := Run(context.Background(), f, cfg, "web")
	if err != nil {
		t.Fatalf("Run = error %v, want nil", err)
	}
	if res.State != StateOK {
		t.Errorf("State = %v, want ok", res.State)
	}

	// The exact sequence is the contract (see wantStopStartSeq).
	wantSeq := wantStopStartSeq()
	if len(f.ran) != len(wantSeq) {
		t.Fatalf("ran %v, want %v", f.ran, wantSeq)
	}
	for i, c := range wantSeq {
		if f.ran[i] != c {
			t.Errorf("command %d = %q, want %q", i, f.ran[i], c)
		}
	}
	assertNoTildeQuoted(t, f.ran)

	// The pulled tarball landed locally and holds the canned bytes.
	lp := localTarball(cfg)
	data, err := os.ReadFile(lp)
	if err != nil {
		t.Fatalf("read local tarball: %v", err)
	}
	if !bytes.Equal(data, gz) {
		t.Errorf("local file content differs from the canned pull (%d vs %d bytes)", len(data), len(gz))
	}

	// Status was OK, so Detail is exactly the summary line — no advisory.
	wantDetail := fmt.Sprintf("backup of web ok: pulled host1_web_20261207-0905_UTC.tar.gz; 1 tarball(s), %d bytes total locally", len(gz))
	if res.Detail != wantDetail {
		t.Errorf("Detail = %q, want %q", res.Detail, wantDetail)
	}
	if res.LocalPath != lp {
		t.Errorf("LocalPath = %q, want %q", res.LocalPath, lp)
	}
}

func TestRunStopStartNoComposeFile(t *testing.T) {
	// A directory without a compose file is not a stack: refuse before any
	// stop, before any status probe.
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := stopStartCfg(t)
	f := newFakeRunner().expect(cmdProbeCompose, result(0, "", ""))

	res, err := Run(context.Background(), f, cfg, "web")
	if err == nil || !strings.Contains(err.Error(), "no compose.yml or docker-compose.yml in containers/web") {
		t.Fatalf("Run = (%v, %v), want the not-a-stack error", res, err)
	}
	if res.State != StateError {
		t.Errorf("State = %v, want error", res.State)
	}
	if len(f.ran) != 1 || f.ran[0] != cmdProbeCompose {
		t.Errorf("ran %v, want only the compose-file probe", f.ran)
	}
}

func TestRunStopStartStopFailureAbortsBeforeTar(t *testing.T) {
	// A failed stop must abort BEFORE any tar: no remote file, no local
	// file, and the error is loud about what did (not) happen.
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := stopStartCfg(t)
	psOut := psLine("nginx:1.2.3")
	f := stopStartBase(envIMGTag, psOut).
		expect(cmdStop, result(1, "", "error while creating mount source path"))

	res, err := Run(context.Background(), f, cfg, "web")
	if err == nil {
		t.Fatal("Run = nil error, want the stop failure")
	}
	if res.State != StateError {
		t.Errorf("State = %v, want error", res.State)
	}
	if !strings.Contains(err.Error(), "docker compose stop failed") ||
		!strings.Contains(err.Error(), "nothing was backed up and the stack is unchanged") ||
		!strings.Contains(err.Error(), "exit 1") {
		t.Errorf("err = %v, want the loud stop-failure message with the exit code", err)
	}

	// The log must end at the stop: no hostname, no mkdir, no tar, no cat.
	wantSeq := []string{cmdProbeCompose, cmdLSStacks, cmdProbeCompose, cmdPs, cmdUsedVars, cmdCatEnv, cmdStop}
	if len(f.ran) != len(wantSeq) {
		t.Fatalf("ran %v, want exactly %v", f.ran, wantSeq)
	}
	for i, c := range wantSeq {
		if f.ran[i] != c {
			t.Errorf("command %d = %q, want %q", i, f.ran[i], c)
		}
	}
	if _, statErr := os.Stat(localTarball(cfg)); !os.IsNotExist(statErr) {
		t.Errorf("local tarball exists after stop failure (stat err %v), want none", statErr)
	}
	if _, statErr := os.Stat(filepath.Dir(localTarball(cfg))); !os.IsNotExist(statErr) {
		t.Errorf("local backup dir exists after stop failure (stat err %v), want none", statErr)
	}
}

func TestRunStopStartTarFailureRestartsStack(t *testing.T) {
	// If the tar core fails AFTER the stop, the stack must not be left down
	// silently (ADR-0004): one best-effort up -d, and the error says so.
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := stopStartCfg(t)
	psOut := psLine("nginx:1.2.3")
	f := stopStartBase(envIMGTag, psOut).
		expect(cmdStop, result(0, "", "")).
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(cmdTar, result(1, "", "tar: containers/web: Cannot open: No such file or directory")).
		expect(cmdRmPart, result(0, "", "")). // best-effort staging-file cleanup
		expect(cmdUp, result(0, "", ""))      // best-effort restart

	res, err := Run(context.Background(), f, cfg, "web")
	if err == nil {
		t.Fatal("Run = nil error, want the tar failure")
	}
	if res.State != StateError {
		t.Errorf("State = %v, want error", res.State)
	}
	if !strings.Contains(err.Error(), "tar failed (exit 1)") {
		t.Errorf("err = %v, want the tar failure as the headline", err)
	}
	if !strings.Contains(err.Error(), "the stack was stopped for the backup and has been brought back up") {
		t.Errorf("err = %v, want the restart notice", err)
	}
	// Exactly one best-effort up -d, and no pull ever started.
	ups, cats := 0, 0
	for _, c := range f.ran {
		switch c {
		case cmdUp:
			ups++
		case cmdCat:
			cats++
		}
	}
	if ups != 1 {
		t.Errorf("up -d issued %d times, want exactly the one best-effort restart", ups)
	}
	if cats != 0 {
		t.Errorf("cat issued after tar failure: %d times", cats)
	}
	if _, statErr := os.Stat(localTarball(cfg)); !os.IsNotExist(statErr) {
		t.Errorf("local tarball exists after tar failure (stat err %v), want none", statErr)
	}
}

func TestRunStopStartTarFailureAndRestartFails(t *testing.T) {
	// The worst case — backup failed AND the restart failed — must scream
	// about the stack in the error text.
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := stopStartCfg(t)
	psOut := psLine("nginx:1.2.3")
	f := stopStartBase(envIMGTag, psOut).
		expect(cmdStop, result(0, "", "")).
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(cmdTar, result(1, "", "tar: cannot open")).
		expect(cmdRmPart, result(0, "", "")). // best-effort staging-file cleanup
		expect(cmdUp, result(1, "", "up: network unreachable"))

	_, err := Run(context.Background(), f, cfg, "web")
	if err == nil {
		t.Fatal("Run = nil error, want the combined failure")
	}
	if !strings.Contains(err.Error(), "STACK MAY BE DOWN") ||
		!strings.Contains(err.Error(), "COULD NOT be brought back up") ||
		!strings.Contains(err.Error(), "tar failed (exit 1)") {
		t.Errorf("err = %v, want the tar failure headline plus the loud stack warning", err)
	}
}

func TestRunStopStartUpRetrySucceeds(t *testing.T) {
	// A failed `up -d` buys exactly one automatic retry; the retry brings
	// the stack up and the backup ends ok. Exactly two up -d calls.
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := stopStartCfg(t)
	gz := gzBytes(t, []byte("z"))
	psOut := psLine("nginx:1.2.3")
	f := stopStartBase(envIMGTag, psOut).
		expect(cmdStop, result(0, "", "")).
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(cmdTar, result(0, "", "")).
		expect(cmdLn, result(0, "", "")). // the atomic claim wins
		expect(cmdRmPart, result(0, "", "")).
		expectStream(cmdCat, gz).
		expect(cmdLs, result(0, "", "")).
		expectOnce(cmdUp, result(1, "", "up: daemon error")). // first attempt fails
		expect(cmdUp, result(0, "", "")).                     // retry succeeds
		expect(cmdPs, result(0, psOut, ""))                   // verification passes

	res, err := Run(context.Background(), f, cfg, "web")
	if err != nil {
		t.Fatalf("Run = error %v, want nil", err)
	}
	if res.State != StateOK {
		t.Errorf("State = %v, want ok", res.State)
	}
	ups := 0
	for _, c := range f.ran {
		if c == cmdUp {
			ups++
		}
	}
	if ups != 2 {
		t.Errorf("up -d issued %d times, want exactly two (attempt + retry)", ups)
	}
	// A failed up skips the ps; the verification ps runs once. The status
	// probe (ps -a, the SAME command string) ran before the stop.
	if got := countCmd(f.ran, cmdPs); got != 2 {
		t.Errorf("ps -a issued %d times, want 2 (status probe + one verification)", got)
	}
	// No advisory (status was OK), no stack-down line.
	if strings.Contains(res.Detail, "advisory") || strings.Contains(res.Detail, "STACK MAY BE DOWN") {
		t.Errorf("Detail = %q, want the plain summary only", res.Detail)
	}
}

func TestRunStopStartEmptyPsDrivesRetry(t *testing.T) {
	// An EMPTY ps after a successful up is a verification failure: it must
	// drive the retry (up -d again, ps again), not pass silently. The fake
	// answers the status probe first, then an empty verification, then a
	// running one.
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := stopStartCfg(t)
	gz := gzBytes(t, []byte("z"))
	psOK := psLine("nginx:1.2.3")
	f := stopStartBase(envIMGTag, psOK).
		expect(cmdStop, result(0, "", "")).
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(cmdTar, result(0, "", "")).
		expect(cmdLn, result(0, "", "")). // the atomic claim wins
		expect(cmdRmPart, result(0, "", "")).
		expectStream(cmdCat, gz).
		expect(cmdLs, result(0, "", "")).
		expectOnce(cmdPs, result(0, "", "")). // queued AFTER the status probe's one-shot: first verification sees nothing running → drives the retry
		expect(cmdUp, result(0, "", "")).     // both ups succeed
		expect(cmdPs, result(0, psOK, ""))    // the second verification falls back to the static running answer

	res, err := Run(context.Background(), f, cfg, "web")
	if err != nil {
		t.Fatalf("Run = error %v, want nil", err)
	}
	if res.State != StateOK {
		t.Errorf("State = %v, want ok (the retry brought the stack up)", res.State)
	}
	// The full sequence must end up, ps, up, ps: the empty ps drove a second
	// up + ps pair.
	wantTail := []string{cmdUp, cmdPs, cmdUp, cmdPs}
	if len(f.ran) < len(wantTail) {
		t.Fatalf("ran %v, want at least the retry tail %v", f.ran, wantTail)
	}
	tail := f.ran[len(f.ran)-len(wantTail):]
	for i, c := range wantTail {
		if tail[i] != c {
			t.Errorf("tail command %d = %q, want %q", i, tail[i], c)
		}
	}
	if got := countCmd(f.ran, cmdUp); got != 2 {
		t.Errorf("up -d issued %d times, want two", got)
	}
}

func TestRunStopStartEmptyPsTwiceIsStackDown(t *testing.T) {
	// Empty ps on both attempts: the stack is not running again, and that
	// must be LOUD — StateStackDown with a Detail that names the safety net.
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := stopStartCfg(t)
	gz := gzBytes(t, []byte("z"))
	psOK := psLine("nginx:1.2.3")
	f := stopStartBase(envIMGTag, psOK).
		expect(cmdStop, result(0, "", "")).
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(cmdTar, result(0, "", "")).
		expect(cmdLn, result(0, "", "")). // the atomic claim wins
		expect(cmdRmPart, result(0, "", "")).
		expectStream(cmdCat, gz).
		expect(cmdLs, result(0, "", "")).
		expect(cmdUp, result(0, "", "")).     // both ups "succeed"…
		expectOnce(cmdPs, result(0, "", "")). // first verification: nothing running → drives the retry
		expect(cmdPs, result(0, "", ""))      // second verification: still nothing running

	res, err := Run(context.Background(), f, cfg, "web")
	if err != nil {
		t.Fatalf("Run = error %v, want a Result, not an error", err)
	}
	if res.State != StateStackDown {
		t.Errorf("State = %v, want stack-down", res.State)
	}
	if res.State.String() != "stack-down" {
		t.Errorf("State.String() = %q, want %q", res.State.String(), "stack-down")
	}

	// The loud Detail: STACK MAY BE DOWN, the local tarball as the safety
	// net, the remote copy.
	if !strings.Contains(res.Detail, "STACK MAY BE DOWN") {
		t.Errorf("Detail = %q, want the STACK MAY BE DOWN headline", res.Detail)
	}
	if !strings.Contains(res.Detail, "local tarball is safe at "+localTarball(cfg)) {
		t.Errorf("Detail = %q, want the local tarball path named as the safety net", res.Detail)
	}
	if !strings.Contains(res.Detail, "a remote copy is at ~/backups/ctmgr/host1_web_20261207-0905_UTC.tar.gz") {
		t.Errorf("Detail = %q, want the remote copy named", res.Detail)
	}

	// The stack-down Result carries LocalPath so cmd can print the safety
	// net's path (the safety-net print) without re-parsing Detail.
	if res.LocalPath != localTarball(cfg) {
		t.Errorf("LocalPath = %q, want %q (the safety net)", res.LocalPath, localTarball(cfg))
	}

	// THE safety net: the local file must still exist, with its bytes.
	data, statErr := os.ReadFile(localTarball(cfg))
	if statErr != nil {
		t.Fatalf("local tarball vanished on the stack-down path: %v", statErr)
	}
	if !bytes.Equal(data, gz) {
		t.Errorf("local tarball content differs from the pulled bytes")
	}
}

func TestRunStopStartUpFailsTwiceIsStackDown(t *testing.T) {
	// A failed up is retried once; the second failure is StateStackDown.
	// No ps is consulted after a failed up (the attempt failed on its own
	// terms), and the safety net is intact.
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := stopStartCfg(t)
	gz := gzBytes(t, []byte("z"))
	psOK := psLine("nginx:1.2.3")
	f := stopStartBase(envIMGTag, psOK).
		expect(cmdStop, result(0, "", "")).
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(cmdTar, result(0, "", "")).
		expect(cmdLn, result(0, "", "")). // the atomic claim wins
		expect(cmdRmPart, result(0, "", "")).
		expectStream(cmdCat, gz).
		expect(cmdLs, result(0, "", "")).
		expect(cmdUp, result(1, "", "up: daemon error")) // both attempts fail

	res, err := Run(context.Background(), f, cfg, "web")
	if err != nil {
		t.Fatalf("Run = error %v, want a Result, not an error", err)
	}
	if res.State != StateStackDown {
		t.Errorf("State = %v, want stack-down", res.State)
	}
	if !strings.Contains(res.Detail, "STACK MAY BE DOWN") {
		t.Errorf("Detail = %q, want the STACK MAY BE DOWN headline", res.Detail)
	}
	if !strings.Contains(res.Detail, "local tarball is safe at "+localTarball(cfg)) {
		t.Errorf("Detail = %q, want the local tarball path", res.Detail)
	}
	if !strings.Contains(res.Detail, "~/backups/ctmgr/host1_web_20261207-0905_UTC.tar.gz") {
		t.Errorf("Detail = %q, want the remote copy", res.Detail)
	}
	if !strings.Contains(res.Detail, "up: daemon error") {
		t.Errorf("Detail = %q, want the last up failure carried for diagnosis", res.Detail)
	}
	if res.LocalPath != localTarball(cfg) {
		t.Errorf("LocalPath = %q, want %q (the safety net)", res.LocalPath, localTarball(cfg))
	}
	// Exactly two up -d calls; the only ps is the pre-stop status probe.
	if got := countCmd(f.ran, cmdUp); got != 2 {
		t.Errorf("up -d issued %d times, want exactly two", got)
	}
	if got := countCmd(f.ran, cmdPs); got != 1 {
		t.Errorf("ps -a issued %d times, want 1 (only the status probe; a failed up is never verified)", got)
	}
	// The safety net must NOT be deleted on this failure.
	if _, statErr := os.Stat(localTarball(cfg)); statErr != nil {
		t.Errorf("local tarball missing on the stack-down path: %v", statErr)
	}
}

func TestRunStopStartCrashLoopIsStackDown(t *testing.T) {
	// M5.2 review L5: a crash-looping container is still LISTED by
	// `docker compose ps -a` while it restarts ("State":"restarting"), so
	// counting ps objects would verify a stack that is not actually up.
	// The verification requires a container whose State is "running"; a
	// listed-but-restarting stack must NOT verify — empty-or-restarting on
	// both attempts ends StateStackDown, loudly.
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := stopStartCfg(t)
	gz := gzBytes(t, []byte("z"))
	psStatus := psLine("nginx:1.2.3")                     // the stack was running before the stop
	psRestart := psStateLine("nginx:1.2.3", "restarting") // crash-looping after the restart
	f := stopStartBase(envIMGTag, psStatus).
		expect(cmdStop, result(0, "", "")).
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(cmdTar, result(0, "", "")).
		expect(cmdLn, result(0, "", "")). // the atomic claim wins
		expect(cmdRmPart, result(0, "", "")).
		expectStream(cmdCat, gz).
		expect(cmdLs, result(0, "", "")).
		expect(cmdUp, result(0, "", "")).            // both ups "succeed"…
		expectOnce(cmdPs, result(0, psRestart, "")). // first verification: listed but "restarting" → drives the retry
		expect(cmdPs, result(0, psRestart, ""))      // second verification: still restarting → stack-down

	res, err := Run(context.Background(), f, cfg, "web")
	if err != nil {
		t.Fatalf("Run = error %v, want a Result, not an error", err)
	}
	if res.State != StateStackDown {
		t.Errorf("State = %v, want stack-down (a crash-looping container is not running)", res.State)
	}
	if !strings.Contains(res.Detail, "STACK MAY BE DOWN") {
		t.Errorf("Detail = %q, want the STACK MAY BE DOWN headline", res.Detail)
	}
	if !strings.Contains(res.Detail, "docker compose ps reports no running containers") {
		t.Errorf("Detail = %q, want the no-running-state cause named", res.Detail)
	}
	if !strings.Contains(res.Detail, "local tarball is safe at "+localTarball(cfg)) {
		t.Errorf("Detail = %q, want the local tarball named as the safety net", res.Detail)
	}
	// Two ups (attempt + retry) and three ps: the pre-stop status probe plus
	// one verification per attempt — the crash-loop never verified.
	if got := countCmd(f.ran, cmdUp); got != 2 {
		t.Errorf("up -d issued %d times, want two", got)
	}
	if got := countCmd(f.ran, cmdPs); got != 3 {
		t.Errorf("ps -a issued %d times, want 3 (status probe + two verifications)", got)
	}
	// The safety net is intact, with its bytes.
	data, statErr := os.ReadFile(localTarball(cfg))
	if statErr != nil {
		t.Fatalf("local tarball vanished on the stack-down path: %v", statErr)
	}
	if !bytes.Equal(data, gz) {
		t.Errorf("local tarball content differs from the pulled bytes")
	}
}

func TestRunStopStartCrashLoopRecoversOnRetry(t *testing.T) {
	// The retry path of the same contract: the first verification sees the
	// container crash-looping ("restarting"), the retry's up -d brings it
	// genuinely up ("running"), and the backup ends ok.
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := stopStartCfg(t)
	gz := gzBytes(t, []byte("z"))
	psStatus := psLine("nginx:1.2.3")                     // running before the stop
	psRestart := psStateLine("nginx:1.2.3", "restarting") // crash-looping on the first verify
	psOK := psLine("nginx:1.2.3")                         // genuinely running on the retry's verify
	f := stopStartBase(envIMGTag, psStatus).
		expect(cmdStop, result(0, "", "")).
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(cmdTar, result(0, "", "")).
		expect(cmdLn, result(0, "", "")). // the atomic claim wins
		expect(cmdRmPart, result(0, "", "")).
		expectStream(cmdCat, gz).
		expect(cmdLs, result(0, "", "")).
		expectOnce(cmdPs, result(0, psRestart, "")). // first verification: restarting → drives the retry
		expect(cmdUp, result(0, "", "")).            // both ups succeed
		expect(cmdPs, result(0, psOK, ""))           // the retry's verification: running → ok

	res, err := Run(context.Background(), f, cfg, "web")
	if err != nil {
		t.Fatalf("Run = error %v, want nil", err)
	}
	if res.State != StateOK {
		t.Errorf("State = %v, want ok (the retry brought the stack genuinely up)", res.State)
	}
	if strings.Contains(res.Detail, "STACK MAY BE DOWN") {
		t.Errorf("Detail = %q, want no stack-down warning", res.Detail)
	}
	// Two ups (attempt + retry) and three ps: status probe + two verifications.
	if got := countCmd(f.ran, cmdUp); got != 2 {
		t.Errorf("up -d issued %d times, want two", got)
	}
	if got := countCmd(f.ran, cmdPs); got != 3 {
		t.Errorf("ps -a issued %d times, want 3 (status probe + two verifications)", got)
	}
}

func TestRunStopStartDriftAdvisory(t *testing.T) {
	// DRIFT is advisory (ADR-0003): the backup proceeds, the warning lands
	// in Detail, and the restart verification is independent of drift.
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := stopStartCfg(t)
	gz := gzBytes(t, []byte("z"))
	psDrift := psLine("nginx:9.9.9") // nothing matches IMG_TAG=1.2.3
	f := stopStartBase(envIMGTag, psDrift).
		expect(cmdStop, result(0, "", "")).
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(cmdTar, result(0, "", "")).
		expect(cmdLn, result(0, "", "")). // the atomic claim wins
		expect(cmdRmPart, result(0, "", "")).
		expectStream(cmdCat, gz).
		expect(cmdLs, result(0, "", "")).
		expect(cmdUp, result(0, "", "")).     // ps sees the (drifting) container: running
		expect(cmdPs, result(0, psDrift, "")) // post-restart verification passes

	res, err := Run(context.Background(), f, cfg, "web")
	if err != nil {
		t.Fatalf("Run = error %v, want nil", err)
	}
	if res.State != StateOK {
		t.Errorf("State = %v, want ok (drift never blocks a backup)", res.State)
	}
	if !strings.Contains(res.Detail, "advisory: drift detected: no running image ends in :1.2.3") {
		t.Errorf("Detail = %q, want the drift advisory", res.Detail)
	}
	if !strings.Contains(res.Detail, "backup of web ok: pulled host1_web_20261207-0905_UTC.tar.gz") {
		t.Errorf("Detail = %q, want the summary line first", res.Detail)
	}
}

func TestRunStopStartUnconfiguredAdvisory(t *testing.T) {
	// UNCONFIGURED is advisory too: no IMG_TAG in .env, backup proceeds.
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := stopStartCfg(t)
	gz := gzBytes(t, []byte("z"))
	psOK := psLine("nginx:1.2.3")
	f := stopStartBase("PORT=8080\n", psOK).
		expect(cmdStop, result(0, "", "")).
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(cmdTar, result(0, "", "")).
		expect(cmdLn, result(0, "", "")). // the atomic claim wins
		expect(cmdRmPart, result(0, "", "")).
		expectStream(cmdCat, gz).
		expect(cmdLs, result(0, "", "")).
		expect(cmdUp, result(0, "", "")).
		expect(cmdPs, result(0, psOK, "")) // post-restart verification passes

	res, err := Run(context.Background(), f, cfg, "web")
	if err != nil {
		t.Fatalf("Run = error %v, want nil", err)
	}
	if res.State != StateOK {
		t.Errorf("State = %v, want ok", res.State)
	}
	if !strings.Contains(res.Detail, "advisory: no IMG_TAG in containers/web/.env") {
		t.Errorf("Detail = %q, want the unconfigured advisory", res.Detail)
	}
}

func TestRunStopStartDriftCheckFailureIsAdvisory(t *testing.T) {
	// A broken status probe must not block the backup either: it degrades to
	// an advisory line and the flow continues.
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := stopStartCfg(t)
	gz := gzBytes(t, []byte("z"))
	f := newFakeRunner().
		expect(cmdProbeCompose, result(0, "compose.yml\n", "")).
		expectErr(cmdLSStacks, errors.New("connection reset by peer")).
		expect(cmdStop, result(0, "", "")).
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(cmdTar, result(0, "", "")).
		expect(cmdLn, result(0, "", "")). // the atomic claim wins
		expect(cmdRmPart, result(0, "", "")).
		expectStream(cmdCat, gz).
		expect(cmdLs, result(0, "", "")).
		expect(cmdUp, result(0, "", "")).
		expect(cmdPs, result(0, psLine("nginx:1.2.3"), ""))

	res, err := Run(context.Background(), f, cfg, "web")
	if err != nil {
		t.Fatalf("Run = error %v, want nil", err)
	}
	if res.State != StateOK {
		t.Errorf("State = %v, want ok", res.State)
	}
	if !strings.Contains(res.Detail, "advisory: drift check skipped: list containers: connection reset by peer") {
		t.Errorf("Detail = %q, want the drift-check-skipped advisory", res.Detail)
	}
}

func TestRunStopStartStateStrings(t *testing.T) {
	if StateStackDown.String() != "stack-down" {
		t.Errorf("StateStackDown.String() = %q, want %q", StateStackDown.String(), "stack-down")
	}
}

// countCmd counts exact command occurrences in ran.
func countCmd(ran []string, cmd string) int {
	n := 0
	for _, c := range ran {
		if c == cmd {
			n++
		}
	}
	return n
}

// TestRunStopStartRecoverySurvivesCallerCancel pins M5.2 review M4: the
// caller's ctx is canceled while the stack is stopped and the tar fails —
// as SIGINT or a keepalive dead-peer self-close would — and the best-effort
// recovery `up -d` must STILL be issued (on its independent, 2-minute-
// bounded context) and succeed. Previously the recovery ran on the canceled
// ctx and failed instantly: the ADR-promised automatic restart was dead
// exactly when it mattered most. The injected failure is the tar command
// whose runner call cancels the caller ctx and returns the wrapped ctx
// error, exactly what the real ssh.Client does on a dead context.
func TestRunStopStartRecoverySurvivesCallerCancel(t *testing.T) {
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := stopStartCfg(t)
	psOut := psLine("nginx:1.2.3")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := stopStartBase(envIMGTag, psOut).
		expect(cmdStop, result(0, "", "")).
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(cmdUp, result(0, "", "")) // the recovery restart, on its own context
	f.onCmd = func(cmd string) {
		if cmd == cmdTar { // the "connection dies" mid-backup
			cancel()
		}
	}

	res, err := Run(ctx, f, cfg, "web")
	if err == nil {
		t.Fatal("Run = nil error, want the tar failure as the headline")
	}
	// The recovery up -d WAS issued despite the canceled caller ctx, and it
	// succeeded: the error says the stack came back up, loudly about the
	// backup failure but not about the stack.
	if got := countCmd(f.ran, cmdUp); got != 1 {
		t.Fatalf("up -d issued %d times, want exactly the one recovery restart", got)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want it to wrap context.Canceled (the tar died with the ctx)", err)
	}
	if !strings.Contains(err.Error(), "tar failed") {
		t.Errorf("err = %v, want the tar failure as the headline", err)
	}
	if !strings.Contains(err.Error(), "the stack was stopped for the backup and has been brought back up") {
		t.Errorf("err = %v, want the recovery-succeeded notice", err)
	}
	if strings.Contains(err.Error(), "COULD NOT be brought back up") {
		t.Errorf("err = %v, want no stack-down warning (the recovery worked)", err)
	}
	if res.State != StateError {
		t.Errorf("State = %v, want error", res.State)
	}
	// The tar failed, so no tarball exists anywhere: the honest outcome.
	if res.LocalPath != "" {
		t.Errorf("LocalPath = %q, want empty (no tarball was produced)", res.LocalPath)
	}
	if _, statErr := os.Stat(localTarball(cfg)); !os.IsNotExist(statErr) {
		t.Errorf("local tarball exists after the failed tar (stat err %v), want none", statErr)
	}
}

// TestRunStopStartRecoveryFailsAfterCancelStillLoud: even when the caller's
// ctx is canceled AND the recovery restart itself fails (on its independent
// context — the canned `up -d` failure proves the attempt ran on a live
// ctx, not the canceled one), the error is loud: STACK MAY BE DOWN and the
// manual `docker compose up -d` guidance. A dead SSH connection fails the
// recovery the same way — the manual command remains the fallback.
func TestRunStopStartRecoveryFailsAfterCancelStillLoud(t *testing.T) {
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := stopStartCfg(t)
	psOut := psLine("nginx:1.2.3")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := stopStartBase(envIMGTag, psOut).
		expect(cmdStop, result(0, "", "")).
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(cmdUp, result(1, "", "up: network unreachable")) // the recovery attempt fails on its own ctx
	f.onCmd = func(cmd string) {
		if cmd == cmdTar {
			cancel()
		}
	}

	res, err := Run(ctx, f, cfg, "web")
	if err == nil {
		t.Fatal("Run = nil error, want the combined failure")
	}
	// The attempt ran — its own failure ("up: network unreachable") is what
	// surfaced, not a "context canceled" from the dead caller ctx.
	if got := countCmd(f.ran, cmdUp); got != 1 {
		t.Fatalf("up -d issued %d times, want the one recovery attempt", got)
	}
	if !strings.Contains(err.Error(), "up: network unreachable") {
		t.Errorf("err = %v, want the recovery attempt's own failure surfaced", err)
	}
	if !strings.Contains(err.Error(), "tar failed") ||
		!strings.Contains(err.Error(), "STACK MAY BE DOWN") ||
		!strings.Contains(err.Error(), "COULD NOT be brought back up") ||
		!strings.Contains(err.Error(), "run `docker compose up -d` manually in containers/web") {
		t.Errorf("err = %v, want the tar headline plus the loud stack warning with the manual command", err)
	}
	if res.State != StateError {
		t.Errorf("State = %v, want error", res.State)
	}
}

// TestRunStopStartRestartSurvivesCallerCancel pins the other half of M4:
// the backup itself SUCCEEDS, the caller's ctx is canceled right after the
// pull (during retention), and restartAndVerify's `up -d` + `ps` verify
// must still run on their independent context — ending StateOK. Previously
// the restart ran on the canceled ctx and failed instantly, turning a good
// backup into a phantom stack-down.
func TestRunStopStartRestartSurvivesCallerCancel(t *testing.T) {
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := stopStartCfg(t)
	gz := gzBytes(t, []byte("z"))
	psOK := psLine("nginx:1.2.3")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := stopStartBase(envIMGTag, psOK).
		expect(cmdStop, result(0, "", "")).
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(cmdTar, result(0, "", "")).
		expect(cmdLn, result(0, "", "")). // the atomic claim wins
		expect(cmdRmPart, result(0, "", "")).
		expectStream(cmdCat, gz).
		expect(cmdUp, result(0, "", "")).
		expect(cmdPs, result(0, psOK, "")) // verification passes on its own ctx
	f.onCmd = func(cmd string) {
		if cmd == cmdLs { // cancel after the pull, during retention
			cancel()
		}
	}

	res, err := Run(ctx, f, cfg, "web")
	if err != nil {
		t.Fatalf("Run = error %v, want nil (the restart must survive the canceled caller ctx)", err)
	}
	if res.State != StateOK {
		t.Errorf("State = %v, want ok", res.State)
	}
	if got := countCmd(f.ran, cmdUp); got != 1 {
		t.Errorf("up -d issued %d times, want exactly one (on the independent context)", got)
	}
	// The verification ps ran (status probe ps -a + one running-only ps):
	// the recovery did not just skip its checks.
	if got := countCmd(f.ran, cmdPs); got != 2 {
		t.Errorf("ps -a issued %d times, want 2 (status probe + restart verification)", got)
	}
	// The backup succeeded: the safety net is the pulled tarball.
	if res.LocalPath != localTarball(cfg) {
		t.Errorf("LocalPath = %q, want %q", res.LocalPath, localTarball(cfg))
	}
	// The retention ls died with the caller's ctx — reported honestly as a
	// warning, never silently swallowed.
	if !strings.Contains(res.Detail, "warning: could not list ~/backups/ctmgr for retention") {
		t.Errorf("Detail = %q, want the honest retention-skipped warning", res.Detail)
	}
}
