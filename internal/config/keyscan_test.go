package config

import "testing"

func TestKeyscanHint(t *testing.T) {
	tests := []struct {
		name           string
		address        string
		knownHostsPath string
		want           string
	}{
		{
			name:           "bare host uses default port",
			address:        "host.example.com",
			knownHostsPath: "/home/u/.ssh/known_hosts",
			want:           "ssh-keyscan host.example.com >> /home/u/.ssh/known_hosts",
		},
		{
			name:           "non-default port needs -p",
			address:        "host.example.com:2222",
			knownHostsPath: "/home/u/.ssh/known_hosts",
			want:           "ssh-keyscan -p 2222 host.example.com >> /home/u/.ssh/known_hosts",
		},
		{
			name:           "explicit port 22 stays bare",
			address:        "host.example.com:22",
			knownHostsPath: "/tmp/known_hosts",
			want:           "ssh-keyscan host.example.com >> /tmp/known_hosts",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := KeyscanHint(tt.address, tt.knownHostsPath); got != tt.want {
				t.Errorf("KeyscanHint(%q, %q) = %q, want %q", tt.address, tt.knownHostsPath, got, tt.want)
			}
		})
	}
}
