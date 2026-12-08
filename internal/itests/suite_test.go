//go:build integration

// Package itests is the M5 end-to-end integration harness (ADR-0008): a
// three-service Docker compose fixture — sshd + docker-in-docker + an
// insecure registry — standing in for a remote container host, driven by the
// REAL ctmgr binary.
//
// Everything here is behind the `integration` build tag: `go test ./...`
// stays fast and offline, and the harness runs with
//
//	go test -tags=integration ./internal/itests/ -count=1 -v
//
// The suite fixture is built once per test-binary run (sync.Once, lazily, on
// first use) and torn down from TestMain. It skips cleanly (t.Skip) when
// docker is unavailable, so local dev without docker stays unbroken.
package itests

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/epiclabs-cc/ctmgr/internal/onboard"
)

// fixture is the per-run integration environment: a compose project (unique
// per run) plus throwaway temp dirs for keys, the remote stacks dir (mounted
// into the host container), and the local backups dir (on the test machine,
// which is the "ctmgr host" for backup purposes).
type fixture struct {
	root       string // repo root (`go build ./cmd/ctmgr` runs here)
	tmp        string // per-run temp dir holding everything below
	keysDir    string // mounted into the host container at /keys (read-only)
	stacksDir  string // mounted into the host container at /root/containers
	backupsDir string // LOCAL backup dir (backup.dir in the fixture config)
	cfgPath    string // config yaml handed to every ctmgr invocation
	binPath    string // the ctmgr binary built once per run
	fixtureYML string // testdata/fixture.yml
	project    string // compose -p project name (unique per run)
	sshPort    int    // the mapped sshd port on 127.0.0.1
}

var (
	fxOnce sync.Once
	fx     *fixture
	fxErr  error
	// fxDockerGone marks "docker unavailable" as a skip reason, not a
	// failure: local dev without docker must stay unbroken.
	fxDockerGone bool
)

// suite returns the shared fixture, building it on first use. Tests that
// cannot run (docker unavailable) skip cleanly; a fixture that failed to
// build fails the test with the setup error.
func suite(t *testing.T) *fixture {
	t.Helper()
	fxOnce.Do(buildFixture)
	if fxDockerGone {
		t.Skipf("docker unavailable: skipping integration suite (%v)", fxErr)
	}
	if fxErr != nil {
		t.Fatalf("fixture setup failed: %v", fxErr)
	}
	return fx
}

// TestMain runs the suite and tears the fixture down afterwards. The fixture
// starts lazily inside the first test, so teardown is only attempted when it
// actually started (best-effort: logged, never fatal).
func TestMain(m *testing.M) {
	code := m.Run()
	teardownSuite()
	os.Exit(code)
}

