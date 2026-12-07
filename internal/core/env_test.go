package core

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

const catCmd = "cat 'containers/web/.env'"

func TestReadConfiguredTagPlainValue(t *testing.T) {
	f := newFakeRunner().expect(catCmd, result(0, "IMG_TAG=1.2.3\n", ""))

	tag, configured, err := ReadConfiguredTag(context.Background(), f, "containers/web")
	if err != nil {
		t.Fatalf("ReadConfiguredTag = %v, want nil", err)
	}
	if !configured || tag != "1.2.3" {
		t.Errorf("got tag=%q configured=%v, want 1.2.3/true", tag, configured)
	}
}

func TestReadConfiguredTagQuotedValue(t *testing.T) {
	f := newFakeRunner().expect(catCmd, result(0, "IMG_TAG=\"v2.0\"\n", ""))

	tag, configured, err := ReadConfiguredTag(context.Background(), f, "containers/web")
	if err != nil {
		t.Fatalf("ReadConfiguredTag = %v, want nil", err)
	}
	if !configured || tag != "v2.0" {
		t.Errorf("got tag=%q configured=%v, want v2.0/true", tag, configured)
	}
}

func TestReadConfiguredTagSingleQuotedValue(t *testing.T) {
	f := newFakeRunner().expect(catCmd, result(0, "IMG_TAG='v3'\n", ""))

	tag, configured, err := ReadConfiguredTag(context.Background(), f, "containers/web")
	if err != nil {
		t.Fatalf("ReadConfiguredTag = %v, want nil", err)
	}
	if !configured || tag != "v3" {
		t.Errorf("got tag=%q configured=%v, want v3/true", tag, configured)
	}
}

func TestReadConfiguredTagExportPrefix(t *testing.T) {
	f := newFakeRunner().expect(catCmd, result(0, "export IMG_TAG=1.0\n", ""))

	tag, configured, err := ReadConfiguredTag(context.Background(), f, "containers/web")
	if err != nil {
		t.Fatalf("ReadConfiguredTag = %v, want nil", err)
	}
	if !configured || tag != "1.0" {
		t.Errorf("got tag=%q configured=%v, want 1.0/true", tag, configured)
	}
}

func TestReadConfiguredTagCRLF(t *testing.T) {
	// CRLF line endings (edited on Windows) must not pollute the tag value.
	f := newFakeRunner().expect(catCmd, result(0, "OTHER=x\r\nIMG_TAG=1.5\r\n", ""))

	tag, configured, err := ReadConfiguredTag(context.Background(), f, "containers/web")
	if err != nil {
		t.Fatalf("ReadConfiguredTag = %v, want nil", err)
	}
	if !configured || tag != "1.5" {
		t.Errorf("got tag=%q configured=%v, want 1.5/true", tag, configured)
	}
}

func TestReadConfiguredTagCommentsAndBlankLines(t *testing.T) {
	f := newFakeRunner().expect(catCmd, result(0, "# IMG_TAG=0.0.1\n\n  # comment\nIMG_TAG=2.1\n", ""))

	tag, configured, err := ReadConfiguredTag(context.Background(), f, "containers/web")
	if err != nil {
		t.Fatalf("ReadConfiguredTag = %v, want nil", err)
	}
	if !configured || tag != "2.1" {
		t.Errorf("got tag=%q configured=%v, want 2.1/true", tag, configured)
	}
}

func TestReadConfiguredTagDuplicateKeysLastWins(t *testing.T) {
	f := newFakeRunner().expect(catCmd, result(0, "IMG_TAG=1.0\nIMG_TAG=1.1\n", ""))

	tag, configured, err := ReadConfiguredTag(context.Background(), f, "containers/web")
	if err != nil {
		t.Fatalf("ReadConfiguredTag = %v, want nil", err)
	}
	if !configured || tag != "1.1" {
		t.Errorf("got tag=%q configured=%v, want 1.1/true (last wins)", tag, configured)
	}
}

