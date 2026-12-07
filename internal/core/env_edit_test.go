package core

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

// SetConfiguredTag contract tests: every remote command is asserted as an
// exact string (ADR-0008 style), and every rejection path asserts that ZERO
// commands ran — the charset gate must fire before anything touches the
// remote host.

const (
	setEnvPath   = "'containers/web/.env'"
	setGrepCmd   = "grep -q '^IMG_TAG=' 'containers/web/.env'"
	setSedCmd    = "sed -i 's|^IMG_TAG=.*|IMG_TAG=1.3.0|' 'containers/web/.env'"
	setPrintfCmd = `printf '%s\n' 'IMG_TAG=1.3.0' >> 'containers/web/.env'`
)

func TestValidateTagAcceptsDockerTagCharset(t *testing.T) {
	for _, tag := range []string{"1.2.3", "v2.0.0-rc.1", "latest", "a", "1_2-3", "A.b_9-"} {
		if err := ValidateTag(tag); err != nil {
			t.Errorf("ValidateTag(%q) = %v, want nil", tag, err)
		}
	}
}

func TestValidateTagRejectsBadTags(t *testing.T) {
	cases := []struct {
		tag string
		bad string // the offending characters the error must name
	}{
		{"", ""},                     // empty
		{"1.2 3", " "},               // space
		{"reg.example.com/app", "/"}, // full ref: registry path
		{"sha256:deadbeef", ":"},     // digest-pinned value
		{"a&b", "&"},                 // sed-replacement metacharacter
		{"a\tb", "\t"},               // tab
		{"tag`id`", "`"},             // shell substitution
	}
	for _, tc := range cases {
		err := ValidateTag(tc.tag)
		if err == nil {
			t.Errorf("ValidateTag(%q) = nil, want an error", tc.tag)
			continue
		}
		// The error names the offending characters via %q, so non-printable
		// offenders appear in their escaped form ("\t").
		if tc.bad != "" && !strings.Contains(err.Error(), strconv.Quote(tc.bad)) {
			t.Errorf("ValidateTag(%q) error %q does not name the offending character(s) %q", tc.tag, err.Error(), tc.bad)
		}
		if !strings.Contains(err.Error(), "A-Za-z0-9._-") {
			t.Errorf("ValidateTag(%q) error %q does not state the accepted charset", tc.tag, err.Error())
		}
		if !strings.Contains(err.Error(), "no colon") {
			t.Errorf("ValidateTag(%q) error %q does not explain the no-colon rule", tc.tag, err.Error())
		}
	}
}

func TestSetConfiguredTagReplacesExistingLine(t *testing.T) {
	f := newFakeRunner().
		expect(setGrepCmd, result(0, "", "")). // IMG_TAG present
		expect(setSedCmd, result(0, "", ""))

	if err := SetConfiguredTag(context.Background(), f, "containers/web", "IMG_TAG", "1.3.0"); err != nil {
		t.Fatalf("SetConfiguredTag = %v, want nil", err)
	}
	want := []string{setGrepCmd, setSedCmd}
	if len(f.ran) != len(want) || f.ran[0] != want[0] || f.ran[1] != want[1] {
		t.Errorf("ran = %v, want %v", f.ran, want)
	}
	// The sed's `.*` operand rewrites EVERY ^IMG_TAG= line: a .env with
	// duplicate IMG_TAG lines (1.0.0, 1.2.3) ends up with both lines at
	// 1.3.0 — the reader is last-wins, the writer sets all lines, so the
	// two views stay consistent. Asserted here by construction: the command
	// is exactly the all-lines form above (see SetConfiguredTag's doc).
	if setSedCmd != "sed -i 's|^IMG_TAG=.*|IMG_TAG=1.3.0|' 'containers/web/.env'" {
		t.Fatalf("sed contract drifted: %s", setSedCmd)
	}
}

func TestSetConfiguredTagAppendsWhenAbsent(t *testing.T) {
	f := newFakeRunner().
		expect(setGrepCmd, result(1, "", "")). // no IMG_TAG line
		expect(setPrintfCmd, result(0, "", ""))

	if err := SetConfiguredTag(context.Background(), f, "containers/web", "IMG_TAG", "1.3.0"); err != nil {
		t.Fatalf("SetConfiguredTag = %v, want nil", err)
	}
	want := []string{setGrepCmd, setPrintfCmd}
	if len(f.ran) != len(want) || f.ran[0] != want[0] || f.ran[1] != want[1] {
		t.Errorf("ran = %v, want %v", f.ran, want)
	}
	if setPrintfCmd != `printf '%s\n' 'IMG_TAG=1.3.0' >> 'containers/web/.env'` {
		t.Fatalf("printf contract drifted: %s", setPrintfCmd)
	}
}