// buildFixture is the one-time fixture construction sequence. Every step
// reports through fxErr/fxDockerGone; fx is assigned as soon as the compose
// project is named, so a mid-setup failure still gets a teardown attempt.
func buildFixture() {
	root, err := repoRoot()
	if err != nil {
		fxErr = err
		return
	}
	if err := checkDockerAlive(); err != nil {
		fxDockerGone, fxErr = true, err
		return
	}
	for _, tool := range []string{"ssh-keygen", "ssh-keyscan", "go"} {
		if err := requireTool(tool); err != nil {
			fxErr = err
			return
		}
	}

	tmp, err := mkTempDir()
	if err != nil {
		fxErr = fmt.Errorf("create temp dir: %w", err)
		return
	}

	f := &fixture{
		root:       root,
		tmp:        tmp,
		keysDir:    filepath.Join(tmp, "keys"),
		stacksDir:  filepath.Join(tmp, "stacks"),
		backupsDir: filepath.Join(tmp, "backups"),
		fixtureYML: filepath.Join(root, "internal", "itests", "testdata", "fixture.yml"),
	}
	for _, d := range []string{f.keysDir, f.stacksDir, f.backupsDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			fxErr = fmt.Errorf("mkdir %s: %w", d, err)
			return
		}
	}

	// Throwaway ed25519 keypair via the real ssh-keygen path (the same
	// GenerateKey ctmgr init uses). No passphrase — ctmgr v1 cannot prompt.
	step("generate throwaway ed25519 keypair")
	keyPath := filepath.Join(f.keysDir, "id_ed25519")
	if _, err := onboard.GenerateKey(keyPath, "", "", nil); err != nil {
		fxErr = fmt.Errorf("generate keypair: %w", err)
		return
	}
	pub, err := os.ReadFile(keyPath + ".pub")
	if err != nil {
		fxErr = fmt.Errorf("read generated public key: %w", err)
		return
	}
	// authorized_keys is written into the mounted keys dir BEFORE the fixture
	// starts: the host container's startup command installs it for root.
	if err := os.WriteFile(filepath.Join(f.keysDir, "authorized_keys"), pub, 0o600); err != nil {
		fxErr = fmt.Errorf("write authorized_keys: %w", err)
		return
	}

	// Per-run project suffix: reruns (-count=1) and crashed runs never
	// collide, whatever reuse bites.
	f.project = "ctmgr-it-" + shortID()
	fx = f // teardown can now find the project even if a later step fails

	step("docker compose up -d --build (fixture can take ~1 min)")
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	if out, err := f.runCtl(ctx, "up", "-d", "--build"); err != nil {
		fxErr = fmt.Errorf("fixture up: %w\n%s", err, out)
		return
	}

	step("resolve the mapped sshd port")
	port, err := f.sshdPort()
	if err != nil {
		fxErr = fmt.Errorf("%w\n--- fixture logs ---\n%s", err, f.logTail())
		return
	}
	f.sshPort = port

	step("wait for sshd and record the host key (ssh-keyscan)")
	kh, err := f.waitSSHAndKeyscan()
	if err != nil {
		fxErr = fmt.Errorf("%w\n--- fixture logs ---\n%s", err, f.logTail())
		return
	}
	knownHosts := filepath.Join(tmp, "known_hosts")
	if err := os.WriteFile(knownHosts, kh, 0o644); err != nil {
		fxErr = fmt.Errorf("write known_hosts: %w", err)
		return
	}

	step("write the fixture config yaml")
	keyAbs, err := configKeyPath(keyPath)
	if err != nil {
		fxErr = err
		return
	}
	f.cfgPath = filepath.Join(tmp, "config.yaml")
	cfgYAML := fmt.Sprintf(`host:
  address: 127.0.0.1:%d
  user: root
  key: %s
  known_hosts: %s
stacks_dir: containers
backup:
  dir: %s
  remote_dir: ~/backups/ctmgr
`, f.sshPort, keyAbs, knownHosts, f.backupsDir)
	if err := os.WriteFile(f.cfgPath, []byte(cfgYAML), 0o600); err != nil {
		fxErr = fmt.Errorf("write fixture config: %w", err)
		return
	}

	step("wait for the dind daemon")
	if err := f.waitDind(); err != nil {
		fxErr = fmt.Errorf("%w\n--- fixture logs ---\n%s", err, f.logTail())
		return
	}

	// Seed the registry from within the host container (its docker CLI
	// operates the dind daemon). Pulling the alpine base from Docker Hub is
	// an accepted CI dependency; the tag is pinned. :2.0 is pushed too so
	// the next pass (upgrade/rollback) does not have to. The itests/db
	// tags (:16.4, :16.5) back the two-var status/upgrade e2e: a stack
	// with web on ${IMG_TAG} and db on ${IMG_TAG_DB}.
	step("seed the registry (itests/web:1.0, :2.0; itests/db:16.4, :16.5)")
	ctxSeed, cancelSeed := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancelSeed()
	seed := "docker pull alpine:3.20 && " +
		"docker tag alpine:3.20 registry:5000/itests/web:1.0 && " +
		"docker tag alpine:3.20 registry:5000/itests/web:2.0 && " +
		"docker tag alpine:3.20 registry:5000/itests/db:16.4 && " +
		"docker tag alpine:3.20 registry:5000/itests/db:16.5 && " +
		"docker push registry:5000/itests/web:1.0 && " +
		"docker push registry:5000/itests/web:2.0 && " +
		"docker push registry:5000/itests/db:16.4 && " +
		"docker push registry:5000/itests/db:16.5"
	if out, err := f.hostExec(ctxSeed, seed); err != nil {
		fxErr = fmt.Errorf("seed registry: %w\n%s", err, out)
		return
	}

	step("build the ctmgr binary")
	if err := f.buildBinary(); err != nil {
		fxErr = fmt.Errorf("build ctmgr: %w", err)
		return
	}
}

