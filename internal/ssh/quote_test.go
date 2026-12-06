package ssh

import "testing"

func TestQuotePOSIX(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"simple name", "containers", "'containers'"},
		{"empty", "", "''"},
		{"space", "my stacks", "'my stacks'"},
		{"embedded single quote", "it's", `'it'\''s'`},
		{"shell metacharacters", `a'b;$(evil)`, `'a'\''b;$(evil)'`},
		{"path", "/srv/containers", "'/srv/containers'"},
		{"already quoted", "'containers'", `''\''containers'\'''`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := QuotePOSIX(tt.in); got != tt.want {
				t.Errorf("QuotePOSIX(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}
