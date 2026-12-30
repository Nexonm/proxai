package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseLaunchdPID(t *testing.T) {
	for _, tc := range []struct {
		out  string
		good bool
	}{
		{"system/test = {\n\tpid = 123\n\tchildren = {\n\t\tpid = 999\n\t}\n}", true},
		{"\tpid = 0", false},
		{"\tpid = 123\n\tpid = 456", false},
		{"\t\tpid = 123", false},
	} {
		pid, err := parseServicePID(tc.out)
		if tc.good && (err != nil || pid != 123) || !tc.good && err == nil {
			t.Fatalf("PID parsing: %d %v, expected success=%v", pid, err, tc.good)
		}
	}
}

func TestRollbackPlistLogRedirection(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "service.plist")
	// Never point a fixture at the real legacy directory.
	raw := `<?xml version="1.0"?><plist version="1.0"><dict><key>Label</key><string>test</string><key>StandardErrorPath</key><string>/tmp/untrusted-fixture/daemon.log</string><key>ProgramArguments</key><array><string>/test/binary</string></array></dict></plist>`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	safe := filepath.Join(dir, "protected.log")
	if err := rewritePlistLogs(path, safe); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"StandardErrorPath", "StandardOutPath", "ProgramArguments:0"} {
		data, err := exec.Command("/usr/libexec/PlistBuddy", "-c", "Print :"+k, path).Output()
		want := safe
		if k == "ProgramArguments:0" {
			want = "/test/binary"
		}
		if err != nil || strings.TrimSpace(string(data)) != want {
			t.Fatalf("unexpected %s: %s %v", k, data, err)
		}
	}
}

func TestRepairUserPriority(t *testing.T) {
	for _, tc := range []struct{ explicit, existing, fallback, want string }{
		{"new", "old", "gui", "new"},
		{"", "old", "gui", "old"},
		{"", "", "gui", "gui"},
		{"", "", "", ""},
	} {
		if got := repairUser(tc.explicit, tc.existing, tc.fallback); got != tc.want {
			t.Fatalf("repair user priority: got %q want %q", got, tc.want)
		}
	}
}