// teardownSuite brings the fixture project down (with volumes and locally
// built images) and removes the temp dir. Best-effort: a teardown failure is
// logged, never fatal, and keeps the temp dir around for debugging.
func teardownSuite() {
	if fx == nil || fx.project == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	out, err := fx.runCtl(ctx, "down", "-v", "--rmi", "local")
	if err != nil {
		fmt.Fprintf(os.Stderr, "itests: warning: fixture teardown: %v\n%s", err, out)
		return
	}
	_ = os.RemoveAll(fx.tmp)
}

// ---- invocation helpers ----

// runCtl runs a control-plane `docker compose` invocation against the
// fixture project, with the per-run bind-mount sources injected as env vars
// (fixture.yml substitutes them).
func (f *fixture) runCtl(ctx context.Context, args ...string) (string, error) {
	full := append([]string{"compose", "-p", f.project, "-f", f.fixtureYML}, args...)
	cmd := exec.CommandContext(ctx, "docker", full...)
	cmd.Env = append(os.Environ(),
		"CTMGR_IT_KEYS_DIR="+f.keysDir,
		"CTMGR_IT_STACKS_DIR="+f.stacksDir,
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// hostExec runs a shell script inside the running host container. The
// container's env (service definition + image ENV) already carries
// DOCKER_HOST=tcp://dind:2375; -e makes that explicit so the script's docker
// CLI always reaches the dind daemon.
func (f *fixture) hostExec(ctx context.Context, script string) (string, error) {
	full := []string{"compose", "-p", f.project, "-f", f.fixtureYML,
		"exec", "-T", "-e", "DOCKER_HOST=tcp://dind:2375",
		"host", "sh", "-ec", script}
	cmd := exec.CommandContext(ctx, "docker", full...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// buildBinary builds the real ctmgr binary once per run into the temp dir.
func (f *fixture) buildBinary() error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-o", filepath.Join(f.tmp, "ctmgr"), "./cmd/ctmgr")
	cmd.Dir = f.root
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w\n%s", err, out)
	}
	f.binPath = filepath.Join(f.tmp, "ctmgr")
	return nil
}

// ---- readiness probes ----

// sshdPort resolves the loopback port mapped to the host container's sshd.
// `up -d` reports before the mapping is always queryable, so poll briefly.
func (f *fixture) sshdPort() (int, error) {
	deadline := time.Now().Add(30 * time.Second)
	var lastOut string
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		out, err := f.runCtl(ctx, "port", "host", "22")
		cancel()
		if err == nil {
			if p, perr := parsePortLine(out); perr == nil {
				return p, nil
			}
		}
		lastOut = out
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("docker compose port host 22 never resolved: %w\n%s", err, lastOut)
		}
		time.Sleep(time.Second)
	}
}

// parsePortLine extracts 127.0.0.1:<port> from `docker compose port` output.
func parsePortLine(out string) (int, error) {
	for _, line := range strings.Fields(out) {
		if port, ok := strings.CutPrefix(line, "127.0.0.1:"); ok {
			if p, err := strconv.Atoi(port); err == nil && p > 0 && p < 65536 {
				return p, nil
			}
		}
	}
	return 0, fmt.Errorf("no 127.0.0.1:<port> in %q", strings.TrimSpace(out))
}

