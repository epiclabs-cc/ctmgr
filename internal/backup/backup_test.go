package backup

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/epiclabs-cc/ctmgr/internal/config"
	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

// fakeRunner is the canned Runner for backup package tests, matching the
// core package's pattern (ADR-0008): Run results are matched by exact
// command string, unexpected commands fail the test, and every command is
// recorded in order so callers can assert the full sequence.
//
// Like the real ssh.Client, a command whose context is already done fails
// with the wrapped ctx error before any canned answer — so a test that
// cancels the caller's ctx mid-flow exercises exactly what production
// would see.
//
// Stream is canned separately: streamBytes are written to the caller's
// writer (real bytes, so the 0600 file/gzip assertions exercise the actual
// transfer), optionally followed by an error or a non-zero Result.
type fakeRunner struct {
	results     map[string]ssh.Result
	once        map[string][]ssh.Result
	errs        map[string]error
	streamBytes map[string][]byte
	streamErrs  map[string]error
	streamRes   map[string]ssh.Result
	ran         []string
	// onCmd, when set, runs when a command (Run or Stream) is issued,
	// before the ctx check — e.g. to cancel the caller's ctx as a keepalive
	// dead-peer self-close would, mid-flow.
	onCmd func(cmd string)
}

func newFakeRunner() *fakeRunner {
	return &fakeRunner{
		results:     map[string]ssh.Result{},
		once:        map[string][]ssh.Result{},
		errs:        map[string]error{},
		streamBytes: map[string][]byte{},
		streamErrs:  map[string]error{},
		streamRes:   map[string]ssh.Result{},
	}
}

func (f *fakeRunner) expect(cmd string, res ssh.Result) *fakeRunner {
	f.results[cmd] = res
	return f
}

func (f *fakeRunner) expectErr(cmd string, err error) *fakeRunner {
	f.errs[cmd] = err
	return f
}

// expectOnce queues a one-shot result for cmd: the next Run call matching
// cmd consumes it; later calls fall through to the static canned results
// (and then to the unexpected-command error). Lets one command vary across
// repeated calls — e.g. the stop-start ps verification, which must see an
// empty first answer drive the retry and a running second answer pass.
func (f *fakeRunner) expectOnce(cmd string, res ssh.Result) *fakeRunner {
	f.once[cmd] = append(f.once[cmd], res)
	return f
}

func (f *fakeRunner) expectStream(cmd string, data []byte) *fakeRunner {
	f.streamBytes[cmd] = data
	return f
}

func (f *fakeRunner) expectStreamErr(cmd string, data []byte, err error) *fakeRunner {
	f.streamBytes[cmd] = data
	f.streamErrs[cmd] = err
	return f
}

func (f *fakeRunner) expectStreamRes(cmd string, data []byte, res ssh.Result) *fakeRunner {
	f.streamBytes[cmd] = data
	f.streamRes[cmd] = res
	return f
}

func (f *fakeRunner) Run(ctx context.Context, cmd string) (ssh.Result, error) {
	f.ran = append(f.ran, cmd)
	if f.onCmd != nil {
		f.onCmd(cmd)
	}
	if err := ctx.Err(); err != nil {
		return ssh.Result{}, fmt.Errorf("ssh: %q: %w", cmd, err)
	}
	if err, ok := f.errs[cmd]; ok {
		return ssh.Result{}, err
	}
	if q, ok := f.once[cmd]; ok && len(q) > 0 {
		f.once[cmd] = q[1:]
		return q[0], nil
	}
	if res, ok := f.results[cmd]; ok {
		return res, nil
	}
	return ssh.Result{}, errors.New("fakeRunner: unexpected command: " + cmd)
}

func (f *fakeRunner) Stream(ctx context.Context, cmd string, w io.Writer) (ssh.Result, error) {
	f.ran = append(f.ran, cmd)
	if f.onCmd != nil {
		f.onCmd(cmd)
	}
	if err := ctx.Err(); err != nil {
		return ssh.Result{}, fmt.Errorf("ssh: %q: %w", cmd, err)
	}
	if data, ok := f.streamBytes[cmd]; ok {
		if _, err := w.Write(data); err != nil {
			return ssh.Result{}, fmt.Errorf("fakeRunner: writing canned bytes: %w", err)
		}
	}
	if err, ok := f.streamErrs[cmd]; ok {
		return ssh.Result{}, err
	}
	if res, ok := f.streamRes[cmd]; ok {
		return res, nil
	}
	if _, ok := f.streamBytes[cmd]; ok {
		return ssh.Result{}, nil
	}
	return ssh.Result{}, errors.New("fakeRunner: unexpected Stream call: " + cmd)
}

// result is the canned-Result helper (same shape as core's tests).
func result(exit int, stdout, stderr string) ssh.Result {
	return ssh.Result{Stdout: stdout, Stderr: stderr, ExitCode: exit}
}

// testCfg returns a config with the loaded-config defaults applied by hand
// (Run does not apply them — the caller is expected to have loaded through
// config.Load). Dir is a per-test temp dir so tests never write into the
// user's home; RemoteDir keeps the raw ~ that must reach the remote shell
// unexpanded.
func testCfg(t *testing.T) config.Config {
	t.Helper()
	return config.Config{
		Host:      config.HostConfig{Address: "host.example.com:2222", User: "ctmgr", Key: "/k", KnownHosts: "/kh"},
		StacksDir: "containers",
		Backup: config.BackupConfig{
			Dir:        t.TempDir(), // absolute: ExpandPath passes it through
			RemoteDir:  "~/backups/ctmgr",
			Mode:       config.ModeLive,
			Timezone:   "UTC",
			KeepRemote: 7,
		},
	}
}

// pinToken pins the package's staging-token generator (backup.go's
// newPartToken) to tok for the test's duration; t.Cleanup restores the
// real crypto/rand generator so tests never leak state. Every flow test
// must pin it: the exact-contract strings above hard-code testToken, and
// the real generator would produce a different random token per Run.
func pinToken(t *testing.T, tok string) {
	t.Helper()
	orig := newPartToken
	newPartToken = func() (string, error) { return tok, nil }
	t.Cleanup(func() { newPartToken = orig })
}

// Part-name helpers for the dynamic-name tests (fallback hostname,
// dot-only hostname, Berlin timezone): they build the same commands as the
// cmdTar/cmdLn/cmdRmPart contract constants, but for an arbitrary tarball
// name — always carrying the SAME pinned testToken, so the tar/ln/rm
// triple stays consistent (TestPartTokenConsistency pins that property).
func partPath(name string) string {
	return "~/backups/ctmgr/" + name + ".part." + testToken
}

func tarPartCmd(name string) string {
	return "(umask 077; tar czf " + partPath(name) + " -C 'containers/web' .)"
}