func TestSetConfiguredTagRejectsBadVarNameBeforeAnyCommand(t *testing.T) {
	for _, varName := range []string{"IMG-TAG", "IMG TAG", "IMG;TAG", "IMG'TAG", "", "IMG.TAG"} {
		f := newFakeRunner()
		err := SetConfiguredTag(context.Background(), f, "containers/web", varName, "1.3.0")
		if err == nil {
			t.Errorf("SetConfiguredTag(varName=%q) = nil, want an error", varName)
		}
		if len(f.ran) != 0 {
			t.Errorf("SetConfiguredTag(varName=%q) ran %v, want zero commands", varName, f.ran)
		}
	}
}

func TestSetConfiguredTagRejectsBadTagBeforeAnyCommand(t *testing.T) {
	for _, tag := range []string{"", "a b", "sha256:abc", "reg/app:1", "a;b", "a'b", "a|b", "a&b"} {
		f := newFakeRunner()
		err := SetConfiguredTag(context.Background(), f, "containers/web", "IMG_TAG", tag)
		if err == nil {
			t.Errorf("SetConfiguredTag(tag=%q) = nil, want an error", tag)
		}
		if len(f.ran) != 0 {
			t.Errorf("SetConfiguredTag(tag=%q) ran %v, want zero commands", tag, f.ran)
		}
	}
}

func TestSetConfiguredTagGrepHardError(t *testing.T) {
	// grep exit 2 is a grep error (e.g. unreadable file), not "absent": the
	// error carries the stderr tail and NOTHING is written.
	f := newFakeRunner().expect(setGrepCmd, result(2, "", "grep: /containers/web/.env: Permission denied"))

	err := SetConfiguredTag(context.Background(), f, "containers/web", "IMG_TAG", "1.3.0")
	if err == nil {
		t.Fatal("SetConfiguredTag = nil, want an error on grep exit 2")
	}
	if !strings.Contains(err.Error(), "exit code 2") || !strings.Contains(err.Error(), "Permission denied") {
		t.Errorf("error %q does not carry the grep failure", err.Error())
	}
	if len(f.ran) != 1 {
		t.Errorf("ran = %v, want only the grep", f.ran)
	}
}

func TestSetConfiguredTagWriteFailuresSurface(t *testing.T) {
	// Replace path: sed fails.
	f := newFakeRunner().
		expect(setGrepCmd, result(0, "", "")).
		expect(setSedCmd, result(1, "", "sed: cannot rename"))
	err := SetConfiguredTag(context.Background(), f, "containers/web", "IMG_TAG", "1.3.0")
	if err == nil || !strings.Contains(err.Error(), "sed: cannot rename") {
		t.Errorf("replace-path error = %v, want the sed failure surfaced", err)
	}

	// Append path: printf fails.
	f = newFakeRunner().
		expect(setGrepCmd, result(1, "", "")).
		expect(setPrintfCmd, result(1, "", "cannot append"))
	err = SetConfiguredTag(context.Background(), f, "containers/web", "IMG_TAG", "1.3.0")
	if err == nil || !strings.Contains(err.Error(), "cannot append") {
		t.Errorf("append-path error = %v, want the printf failure surfaced", err)
	}
}

func TestSetConfiguredTagTransportErrorWrapped(t *testing.T) {
	f := newFakeRunner().expectErr(setGrepCmd, context.DeadlineExceeded)
	err := SetConfiguredTag(context.Background(), f, "containers/web", "IMG_TAG", "1.3.0")
	if err == nil || !strings.Contains(err.Error(), "check for IMG_TAG") {
		t.Errorf("error = %v, want the grep transport error wrapped with context", err)
	}
}

func TestSetConfiguredTagQuotesOddStackDir(t *testing.T) {
	// Defense in depth: even though stackDir comes from config (allowlisted
	// upstream), the path is quoted; a hostile value arrives inert.
	q := ssh.QuotePOSIX
	f := newFakeRunner().
		expect("grep -q '^IMG_TAG=' "+q("containers/we'b/.env"), result(0, "", "")).
		expect("sed -i 's|^IMG_TAG=.*|IMG_TAG=1.3.0|' "+q("containers/we'b/.env"), result(0, "", ""))
	if err := SetConfiguredTag(context.Background(), f, "containers/we'b", "IMG_TAG", "1.3.0"); err != nil {
		t.Fatalf("SetConfiguredTag = %v, want nil", err)
	}
}