// waitSSHAndKeyscan polls until the mapped sshd port answers, then records
// the host key with ssh-keyscan — the documented flow, so the harness itself
// verifies strictly through the real known_hosts file. ssh-keyscan is
// retried until it yields the ed25519 host key line: TCP may accept before
// sshd finishes generating host keys.
func (f *fixture) waitSSHAndKeyscan() ([]byte, error) {
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(f.sshPort))
	deadline := time.Now().Add(60 * time.Second)
	for {
		if conn, derr := net.DialTimeout("tcp", addr, 2*time.Second); derr == nil {
			_ = conn.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			out, err := f.keyscan(ctx)
			cancel()
			if err == nil && bytes.Contains(out, []byte("ssh-ed25519")) {
				return out, nil
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("sshd on %s never answered ssh-keyscan", addr)
		}
		time.Sleep(2 * time.Second)
	}
}

// keyscan runs `ssh-keyscan -p <port> 127.0.0.1` (both streams captured).
func (f *fixture) keyscan(ctx context.Context) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "ssh-keyscan", "-p", strconv.Itoa(f.sshPort), "127.0.0.1")
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	return buf.Bytes(), err
}

// waitDind polls until the dind daemon answers through the host container's
// docker CLI, so registry seeding never races daemon startup.
func (f *fixture) waitDind() error {
	deadline := time.Now().Add(120 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		_, err := f.hostExec(ctx, "docker info >/dev/null 2>&1")
		cancel()
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("dind daemon never became ready: %w", err)
		}
		time.Sleep(2 * time.Second)
	}
}

// logTail returns the last lines of the fixture logs for error reports.
func (f *fixture) logTail() string {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := f.runCtl(ctx, "logs", "--tail", "40", "host", "dind")
	if err != nil {
		return "(could not read fixture logs: " + err.Error() + ")"
	}
	return out
}

// ---- small helpers ----

// configKeyPath returns the private key path as it goes into the config
// yaml. onboard.GenerateKey already expanded it (absolute); assert that so a
// future GenerateKey change cannot quietly write a tilde path into the
// fixture config.
func configKeyPath(keyPath string) (string, error) {
	if !filepath.IsAbs(keyPath) {
		return "", fmt.Errorf("generated key path %q is not absolute", keyPath)
	}
	return keyPath, nil
}

// repoRoot locates the repo root via this file (internal/itests) and checks
// for go.mod, so `go build ./cmd/ctmgr` runs in the right place even when
// the working directory of the test process differs.
func repoRoot() (string, error) {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		return "", errors.New("cannot locate suite_test.go via runtime.Caller")
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(thisFile)))
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		return "", fmt.Errorf("repo root %s has no go.mod: %w", root, err)
	}
	return root, nil
}

// shortID is a per-run suffix for the compose project name: base-36
// nanotime, lowercase alphanumerics only (compose project name rules).
func shortID() string {
	return strconv.FormatInt(time.Now().UnixNano(), 36)
}

// mkTempDir creates the per-run temp dir, preferring /tmp/opencode when it
// exists (the environment's approved scratch space).
func mkTempDir() (string, error) {
	base := "/tmp/opencode"
	if _, err := os.Stat(base); err != nil {
		base = os.TempDir()
	}
	return os.MkdirTemp(base, "ctmgr-it-")
}

// requireTool verifies a control-plane binary is on PATH.
func requireTool(name string) error {
	if _, err := exec.LookPath(name); err != nil {
		return fmt.Errorf("%s not found on PATH: %w", name, err)
	}
	return nil
}

// checkDockerAlive verifies docker AND its compose plugin are usable; their
// absence is a skip reason (local dev without docker stays unbroken).
func checkDockerAlive() error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "info")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker info failed (%w): %s", err, strings.TrimSpace(string(out)))
	}
	cmd2 := exec.Command("docker", "compose", "version")
	if out2, err2 := cmd2.CombinedOutput(); err2 != nil {
		return fmt.Errorf("docker compose plugin unavailable (%w): %s", err2, strings.TrimSpace(string(out2)))
	}
	return nil
}

// step logs fixture progress to stderr (visible under -v / CI logs).
func step(msg string) {
	fmt.Fprintf(os.Stderr, "itests: %s\n", msg)
}
