package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

func TestComposeFileExportedProbe(t *testing.T) {
	// The exported ComposeFile is the discovery probe under another name:
	// compose.yml preferred (ADR-0003), docker-compose.yml as fallback, ""
	// for a plain directory. The exact probe command is the contract.
	const probe = "if [ -f 'containers/web/compose.yml' ]; then echo compose.yml; elif [ -f 'containers/web/docker-compose.yml' ]; then echo docker-compose.yml; fi"

	t.Run("prefers compose.yml", func(t *testing.T) {
		f := newFakeRunner().expect(probe, result(0, "compose.yml\n", ""))
		cf, err := ComposeFile(context.Background(), f, "containers/web")
		if err != nil || cf != "compose.yml" {
			t.Errorf("ComposeFile = (%q, %v), want compose.yml", cf, err)
		}
		if len(f.ran) != 1 || f.ran[0] != probe {
			t.Errorf("ran %v, want exactly the discovery probe command", f.ran)
		}
	})
	t.Run("falls back to docker-compose.yml", func(t *testing.T) {
		f := newFakeRunner().expect(probe, result(0, "docker-compose.yml\n", ""))
		cf, err := ComposeFile(context.Background(), f, "containers/web")
		if err != nil || cf != "docker-compose.yml" {
			t.Errorf("ComposeFile = (%q, %v), want docker-compose.yml", cf, err)
		}
	})
	t.Run("no compose file", func(t *testing.T) {
		f := newFakeRunner().expect(probe, result(0, "", ""))
		cf, err := ComposeFile(context.Background(), f, "containers/web")
		if err != nil || cf != "" {
			t.Errorf("ComposeFile = (%q, %v), want (\"\", nil)", cf, err)
		}
	})
	t.Run("transport error surfaces", func(t *testing.T) {
		f := newFakeRunner().expectErr(probe, errors.New("session closed"))
		if _, err := ComposeFile(context.Background(), f, "containers/web"); err == nil || !strings.Contains(err.Error(), "session closed") {
			t.Errorf("err = %v, want the transport failure", err)
		}
	})
}

func TestDiscoverStacksBothComposeFiles(t *testing.T) {
	f := newFakeRunner().
		expect("ls -1 'containers'", result(0, "web\napi\n", "")).
		expect("if [ -f 'containers/web/compose.yml' ]; then echo compose.yml; elif [ -f 'containers/web/docker-compose.yml' ]; then echo docker-compose.yml; fi", result(0, "compose.yml\n", "")).
		expect("if [ -f 'containers/api/compose.yml' ]; then echo compose.yml; elif [ -f 'containers/api/docker-compose.yml' ]; then echo docker-compose.yml; fi", result(0, "docker-compose.yml\n", ""))

	names, err := DiscoverStacks(context.Background(), f, "containers")
	if err != nil {
		t.Fatalf("DiscoverStacks = %v, want nil", err)
	}
	if len(names) != 2 || names[0] != "web" || names[1] != "api" {
		t.Errorf("names = %v, want [web api]", names)
	}
	if len(f.ran) != 3 {
		t.Errorf("ran %d commands, want 3 (one ls + one probe per candidate)", len(f.ran))
	}
}

func TestDiscoverStacksPrefersComposeYml(t *testing.T) {
	// When a directory holds both filenames, the probe must echo the
	// compose.yml branch first (ADR-0003 preference) — the fake answers from
	// the first branch, and the probe command itself encodes the order.
	f := newFakeRunner().
		expect("ls -1 'containers'", result(0, "web\n", "")).
		expect("if [ -f 'containers/web/compose.yml' ]; then echo compose.yml; elif [ -f 'containers/web/docker-compose.yml' ]; then echo docker-compose.yml; fi", result(0, "compose.yml\n", ""))

	names, err := DiscoverStacks(context.Background(), f, "containers")
	if err != nil {
		t.Fatalf("DiscoverStacks = %v, want nil", err)
	}
	if len(names) != 1 || names[0] != "web" {
		t.Errorf("names = %v, want [web]", names)
	}
	if got := f.ran[1]; !strings.HasPrefix(got, "if [ -f 'containers/web/compose.yml' ]") {
		t.Errorf("probe = %q, want the compose.yml branch checked first", got)
	}
}

func TestDiscoverStacksSkipsPlainDirectories(t *testing.T) {
	// A candidate with no compose file (probe exits 0 with no output) is
	// skipped; empty ls lines are ignored.
	f := newFakeRunner().
		expect("ls -1 'containers'", result(0, "\nweb\n\nnotes\n", "")).
		expect("if [ -f 'containers/web/compose.yml' ]; then echo compose.yml; elif [ -f 'containers/web/docker-compose.yml' ]; then echo docker-compose.yml; fi", result(0, "compose.yml\n", "")).
		expect("if [ -f 'containers/notes/compose.yml' ]; then echo compose.yml; elif [ -f 'containers/notes/docker-compose.yml' ]; then echo docker-compose.yml; fi", result(0, "", ""))

	names, err := DiscoverStacks(context.Background(), f, "containers")
	if err != nil {
		t.Fatalf("DiscoverStacks = %v, want nil", err)
	}
	if len(names) != 1 || names[0] != "web" {
		t.Errorf("names = %v, want [web] (plain dirs skipped)", names)
	}
}