func TestReadConfiguredTagMissingFile(t *testing.T) {
	// No .env at all: not configured, but NOT an error — a stack may exist
	// before its IMG_TAG is set (ADR-0003).
	f := newFakeRunner().expect(catCmd, result(1, "", "cat: containers/web/.env: No such file or directory"))

	tag, configured, err := ReadConfiguredTag(context.Background(), f, "containers/web")
	if err != nil {
		t.Fatalf("ReadConfiguredTag = %v, want nil for a missing .env", err)
	}
	if configured || tag != "" {
		t.Errorf("got tag=%q configured=%v, want empty/false", tag, configured)
	}
}

func TestReadConfiguredTagNoIMGTag(t *testing.T) {
	f := newFakeRunner().expect(catCmd, result(0, "POSTGRES_PASSWORD=hunter2\nOTHER=thing\n", ""))

	tag, configured, err := ReadConfiguredTag(context.Background(), f, "containers/web")
	if err != nil {
		t.Fatalf("ReadConfiguredTag = %v, want nil", err)
	}
	if configured || tag != "" {
		t.Errorf("got tag=%q configured=%v, want empty/false", tag, configured)
	}
}

func TestReadConfiguredTagTruncated(t *testing.T) {
	// Truncated output must error — the tag could have been cut mid-value and
	// half a tag is worse than no answer (never partial data).
	f := newFakeRunner().expect(catCmd, ssh.Result{ExitCode: 0, Stdout: "IMG_TAG=1.", Truncated: true})

	_, _, err := ReadConfiguredTag(context.Background(), f, "containers/web")
	if err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Errorf("err = %v, want a truncation error", err)
	}
}

func TestReadConfiguredTagOtherCatFailure(t *testing.T) {
	// cat failing for a reason other than a missing file is a real error.
	f := newFakeRunner().expect(catCmd, result(1, "", "cat: containers/web/.env: Permission denied"))

	_, _, err := ReadConfiguredTag(context.Background(), f, "containers/web")
	if err == nil || !strings.Contains(err.Error(), "Permission denied") {
		t.Errorf("err = %v, want the cat failure", err)
	}
}

func TestReadConfiguredTagTransportError(t *testing.T) {
	f := newFakeRunner().expectErr(catCmd, errors.New("connection reset"))

	_, _, err := ReadConfiguredTag(context.Background(), f, "containers/web")
	if err == nil || !strings.Contains(err.Error(), "connection reset") {
		t.Errorf("err = %v, want the transport error", err)
	}
}

func TestReadConfiguredTagQuotesStackDir(t *testing.T) {
	// stackDir is always quoted into the cat command, whatever its content.
	// stackDir is normally stacksDir/name (name remote-derived), so the
	// quoted form must survive hostile name characters.
	hostile := `a'; b`
	f := newFakeRunner().
		expect("cat "+ssh.QuotePOSIX("containers/"+hostile+"/.env"), result(1, "", "cat: ...: No such file or directory"))

	_, _, err := ReadConfiguredTag(context.Background(), f, "containers/"+hostile)
	if err != nil {
		t.Fatalf("ReadConfiguredTag = %v, want nil (missing .env)", err)
	}
}

func TestParseEnvIMGTagUnit(t *testing.T) {
	tests := []struct {
		name    string
		content string
		tag     string
		found   bool
	}{
		{"empty", "", "", false},
		{"only comment", "# IMG_TAG=1\n", "", false},
		{"no equals", "IMG_TAG\n", "", false},
		{"export no value", "export IMG_TAG=\n", "", true},
		{"spaces around key", "  IMG_TAG = 1.0 \n", "1.0", true},
		{"mismatched quotes kept", "IMG_TAG=\"1.0\n", "\"1.0", true},
		{"last wins over quoted", "IMG_TAG='a'\nIMG_TAG=b\n", "b", true},
		{"similar key ignored", "IMG_TAGS=1\nIMG_TAG=2\n", "2", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tag, found := parseEnvIMGTag(tt.content)
			if tag != tt.tag || found != tt.found {
				t.Errorf("parseEnvIMGTag(%q) = %q, %v; want %q, %v", tt.content, tag, found, tt.tag, tt.found)
			}
		})
	}
}