func lnClaimCmd(name string) string {
	final := "~/backups/ctmgr/" + name
	return "ln " + partPath(name) + " " + final + " 2>/dev/null || { if [ -f " + final + " ]; then rm -f " + partPath(name) + "; echo 'backup already exists for this minute'; exit 1; fi; rm -f " + partPath(name) + "; echo 'staging claim failed'; exit 1; }"
}

func rmPartCmd(name string) string {
	return "rm -f " + partPath(name)
}

// The remote command contract (ADR-0004, ADR-0002/CWE-78 rules):
//   - remote_dir is allowlisted (config.ValidateRemoteDir: optional leading
//     ~, then [A-Za-z0-9._/-]+), so it is embedded UNQUOTED on purpose —
//     quoting would defeat the remote shell's tilde expansion.
//   - everything else derived from untrusted input is either sanitized
//     (hostname), allowlisted (stack), or QuotePOSIX-quoted.
//
// The exact strings are the contract; a change here must be deliberate.
// The tar→ln→rm triple is the atomic same-minute claim (M5.2 review L4):
// tar writes a unique staging ".part.<token>" name (the token is
// Go-generated, ONE per backup invocation — pinned to testToken here —
// because each Run is a fresh remote session, so the remote shell's $$
// would expand to a different PID per command), `ln` claims the final name
// atomically (EEXIST when it already exists), and the staging link is
// dropped on success.
const (
	testToken = "0a1b2c3d" // the pinned part token: 8 lowercase hex chars
	cmdUname  = "uname -n"
	cmdMkdir  = "[ -d ~/backups/ctmgr ] || mkdir -m 700 -p ~/backups/ctmgr"
	cmdTar    = "(umask 077; tar czf ~/backups/ctmgr/host1_web_20261207-0905_UTC.tar.gz.part." + testToken + " -C 'containers/web' .)"
	// cmdLn is the atomic claim. The failure branch runs only when the ln
	// lost the race or could not link at all; it checks `[ -f <final> ]` to
	// tell the two failure kinds apart — an EEXIST collision (the familiar
	// loud "backup already exists for this minute") vs any OTHER ln failure
	// ("staging claim failed", which aborts before the pull) — and both
	// branches remove the part file remotely and exit 1; the cleanup
	// travels inside the claim command itself.
	cmdLn     = "ln ~/backups/ctmgr/host1_web_20261207-0905_UTC.tar.gz.part." + testToken + " ~/backups/ctmgr/host1_web_20261207-0905_UTC.tar.gz 2>/dev/null || { if [ -f ~/backups/ctmgr/host1_web_20261207-0905_UTC.tar.gz ]; then rm -f ~/backups/ctmgr/host1_web_20261207-0905_UTC.tar.gz.part." + testToken + "; echo 'backup already exists for this minute'; exit 1; fi; rm -f ~/backups/ctmgr/host1_web_20261207-0905_UTC.tar.gz.part." + testToken + "; echo 'staging claim failed'; exit 1; }"
	cmdRmPart = "rm -f ~/backups/ctmgr/host1_web_20261207-0905_UTC.tar.gz.part." + testToken
	cmdCat    = "cat ~/backups/ctmgr/host1_web_20261207-0905_UTC.tar.gz"
	cmdLs     = "ls -1 ~/backups/ctmgr"
)