func TestDiscoverStacksEmptyDir(t *testing.T) {
	// An empty stacks dir is a valid "no stacks" state: nil, nil — not an
	// error, and not an empty non-nil slice.
	f := newFakeRunner().expect("ls -1 'containers'", result(0, "", ""))

	names, err := DiscoverStacks(context.Background(), f, "containers")
	if err != nil {
		t.Fatalf("DiscoverStacks = %v, want nil", err)
	}
	if names != nil {
		t.Errorf("names = %#v, want nil for an empty dir", names)
	}
}

func TestDiscoverStacksLsFails(t *testing.T) {
	f := newFakeRunner().expect("ls -1 'containers'", result(2, "", "ls: cannot access 'containers': Permission denied"))

	_, err := DiscoverStacks(context.Background(), f, "containers")
	if err == nil {
		t.Fatal("DiscoverStacks = nil error, want the ls failure")
	}
	if !strings.Contains(err.Error(), "Permission denied") {
		t.Errorf("err = %v, want the remote stderr included", err)
	}
}

func TestDiscoverStacksLsTruncated(t *testing.T) {
	// Truncated output must error (never partial data), not yield a
	// half-parsed candidate list.
	f := newFakeRunner().expect("ls -1 'containers'", ssh.Result{ExitCode: 0, Stdout: "web\nap", Truncated: true})

	_, err := DiscoverStacks(context.Background(), f, "containers")
	if err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Errorf("err = %v, want a truncation error", err)
	}
}

func TestDiscoverStacksTransportError(t *testing.T) {
	f := newFakeRunner().expectErr("ls -1 'containers'", errors.New("connection reset"))

	_, err := DiscoverStacks(context.Background(), f, "containers")
	if err == nil || !strings.Contains(err.Error(), "connection reset") {
		t.Errorf("err = %v, want the transport error", err)
	}
}

func TestDiscoverStacksDirMissingSentinel(t *testing.T) {
	// A missing stacks dir maps to the sentinel (wrapped, so errors.Is
	// matches) so the cmd layer can print the host-check hint.
	f := newFakeRunner().expect("ls -1 'containers'", result(2, "", "ls: cannot access 'containers': No such file or directory"))

	_, err := DiscoverStacks(context.Background(), f, "containers")
	if !errors.Is(err, ErrStacksDirMissing) {
		t.Errorf("err = %v, want wrapped ErrStacksDirMissing", err)
	}
}

func TestDiscoverStacksQuotesStacksDir(t *testing.T) {
	// stacksDir is always quoted, whatever its content (config allowlists it,
	// but discovery defends itself per the M1 pattern).
	f := newFakeRunner().expect("ls -1 'my stacks'", result(0, "", ""))

	names, err := DiscoverStacks(context.Background(), f, "my stacks")
	if err != nil {
		t.Fatalf("DiscoverStacks = %v, want nil", err)
	}
	if names != nil {
		t.Errorf("names = %#v, want nil", names)
	}
}

func TestDiscoverStacksWeirdCandidateNamesStayQuoted(t *testing.T) {
	// Remote-derived names may contain anything a filename can hold. They are
	// kept as candidates but every command embeds them single-quoted, so a
	// hostile name can never smuggle shell syntax (rule 1).
	hostile := `$(evil)'; rm -rf /; echo '`
	// The expected probe is built the same way the code builds it: the full
	// path (stacksDir + name + file) through ssh.QuotePOSIX. Computing it
	// here keeps the test readable while still pinning the exact bytes sent
	// to the remote shell.
	wantProbe := fmt.Sprintf(
		"if [ -f %s ]; then echo compose.yml; elif [ -f %s ]; then echo docker-compose.yml; fi",
		ssh.QuotePOSIX("containers/"+hostile+"/compose.yml"),
		ssh.QuotePOSIX("containers/"+hostile+"/docker-compose.yml"),
	)
	f := newFakeRunner().
		expect("ls -1 'containers'", result(0, hostile+"\n", "")).
		expect(wantProbe, result(0, "compose.yml\n", ""))

	names, err := DiscoverStacks(context.Background(), f, "containers")
	if err != nil {
		t.Fatalf("DiscoverStacks = %v, want nil", err)
	}
	if len(names) != 1 || names[0] != hostile {
		t.Errorf("names = %v, want the hostile name preserved for display", names)
	}
}

func TestDiscoverStacksProbeTransportError(t *testing.T) {
	// A transport failure during the compose-file probe is not "plain
	// directory": it must surface as an error, not silently drop the stack.
	f := newFakeRunner().
		expect("ls -1 'containers'", result(0, "web\n", "")).
		expectErr("if [ -f 'containers/web/compose.yml' ]; then echo compose.yml; elif [ -f 'containers/web/docker-compose.yml' ]; then echo docker-compose.yml; fi", errors.New("session closed"))

	_, err := DiscoverStacks(context.Background(), f, "containers")
	if err == nil || !strings.Contains(err.Error(), "session closed") {
		t.Errorf("err = %v, want the probe transport error", err)
	}
}