// gzBytes gzips payload into real gzip bytes: the pull assertions must run
// against a genuine gzip stream, not arbitrary data that merely passes a
// magic-byte check.
func gzBytes(t *testing.T, payload []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(payload); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

// localTarball is the local path Run writes the pulled tarball to:
// host-major — <dir>/<hostname>/<stack>/<name> (ADR-0004, amended
// 2026-12-07).
func localTarball(cfg config.Config) string {
	return filepath.Join(cfg.Backup.Dir, "host1", "web", "host1_web_20261207-0905_UTC.tar.gz")
}

// assertNoTildeQuoted fails if any issued command wrapped the ~-leading
// remote_dir in quotes: quoting would break tilde expansion on the remote
// shell, so the standing rule is that the allowlisted path stays unquoted.
func assertNoTildeQuoted(t *testing.T, ran []string) {
	t.Helper()
	for _, c := range ran {
		if strings.Contains(c, `'~`) || strings.Contains(c, `"~`) {
			t.Errorf("command %q quotes the tilde-leading remote dir; quoting defeats tilde expansion", c)
		}
	}
}

func TestRunHappyPath(t *testing.T) {
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := testCfg(t)
	payload := []byte("hello tarball\n")
	gz := gzBytes(t, payload)

	f := newFakeRunner().
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(cmdTar, result(0, "", "")).
		expect(cmdLn, result(0, "", "")). // the atomic claim wins
		expect(cmdRmPart, result(0, "", "")).
		expectStream(cmdCat, gz).
		expect(cmdLs, result(0, "", "")) // retention: nothing to prune

	res, err := Run(context.Background(), f, cfg, "web")
	if err != nil {
		t.Fatalf("Run = error %v, want nil", err)
	}
	if res.State != StateOK {
		t.Errorf("State = %v, want ok", res.State)
	}
	if res.Stack != "web" {
		t.Errorf("Stack = %q, want web", res.Stack)
	}

	// The exact command sequence is the contract: tar to the staging name,
	// the atomic ln claim, the staging-file removal, then the pull and
	// retention. In particular cmdMkdir must keep the tilde path UNQUOTED
	// (asserted byte-for-byte above, and again below over the whole log).
	wantSeq := []string{cmdUname, cmdMkdir, cmdTar, cmdLn, cmdRmPart, cmdCat, cmdLs}
	if len(f.ran) != len(wantSeq) {
		t.Fatalf("ran %v, want %v", f.ran, wantSeq)
	}
	for i, c := range wantSeq {
		if f.ran[i] != c {
			t.Errorf("command %d = %q, want %q", i, f.ran[i], c)
		}
	}
	assertNoTildeQuoted(t, f.ran)

	// The local file landed at <dir>/<hostname>/<stack>/<name>, holds
	// exactly the pulled bytes, and is 0600 (tarballs carry plaintext
	// secrets, ADR-0004).
	lp := localTarball(cfg)
	fi, err := os.Stat(lp)
	if err != nil {
		t.Fatalf("local tarball: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("local file mode = %v, want 0600", fi.Mode().Perm())
	}
	data, err := os.ReadFile(lp)
	if err != nil {
		t.Fatalf("read local tarball: %v", err)
	}
	if !bytes.Equal(data, gz) {
		t.Errorf("local file content differs from the canned pull (%d vs %d bytes)", len(data), len(gz))
	}

	// The bytes on disk are a real gzip stream that decodes to the payload.
	lf, err := os.Open(lp)
	if err != nil {
		t.Fatalf("open local tarball: %v", err)
	}
	defer func() { _ = lf.Close() }()
	zr, err := gzip.NewReader(lf)
	if err != nil {
		t.Fatalf("local file is not a valid gzip stream: %v", err)
	}
	decoded, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gzip decode: %v", err)
	}
	if !bytes.Equal(decoded, payload) {
		t.Errorf("gzip payload = %q, want %q", decoded, payload)
	}

	// The local hostname/stack directory was created 0700.
	sdi, err := os.Stat(filepath.Join(cfg.Backup.Dir, "host1", "web"))
	if err != nil {
		t.Fatalf("local stack dir: %v", err)
	}
	if !sdi.IsDir() {
		t.Fatalf("local stack path is not a directory")
	}
	if perm := sdi.Mode().Perm(); perm != 0o700 {
		t.Errorf("local stack dir mode = %v, want 0700", perm)
	}

	// REGRESSION (host-major local layout): the local dir's hostname level
	// ALWAYS equals the tarball-name hostname prefix — dir and name are
	// derived from the same sanitized value, so they can never disagree.
	dirHost := filepath.Base(filepath.Dir(filepath.Dir(lp)))
	nameHost, _, _ := strings.Cut(filepath.Base(lp), "_")
	if dirHost != nameHost {
		t.Errorf("local dir hostname %q != tarball-name hostname %q", dirHost, nameHost)
	}

	// Detail names the tarball and summarizes the local state (count/size).
	wantDetail := fmt.Sprintf("backup of web ok: pulled host1_web_20261207-0905_UTC.tar.gz; 1 tarball(s), %d bytes total locally", len(gz))
	if res.Detail != wantDetail {
		t.Errorf("Detail = %q, want %q", res.Detail, wantDetail)
	}

	// LocalPath names the pulled tarball on the local machine.
	if res.LocalPath != lp {
		t.Errorf("LocalPath = %q, want %q", res.LocalPath, lp)
	}
}

func TestRunUnknownModeIsLoud(t *testing.T) {
	// A config that skipped Load's defaults (or carried junk) must fail
	// loudly, never silently default to live.
	cfg := testCfg(t)
	cfg.Backup.Mode = "tar-everything"
	f := newFakeRunner()

	res, err := Run(context.Background(), f, cfg, "web")
	if err == nil || !strings.Contains(err.Error(), `unknown backup mode "tar-everything"`) {
		t.Fatalf("Run = (%v, %v), want the unknown-mode error", res, err)
	}
	if len(f.ran) != 0 {
		t.Errorf("ran %v, want no commands at all", f.ran)
	}
}

func TestRunTarFailure(t *testing.T) {
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := testCfg(t)
	f := newFakeRunner().
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(cmdTar, result(1, "", "tar: containers/web: Cannot open: No such file or directory")).
		expect(cmdRmPart, result(0, "", "")) // best-effort staging-file cleanup

	res, err := Run(context.Background(), f, cfg, "web")
	if err == nil {
		t.Fatal("Run = nil error, want the tar failure")
	}
	if res.State != StateError {
		t.Errorf("State = %v, want error", res.State)
	}
	if !strings.Contains(err.Error(), "tar failed (exit 1)") {
		t.Errorf("err = %v, want the tar exit code", err)
	}
	if !strings.Contains(err.Error(), "Cannot open: No such file or directory") {
		t.Errorf("err = %v, want the remote stderr tail", err)
	}
	// A failure before any pull leaves no tarball behind: LocalPath stays "".
	if res.LocalPath != "" {
		t.Errorf("LocalPath = %q, want empty on the error path", res.LocalPath)
	}

	// A failed tar means no pull: no cat was ever issued. And the part file
	// never escapes: the best-effort staging cleanup ran after the failed
	// tar (M5.2 review L4 — the part name is removed on every failure path).
	for _, c := range f.ran {
		if strings.HasPrefix(c, "cat ") {
			t.Errorf("cat issued after tar failure: %q", c)
		}
	}
	if got := countCmd(f.ran, cmdRmPart); got != 1 {
		t.Errorf("staging-file cleanup issued %d times after the failed tar, want exactly 1", got)
	}
	if _, statErr := os.Stat(filepath.Dir(localTarball(cfg))); !os.IsNotExist(statErr) {
		t.Errorf("local backup dir exists after tar failure (stat err %v), want none", statErr)
	}
}

func TestRunPullStreamError(t *testing.T) {
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := testCfg(t)
	f := newFakeRunner().
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(cmdTar, result(0, "", "")).
		expect(cmdLn, result(0, "", "")).
		expect(cmdRmPart, result(0, "", "")).
		expectStreamErr(cmdCat, []byte("partial-bytes"), errors.New("connection reset by peer"))

	res, err := Run(context.Background(), f, cfg, "web")
	if err == nil {
		t.Fatal("Run = nil error, want the pull failure")
	}
	if res.State != StateError {
		t.Errorf("State = %v, want error", res.State)
	}
	if !strings.Contains(err.Error(), "pull of host1_web_20261207-0905_UTC.tar.gz failed") ||
		!strings.Contains(err.Error(), "connection reset by peer") {
		t.Errorf("err = %v, want the pull cause", err)
	}
	if !strings.Contains(err.Error(), "partial local file removed; remote tarball left in place") {
		t.Errorf("err = %v, want the loud partial-file notice", err)
	}

	// The partial local file must be GONE.
	if _, statErr := os.Stat(localTarball(cfg)); !os.IsNotExist(statErr) {
		t.Errorf("partial local file still exists (stat err %v), want it removed", statErr)
	}
	// The remote tarball is untouched: no retention command AFTER the pull
	// (the staging-file rm runs BEFORE the pull by design — the claim has
	// already happened at that point).
	sawPull := false
	for _, c := range f.ran {
		if c == cmdCat {
			sawPull = true
			continue
		}
		if sawPull && (strings.HasPrefix(c, "rm -f") || strings.HasPrefix(c, "ls -1")) {
			t.Errorf("retention ran after a failed pull: %q", c)
		}
	}
}

func TestRunPullExitNonZero(t *testing.T) {
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := testCfg(t)
	// cat exits 2 (e.g. the file vanished between tar and cat); bytes may
	// still have streamed before the failure — they must not survive.
	f := newFakeRunner().
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(cmdTar, result(0, "", "")).
		expect(cmdLn, result(0, "", "")).
		expect(cmdRmPart, result(0, "", "")).
		expectStreamRes(cmdCat, []byte("partial-bytes"), result(2, "", "cat: missing file"))

	res, err := Run(context.Background(), f, cfg, "web")
	if err == nil {
		t.Fatal("Run = nil error, want the pull failure")
	}
	if res.State != StateError {
		t.Errorf("State = %v, want error", res.State)
	}
	if !strings.Contains(err.Error(), "pull of host1_web_20261207-0905_UTC.tar.gz failed (exit 2)") {
		t.Errorf("err = %v, want the exit code and stderr", err)
	}
	if _, statErr := os.Stat(localTarball(cfg)); !os.IsNotExist(statErr) {
		t.Errorf("partial local file still exists (stat err %v), want it removed", statErr)
	}
}

// TestRunNameCollision pins the atomic same-minute claim (M5.2 review L4).
//
// CONCURRENT-RACE PROPERTY: two ctmgr runs starting in the same minute each
// tar to their OWN staging file — the ".part.$$" suffix carries the remote
// shell's PID, so the staging names cannot collide — and then both attempt
// `ln <part> <final>`. ln fails with EEXIST when the final name already
// exists, so the check-and-claim is ONE atomic kernel step: exactly one run
// wins the ln and its tarball becomes the final name; the loser's failure
// branch removes its staging file and exits 1, which surfaces as this loud
// collision error with no pull and no retention. The atomicity is ln's, not
// this test's: a fake runner cannot replay true kernel-level concurrency,
// so the test pins the CONTRACT (claim-or-fail, part cleaned inside the
// failed claim command, loud error) that makes the real race safe.
func TestRunNameCollision(t *testing.T) {
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := testCfg(t)
	// The claim's failure branch exits 1 (EEXIST simulated via the canned
	// exit code): the tarball for this minute already exists.
	f := newFakeRunner().
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(cmdTar, result(0, "", "")).
		expect(cmdLn, result(1, "backup already exists for this minute\n", ""))

	res, err := Run(context.Background(), f, cfg, "web")
	if err == nil {
		t.Fatal("Run = nil error, want the collision refusal")
	}
	if res.State != StateError {
		t.Errorf("State = %v, want error", res.State)
	}
	if !strings.Contains(err.Error(), "already exists for this minute") {
		t.Errorf("err = %v, want the loud collision message", err)
	}

	// No pull, no retention after a lost claim.
	for _, c := range f.ran {
		if strings.HasPrefix(c, "cat ") || strings.HasPrefix(c, "ls -1") {
			t.Errorf("pull/retention ran despite a lost claim: %q", c)
		}
	}
	// The part file never escapes: the cleanup travels INSIDE the failed
	// claim command (the ln's failure branch rm -f's the part), so no
	// separate cleanup command was needed after it.
	if len(f.ran) == 0 || !strings.Contains(f.ran[len(f.ran)-1], "rm -f ") {
		t.Errorf("claim command %q lacks the in-command part cleanup", f.ran[len(f.ran)-1:])
	}
	wantSeq := []string{cmdUname, cmdMkdir, cmdTar, cmdLn}
	if len(f.ran) != len(wantSeq) {
		t.Fatalf("ran %v, want exactly %v", f.ran, wantSeq)
	}
	for i, c := range wantSeq {
		if f.ran[i] != c {
			t.Errorf("command %d = %q, want %q", i, f.ran[i], c)
		}
	}
}

// TestPartTokenConsistency pins the cross-session part-token property the
// Docker integration suite caught before release (review L4 regression):
// ONE Go-generated token per backup invocation must be shared by ALL THREE
// claim commands — tar, ln, rm — because each r.Run is a fresh remote
// session, so a per-command token (like the remote shell's $$) would make
// the tar's part name and the ln's part name never match, and every real
// backup would misreport "backup already exists for this minute". The
// exact-string fake already enforces this for the pinned token; this test
// states the property over the whole issued command log explicitly.
func TestPartTokenConsistency(t *testing.T) {
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := testCfg(t)
	gz := gzBytes(t, []byte("z"))
	f := newFakeRunner().
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(cmdTar, result(0, "", "")).
		expect(cmdLn, result(0, "", "")).
		expect(cmdRmPart, result(0, "", "")).
		expectStream(cmdCat, gz).
		expect(cmdLs, result(0, "", ""))
	if _, err := Run(context.Background(), f, cfg, "web"); err != nil {
		t.Fatalf("Run = error %v, want nil", err)
	}
	re := regexp.MustCompile(`\.part\.([0-9a-f]+)`)
	tokens := map[string]int{}
	for _, c := range f.ran {
		for _, m := range re.FindAllStringSubmatch(c, -1) {
			tokens[m[1]]++
		}
	}
	if len(tokens) != 1 {
		t.Errorf("staging tokens across the commands = %v, want exactly ONE token shared by tar/ln/rm (a per-command token — e.g. the remote $$ — makes the tar and the ln never match); commands:\n%s", tokens, strings.Join(f.ran, "\n"))
	}
	if tokens[testToken] == 0 {
		t.Errorf("the pinned token %q never appeared across the commands:\n%s", testToken, strings.Join(f.ran, "\n"))
	}
}

// TestNewPartTokenDefaultIsCryptoRand: the real (unpinned) generator must
// produce 8 lowercase hex chars — inert in a file name by construction —
// and two invocations must differ, the uniqueness concurrent backups'
// distinct staging names rely on.
func TestNewPartTokenDefaultIsCryptoRand(t *testing.T) {
	re := regexp.MustCompile(`^[0-9a-f]{8}$`)
	seen := map[string]bool{}
	for range 2 {
		tok, err := newPartToken()
		if err != nil {
			t.Fatalf("newPartToken() = error %v, want nil", err)
		}
		if !re.MatchString(tok) {
			t.Errorf("newPartToken() = %q, want 8 lowercase hex chars", tok)
		}
		seen[tok] = true
	}
	if len(seen) != 2 {
		t.Errorf("two newPartToken() calls produced a collision: %v", seen)
	}
}

// TestRunTokenGenerationFailureIsLoud: an injected generator failure aborts
// before ANY remote command — the token is generated at the top of the
// flow precisely so no remote mutation (the mkdir) happens first.
func TestRunTokenGenerationFailureIsLoud(t *testing.T) {
	pinNow(t, fixedAt)
	orig := newPartToken
	newPartToken = func() (string, error) { return "", errors.New("getrandom failed") }
	t.Cleanup(func() { newPartToken = orig })
	cfg := testCfg(t)
	f := newFakeRunner()

	res, err := Run(context.Background(), f, cfg, "web")
	if err == nil || !strings.Contains(err.Error(), "cannot generate the staging token") {
		t.Fatalf("Run = (%v, %v), want the loud token-generation failure", res, err)
	}
	if res.State != StateError {
		t.Errorf("State = %v, want error", res.State)
	}
	if len(f.ran) != 0 {
		t.Errorf("ran %v, want no commands at all", f.ran)
	}
}

// TestRunStagingClaimFailureIsLoud: when the ln fails for any reason OTHER
// than an EEXIST collision (the final name does not exist — e.g. a missing
// part file or a permission problem), the claim command's `[ -f ]` check
// routes it to its own loud "staging claim failed" error, which must abort
// BEFORE the pull — consistent with the staging-cleanup-failure-is-loud
// rule — and must never be misreported as a same-minute collision.
func TestRunStagingClaimFailureIsLoud(t *testing.T) {
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := testCfg(t)
	f := newFakeRunner().
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(cmdTar, result(0, "", "")).
		expect(cmdLn, result(1, "staging claim failed\n", ""))

	res, err := Run(context.Background(), f, cfg, "web")
	if err == nil {
		t.Fatal("Run = nil error, want the staging-claim failure")
	}
	if res.State != StateError {
		t.Errorf("State = %v, want error", res.State)
	}
	if !strings.Contains(err.Error(), "staging claim for host1_web_20261207-0905_UTC.tar.gz failed") ||
		strings.Contains(err.Error(), "already exists for this minute") {
		t.Errorf("err = %v, want the loud staging-claim failure WITHOUT the collision message", err)
	}
	if res.LocalPath != "" {
		t.Errorf("LocalPath = %q, want empty on the staging-claim failure", res.LocalPath)
	}
	// No pull, no retention after a failed claim.
	for _, c := range f.ran {
		if strings.HasPrefix(c, "cat ") || strings.HasPrefix(c, "ls -1") {
			t.Errorf("pull/retention ran despite a failed claim: %q", c)
		}
	}
	// The part file never escapes: the cleanup travels INSIDE the failed
	// claim command (both failure branches rm -f the part), so the flow
	// ends at the claim.
	wantSeq := []string{cmdUname, cmdMkdir, cmdTar, cmdLn}
	if len(f.ran) != len(wantSeq) {
		t.Fatalf("ran %v, want exactly %v", f.ran, wantSeq)
	}
	for i, c := range wantSeq {
		if f.ran[i] != c {
			t.Errorf("command %d = %q, want %q", i, f.ran[i], c)
		}
	}
}

// TestRunClaimTransportErrorCleansPart: when the ln claim itself dies on a
// transport error, the failure branch may never have run remotely — the
// best-effort staging-file cleanup must still be attempted from here before
// the loud error (the part name never escapes, M5.2 review L4).
func TestRunClaimTransportErrorCleansPart(t *testing.T) {
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := testCfg(t)
	f := newFakeRunner().
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(cmdTar, result(0, "", "")).
		expectErr(cmdLn, errors.New("connection reset by peer")).
		expect(cmdRmPart, result(0, "", "")) // best-effort cleanup attempt

	res, err := Run(context.Background(), f, cfg, "web")
	if err == nil {
		t.Fatal("Run = nil error, want the claim failure")
	}
	if res.State != StateError {
		t.Errorf("State = %v, want error", res.State)
	}
	if !strings.Contains(err.Error(), "cannot claim host1_web_20261207-0905_UTC.tar.gz") ||
		!strings.Contains(err.Error(), "connection reset by peer") {
		t.Errorf("err = %v, want the loud claim failure with the cause", err)
	}
	// No pull after a failed claim, and the cleanup was attempted.
	for _, c := range f.ran {
		if strings.HasPrefix(c, "cat ") {
			t.Errorf("pull ran despite a failed claim: %q", c)
		}
	}
	if got := countCmd(f.ran, cmdRmPart); got != 1 {
		t.Errorf("staging-file cleanup issued %d times, want exactly the one best-effort attempt", got)
	}
}

// TestRunStagingCleanupFailureIsLoud: a won claim whose staging-file rm
// fails aborts before the pull — a lingering ".part.$$" link would defeat
// the no-part-escapes invariant, and no local copy has been pulled yet, so
// aborting is cheap and honest.
func TestRunStagingCleanupFailureIsLoud(t *testing.T) {
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := testCfg(t)
	f := newFakeRunner().
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(cmdTar, result(0, "", "")).
		expect(cmdLn, result(0, "", "")).
		expect(cmdRmPart, result(1, "", "rm: permission denied"))

	res, err := Run(context.Background(), f, cfg, "web")
	if err == nil {
		t.Fatal("Run = nil error, want the staging-cleanup failure")
	}
	if res.State != StateError {
		t.Errorf("State = %v, want error", res.State)
	}
	if !strings.Contains(err.Error(), "could not remove the staging file") ||
		!strings.Contains(err.Error(), "exit 1") ||
		!strings.Contains(err.Error(), "no local copy was pulled") {
		t.Errorf("err = %v, want the loud staging-cleanup failure", err)
	}
	for _, c := range f.ran {
		if strings.HasPrefix(c, "cat ") || strings.HasPrefix(c, "ls -1") {
			t.Errorf("pull/retention ran despite the staging-cleanup failure: %q", c)
		}
	}
	// Nothing was pulled, so nothing exists locally.
	if res.LocalPath != "" {
		t.Errorf("LocalPath = %q, want empty on the staging-cleanup failure", res.LocalPath)
	}
	if _, statErr := os.Stat(filepath.Dir(localTarball(cfg))); !os.IsNotExist(statErr) {
		t.Errorf("local backup dir exists despite no pull (stat err %v), want none", statErr)
	}
}

func TestRunSanitizesRemoteHostname(t *testing.T) {
	// `uname -n` output is untrusted: it must reach the tarball name (and
	// thus the commands) sanitized, never raw. A hostname carrying shell
	// substitution must never appear in any issued command.
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := testCfg(t)
	tarPart := tarPartCmd("htouchtmppwned_web_20261207-0905_UTC")
	rmPart := rmPartCmd("htouchtmppwned_web_20261207-0905_UTC")
	f := newFakeRunner().
		expect(cmdUname, result(0, "h;$(touch /tmp/pwned)\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(tarPart, result(1, "", "tar: error")). // fails → ends the flow
		expect(rmPart, result(0, "", ""))             // best-effort staging cleanup

	if _, err := Run(context.Background(), f, cfg, "web"); err == nil {
		t.Fatal("Run = nil error, want the (deliberate) tar failure")
	}
	if len(f.ran) == 0 || f.ran[0] != cmdUname {
		t.Fatalf("ran %v, want uname -n first", f.ran)
	}
	for _, c := range f.ran {
		if strings.Contains(c, "$(") || strings.Contains(c, "touch /tmp") {
			t.Errorf("raw remote output reached a command: %q", c)
		}
	}
	if len(f.ran) < 2 || f.ran[1] != cmdMkdir {
		t.Errorf("second command = %v[1], want the mkdir", f.ran)
	}
}

func TestRunHostnameFallbackLocalDirNaming(t *testing.T) {
	// `uname -n` that sanitizes to nothing: the fallback (the sanitized host
	// address) must name BOTH the tarball and the local dir's hostname
	// level — one source, one sanitizer, dir and filename always agree.
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := testCfg(t) // address host.example.com:2222 → fallback host-example-com-2222
	const name = "host-example-com-2222_web_20261207-0905_UTC.tar.gz"
	gz := gzBytes(t, []byte("z"))
	f := newFakeRunner().
		expect(cmdUname, result(0, "  \n", "")). // sanitizes to ""
		expect(cmdMkdir, result(0, "", "")).
		expect(tarPartCmd(name), result(0, "", "")).
		expect(lnClaimCmd(name), result(0, "", "")).
		expect(rmPartCmd(name), result(0, "", "")).
		expectStream("cat ~/backups/ctmgr/"+name, gz).
		expect(cmdLs, result(0, "", ""))

	res, err := Run(context.Background(), f, cfg, "web")
	if err != nil {
		t.Fatalf("Run = error %v, want nil", err)
	}
	wantLocal := filepath.Join(cfg.Backup.Dir, "host-example-com-2222", "web", name)
	if res.LocalPath != wantLocal {
		t.Errorf("LocalPath = %q, want the fallback-hostname dir %q", res.LocalPath, wantLocal)
	}
	if _, statErr := os.Stat(wantLocal); statErr != nil {
		t.Errorf("local tarball under the fallback hostname dir: %v", statErr)
	}
	// Dir hostname and name hostname agree, even on the fallback path.
	dirHost := filepath.Base(filepath.Dir(filepath.Dir(res.LocalPath)))
	nameHost, _, _ := strings.Cut(filepath.Base(res.LocalPath), "_")
	if dirHost != nameHost {
		t.Errorf("fallback: local dir hostname %q != tarball-name hostname %q", dirHost, nameHost)
	}
}

func TestRunDotOnlyHostnameStaysUnderBackupDir(t *testing.T) {
	// M5.2 review H2 (CWE-22) end-to-end regression through the real flow:
	// remote `uname -n` = ".." must NOT become a ".." path segment under the
	// local backup dir (a remote-controlled write one level above
	// backup.dir). The sanitized-address fallback names BOTH the tarball and
	// the local dir's hostname level, and the local path stays under
	// backup.dir with no ".." segment in the cleaned path.
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := testCfg(t) // address host.example.com:2222 → fallback host-example-com-2222
	const name = "host-example-com-2222_web_20261207-0905_UTC.tar.gz"
	gz := gzBytes(t, []byte("z"))
	f := newFakeRunner().
		expect(cmdUname, result(0, "..\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(tarPartCmd(name), result(0, "", "")).
		expect(lnClaimCmd(name), result(0, "", "")).
		expect(rmPartCmd(name), result(0, "", "")).
		expectStream("cat ~/backups/ctmgr/"+name, gz).
		expect(cmdLs, result(0, "", ""))

	res, err := Run(context.Background(), f, cfg, "web")
	if err != nil {
		t.Fatalf("Run = error %v, want nil", err)
	}
	if !strings.HasPrefix(res.LocalPath, cfg.Backup.Dir+string(filepath.Separator)) {
		t.Errorf("LocalPath %q does not stay under backup dir %q", res.LocalPath, cfg.Backup.Dir)
	}
	for seg := range strings.SplitSeq(filepath.Clean(res.LocalPath), string(filepath.Separator)) {
		if seg == ".." {
			t.Errorf("cleaned LocalPath %q contains a \"..\" segment", res.LocalPath)
		}
	}
	if _, statErr := os.Stat(res.LocalPath); statErr != nil {
		t.Errorf("local tarball under the fallback hostname dir: %v", statErr)
	}
	// The fallback name must be what reached every remote command, too.
	for _, c := range f.ran {
		if strings.Contains(c, "~/backups/ctmgr/..") || strings.Contains(c, "'..'") {
			t.Errorf("dot-only hostname reached a remote command: %q", c)
		}
	}
}

func TestRunTimezoneHonored(t *testing.T) {
	// timezone: Europe/Berlin (UTC+1 in December) shifts the stamp to 10:05;
	// every derived command must use the shifted name.
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := testCfg(t)
	cfg.Backup.Timezone = "Europe/Berlin"
	const name = "host1_web_20261207-1005_Europe-Berlin.tar.gz"
	gz := gzBytes(t, []byte("z"))
	f := newFakeRunner().
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(tarPartCmd(name), result(0, "", "")).
		expect(lnClaimCmd(name), result(0, "", "")).
		expect(rmPartCmd(name), result(0, "", "")).
		expectStream("cat ~/backups/ctmgr/"+name, gz).
		expect(cmdLs, result(0, "", ""))

	res, err := Run(context.Background(), f, cfg, "web")
	if err != nil {
		t.Fatalf("Run = error %v, want nil", err)
	}
	if res.State != StateOK {
		t.Errorf("State = %v, want ok", res.State)
	}
	if !strings.Contains(res.Detail, "pulled "+name) {
		t.Errorf("Detail = %q, want the Berlin-timestamped name", res.Detail)
	}
	if _, statErr := os.Stat(filepath.Join(cfg.Backup.Dir, "host1", "web", name)); statErr != nil {
		t.Errorf("local file at the Berlin-timestamped name: %v", statErr)
	}
}

func TestRunHostnameErrors(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(*fakeRunner)
		wantErr string
	}{
		{
			"transport error",
			func(f *fakeRunner) { f.expectErr(cmdUname, errors.New("connection refused")) },
			"cannot read the container host's hostname",
		},
		{
			"non-zero exit",
			func(f *fakeRunner) { f.expect(cmdUname, result(127, "", "sh: uname: not found")) },
			"uname -n failed (exit 127)",
		},
		{
			"truncated output",
			func(f *fakeRunner) {
				r := result(0, "some-hostname", "")
				r.Truncated = true
				f.expect(cmdUname, r)
			},
			"hostname output was truncated",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pinNow(t, fixedAt)
			pinToken(t, testToken)
			cfg := testCfg(t)
			f := newFakeRunner()
			tt.setup(f)
			res, err := Run(context.Background(), f, cfg, "web")
			if err == nil {
				t.Fatal("Run = nil error, want a hostname error")
			}
			if res.State != StateError {
				t.Errorf("State = %v, want error", res.State)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want %q", err, tt.wantErr)
			}
			if len(f.ran) != 1 || f.ran[0] != cmdUname {
				t.Errorf("ran %v, want only uname -n (fail fast, before any mutation)", f.ran)
			}
		})
	}
}

func TestRunValidationBeforeAnyCommand(t *testing.T) {
	tests := []struct {
		name    string
		stack   string
		mutate  func(*config.Config)
		wantErr string
	}{
		{"invalid stack name", "web;rm -rf /", func(c *config.Config) {}, "invalid stack name"},
		{"empty stack name", "", func(c *config.Config) {}, "invalid stack name"},
		{
			"invalid remote_dir",
			"web",
			func(c *config.Config) { c.Backup.RemoteDir = "~/bad;dir" },
			"remote_dir",
		},
		{
			"negative keep_remote",
			"web",
			func(c *config.Config) { c.Backup.KeepRemote = -1 },
			"keep_remote -1 is negative",
		},
		{
			"negative keep_local",
			"web",
			func(c *config.Config) { c.Backup.KeepLocal = -1 },
			"keep_local -1 is negative",
		},
		{
			"empty stacks_dir",
			"web",
			func(c *config.Config) { c.StacksDir = "" },
			"stacks_dir is empty",
		},
		{"dot stack name", ".", func(c *config.Config) {}, "invalid stack name"},
		{"dot-dot stack name", "..", func(c *config.Config) {}, "invalid stack name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pinNow(t, fixedAt)
			pinToken(t, testToken)
			cfg := testCfg(t)
			tt.mutate(&cfg)
			f := newFakeRunner()
			res, err := Run(context.Background(), f, cfg, tt.stack)
			if err == nil {
				t.Fatal("Run = nil error, want a validation error")
			}
			if res.State != StateError {
				t.Errorf("State = %v, want error", res.State)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want %q", err, tt.wantErr)
			}
			if len(f.ran) != 0 {
				t.Errorf("ran %v before validation, want no commands at all", f.ran)
			}
		})
	}
}

func TestRunTruncatedLsIsWarningOnly(t *testing.T) {
	// A truncated retention listing must never decide deletions — pruning is
	// skipped with a warning, and the backup itself stays ok.
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := testCfg(t)
	gz := gzBytes(t, []byte("z"))
	ls := result(0, "host1_web_20261201-0900.tar.gz\n", "") // partial data
	ls.Truncated = true
	f := newFakeRunner().
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(cmdTar, result(0, "", "")).
		expect(cmdLn, result(0, "", "")).
		expect(cmdRmPart, result(0, "", "")).
		expectStream(cmdCat, gz).
		expect(cmdLs, ls)

	res, err := Run(context.Background(), f, cfg, "web")
	if err != nil {
		t.Fatalf("Run = error %v, want nil", err)
	}
	if res.State != StateOK {
		t.Errorf("State = %v, want ok (retention hiccups are warnings)", res.State)
	}
	if !strings.Contains(res.Detail, "warning: listing ~/backups/ctmgr was truncated; skipping retention") {
		t.Errorf("Detail = %q, want the truncated-listing warning", res.Detail)
	}
	// The staging-file rm (M5.2 review L4) ran BEFORE the pull, by design.
	// The invariant here is what the truncated listing must never cause: no
	// rm AFTER the ls.
	sawLs := false
	for _, c := range f.ran {
		if c == cmdLs {
			sawLs = true
			continue
		}
		if sawLs && strings.HasPrefix(c, "rm -f") {
			t.Errorf("rm issued from a truncated listing: %q", c)
		}
	}
}

func TestRunPruneFailureIsWarningOnly(t *testing.T) {
	// A failing rm must not fail the already-successful backup; the warning
	// lands in Detail next to the summary line.
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := testCfg(t)
	cfg.Backup.KeepRemote = 1
	gz := gzBytes(t, []byte("z"))
	f := newFakeRunner().
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(cmdTar, result(0, "", "")).
		expect(cmdLn, result(0, "", "")).
		expect(cmdRmPart, result(0, "", "")).
		expectStream(cmdCat, gz).
		expect(cmdLs, result(0, "host1_web_20261201-0900.tar.gz\nhost1_web_20261207-0905_UTC.tar.gz\n", "")).
		expect("rm -f ~/backups/ctmgr/'host1_web_20261201-0900.tar.gz'", result(1, "", "rm: permission denied"))

	res, err := Run(context.Background(), f, cfg, "web")
	if err != nil {
		t.Fatalf("Run = error %v, want nil", err)
	}
	if res.State != StateOK {
		t.Errorf("State = %v, want ok", res.State)
	}
	if !strings.Contains(res.Detail, "warning: could not delete old backup host1_web_20261201-0900.tar.gz (exit 1)") {
		t.Errorf("Detail = %q, want the rm warning", res.Detail)
	}
	if !strings.Contains(res.Detail, "backup of web ok: pulled host1_web_20261207-0905_UTC.tar.gz") {
		t.Errorf("Detail = %q, want the summary line first", res.Detail)
	}
	// Regression (M3 retention bug): the rm must target the FULL remote
	// path. A bare `rm -f '<name>'` resolves against the remote HOME, and
	// rm -f exits 0 on missing paths — a silent no-op that let the remote
	// dir grow unboundedly.
	for _, c := range f.ran {
		if strings.HasPrefix(c, "rm -f") && !strings.HasPrefix(c, "rm -f ~/backups/ctmgr/") {
			t.Errorf("rm %q does not target the remote backup dir; bare-name rm would silently prune nothing", c)
		}
		if strings.Contains(c, "rm -f '") {
			t.Errorf("bare-name rm issued: %q", c)
		}
	}
}

// seedLocalTarballs seeds the LOCAL backup scope (<dir>/<hostname>/<stack>/)
// with older tarballs, as earlier runs would have left them, and returns
// their paths for existence assertions.
func seedLocalTarballs(t *testing.T, cfg config.Config, names ...string) []string {
	t.Helper()
	scope := filepath.Join(cfg.Backup.Dir, "host1", "web")
	if err := os.MkdirAll(scope, 0o700); err != nil {
		t.Fatal(err)
	}
	paths := make([]string, len(names))
	for i, n := range names {
		p := filepath.Join(scope, n)
		if err := os.WriteFile(p, []byte("old tarball"), 0o600); err != nil {
			t.Fatalf("seed %s: %v", p, err)
		}
		paths[i] = p
	}
	return paths
}

func TestRunLocalRetentionPrunesBeforeSummary(t *testing.T) {
	// keep_local=2 with two older seeds: the pull adds the fresh tarball
	// (3 of ours), pruning removes the OLDEST seed, and the summary reports
	// the POST-prune count — "2 tarball(s)", not 3.
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := testCfg(t)
	cfg.Backup.KeepLocal = 2
	seeds := seedLocalTarballs(t, cfg,
		"host1_web_20261201-0900.tar.gz",
		"host1_web_20261202-0900.tar.gz",
	)
	gz := gzBytes(t, []byte("z"))
	f := newFakeRunner().
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(cmdTar, result(0, "", "")).
		expect(cmdLn, result(0, "", "")).
		expect(cmdRmPart, result(0, "", "")).
		expectStream(cmdCat, gz).
		expect(cmdLs, result(0, "", "")) // remote retention: nothing to prune

	res, err := Run(context.Background(), f, cfg, "web")
	if err != nil {
		t.Fatalf("Run = error %v, want nil", err)
	}
	if res.State != StateOK {
		t.Errorf("State = %v, want ok", res.State)
	}
	if !strings.Contains(res.Detail, "2 tarball(s)") {
		t.Errorf("Detail = %q, want the post-prune count 2", res.Detail)
	}
	// The oldest seed is gone from disk; the newer seed and the fresh pull
	// survive.
	if _, statErr := os.Stat(seeds[0]); !os.IsNotExist(statErr) {
		t.Errorf("oldest seed still exists (stat err %v), want it pruned", statErr)
	}
	if _, statErr := os.Stat(seeds[1]); statErr != nil {
		t.Errorf("newer seed should survive: %v", statErr)
	}
	if _, statErr := os.Stat(localTarball(cfg)); statErr != nil {
		t.Errorf("the fresh pull should survive: %v", statErr)
	}
	// Local pruning is pure filesystem work: the command sequence must be
	// exactly the remote flow — no extra SSH commands for the local prune.
	wantSeq := []string{cmdUname, cmdMkdir, cmdTar, cmdLn, cmdRmPart, cmdCat, cmdLs}
	if len(f.ran) != len(wantSeq) {
		t.Fatalf("ran %v, want exactly %v", f.ran, wantSeq)
	}
	for i, c := range wantSeq {
		if f.ran[i] != c {
			t.Errorf("command %d = %q, want %q", i, f.ran[i], c)
		}
	}
}

func TestRunLocalRetentionZeroKeepsEverything(t *testing.T) {
	// keep_local=0 (the default) means UNLIMITED local retention: seeds and
	// the fresh pull all survive, and the summary reports all of them — the
	// v0.1.x posture, preserved unless pruning is explicitly opted into.
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := testCfg(t)
	cfg.Backup.KeepLocal = 0
	seeds := seedLocalTarballs(t, cfg,
		"host1_web_20261201-0900.tar.gz",
		"host1_web_20261202-0900.tar.gz",
		"host1_web_20261203-0900.tar.gz",
	)
	gz := gzBytes(t, []byte("z"))
	f := newFakeRunner().
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(cmdTar, result(0, "", "")).
		expect(cmdLn, result(0, "", "")).
		expect(cmdRmPart, result(0, "", "")).
		expectStream(cmdCat, gz).
		expect(cmdLs, result(0, "", ""))

	res, err := Run(context.Background(), f, cfg, "web")
	if err != nil {
		t.Fatalf("Run = error %v, want nil", err)
	}
	if res.State != StateOK {
		t.Errorf("State = %v, want ok", res.State)
	}
	if !strings.Contains(res.Detail, "4 tarball(s)") {
		t.Errorf("Detail = %q, want the unpruned count 4", res.Detail)
	}
	for _, p := range seeds {
		if _, statErr := os.Stat(p); statErr != nil {
			t.Errorf("seed %s was removed under keep_local=0: %v", p, statErr)
		}
	}
	if _, statErr := os.Stat(localTarball(cfg)); statErr != nil {
		t.Errorf("the fresh pull should survive: %v", statErr)
	}
}

// truncatedGz returns gz cut off just after the 10-byte gzip header: the
// header validates, but the deflate stream and the trailer (CRC32/ISIZE)
// never arrive — exactly what a header-only check would wrongly accept.
func truncatedGz(t *testing.T, gz []byte) []byte {
	t.Helper()
	if len(gz) < 12 {
		t.Fatalf("canned gzip payload too short to truncate (%d bytes)", len(gz))
	}
	return gz[:12]
}

func TestVerifyGzipAcceptsFullStream(t *testing.T) {
	// A complete gzip stream must pass: the trailer's CRC/ISIZE validate.
	path := filepath.Join(t.TempDir(), "full.tar.gz")
	if err := os.WriteFile(path, gzBytes(t, []byte("hello tarball\n")), 0o600); err != nil {
		t.Fatalf("write full tarball: %v", err)
	}
	if err := verifyGzip(path); err != nil {
		t.Errorf("verifyGzip(full) = %v, want nil", err)
	}
}

func TestVerifyGzipRejectsTruncatedStream(t *testing.T) {
	// M5.2 review M2: a truncated transfer wearing a .tar.gz name must
	// FAIL verification. gzip.NewReader validates only the header; the
	// trailer (CRC32 + ISIZE) is enforced only when the stream is drained
	// to EOF — which is exactly what a header-only check skipped.
	tests := []struct {
		name string
		data func() []byte
	}{
		{"header plus a few deflate bytes", func() []byte { return truncatedGz(t, gzBytes(t, []byte("hello tarball\n"))) }},
		{"header only", func() []byte { return gzBytes(t, []byte("hello tarball\n"))[:10] }},
		{"gzip header, garbage tail", func() []byte {
			data := gzBytes(t, []byte("hello tarball\n"))
			data[11] ^= 0xFF          // corrupt the deflate data
			return data[:len(data)-8] // drop the trailer, corrupt body stays
		}},
		{"corrupted trailer bytes", func() []byte {
			data := gzBytes(t, []byte("hello tarball\n"))
			data[len(data)-5] ^= 0xFF // flip a CRC32 byte
			return data
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "truncated.tar.gz")
			if err := os.WriteFile(path, tt.data(), 0o600); err != nil {
				t.Fatalf("write truncated tarball: %v", err)
			}
			if err := verifyGzip(path); err == nil {
				t.Errorf("verifyGzip(truncated) = nil, want an error (trailer must be enforced)")
			}
		})
	}
}

func TestRunRejectsTruncatedPull(t *testing.T) {
	// M5.2 review M2, end-to-end through the real flow: a Stream that
	// delivers a truncated gzip (the pull "succeeds") must fail the
	// post-pull verification loudly, remove the local file, and never run
	// retention — a mangled tarball must never be called a good backup.
	pinNow(t, fixedAt)
	pinToken(t, testToken)
	cfg := testCfg(t)
	gz := gzBytes(t, []byte("hello tarball\n"))

	f := newFakeRunner().
		expect(cmdUname, result(0, "host1\n", "")).
		expect(cmdMkdir, result(0, "", "")).
		expect(cmdTar, result(0, "", "")).
		expect(cmdLn, result(0, "", "")).
		expect(cmdRmPart, result(0, "", "")).
		expectStream(cmdCat, truncatedGz(t, gz)) // pull "succeeds", bytes are cut

	res, err := Run(context.Background(), f, cfg, "web")
	if err == nil {
		t.Fatal("Run = nil error, want the truncated-pull verification failure")
	}
	if res.State != StateError {
		t.Errorf("State = %v, want error", res.State)
	}
	if !strings.Contains(err.Error(), "not a valid gzip archive") {
		t.Errorf("err = %v, want the loud invalid-gzip message", err)
	}
	if !strings.Contains(err.Error(), "local file removed; remote tarball left in place") {
		t.Errorf("err = %v, want the partial-file notice", err)
	}
	if res.LocalPath != "" {
		t.Errorf("LocalPath = %q, want empty on the verification-failure path", res.LocalPath)
	}

	// The partial local file must be GONE.
	if _, statErr := os.Stat(localTarball(cfg)); !os.IsNotExist(statErr) {
		t.Errorf("partial local file still exists (stat err %v), want it removed", statErr)
	}
	// The flow must stop at the cat: no retention commands after a failed
	// verification (the staging-file rm runs BEFORE the pull, by design).
	wantSeq := []string{cmdUname, cmdMkdir, cmdTar, cmdLn, cmdRmPart, cmdCat}
	if len(f.ran) != len(wantSeq) {
		t.Fatalf("ran %v, want exactly %v", f.ran, wantSeq)
	}
	for _, c := range f.ran {
		if strings.HasPrefix(c, "ls -1") || strings.HasPrefix(c, "rm -f ~/backups/ctmgr/'") {
			t.Errorf("retention ran after a failed verification: %q", c)
		}
	}
}
