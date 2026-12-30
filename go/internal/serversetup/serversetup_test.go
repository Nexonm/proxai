package serversetup

import (
	"os/exec"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	for line, want := range map[string]Event{
		"::step sshd Разрешаю проброс": {Kind: "step", ID: "sshd", Text: "Разрешаю проброс"},
		"::ok user":                   {Kind: "ok", ID: "user"},
		"::fact public_ip 192.0.2.41": {Kind: "fact", Text: "public_ip 192.0.2.41"},
		"::done":                      {Kind: "done"},
		"Reading package lists...":    {Kind: "log", Text: "Reading package lists..."},
		"::weird x":                   {Kind: "log", Text: "::weird x"},
	} {
		if got := parse(line); got != want {
			t.Errorf("parse(%q) = %+v, want %+v", line, got, want)
		}
	}
}

func TestArgs(t *testing.T) {
	o := Options{PubKey: "ssh-ed25519 AAAA x@y", Role: "relay", ExitAddr: "192.0.2.42:2222", Fail2ban: true, WaitIdle: 30}
	got := strings.Join(o.args("setup"), " ")
	want := "setup --pubkey ssh-ed25519 AAAA x@y --role relay --exit-host 192.0.2.42 --exit-port 2222 --harden-fail2ban --wait-idle 30"
	if got != want {
		t.Errorf("args %q", got)
	}
	if got := strings.Join(o.args("revoke"), " "); got != "revoke --pubkey ssh-ed25519 AAAA x@y" {
		t.Errorf("revoke args %q", got)
	}
}

// The pasted command must decode back to the script and quote the key safely.
func TestPasteCommand(t *testing.T) {
	cmd := PasteCommand(Options{PubKey: "ssh-ed25519 AAAA it's@mac", Role: "exit"})
	b64 := strings.Fields(cmd)[1]
	out, err := exec.Command("sh", "-c", "echo "+b64+" | base64 -d").Output()
	if err != nil || string(out) != setupScript {
		t.Fatalf("script does not round-trip: %v", err)
	}
	if !strings.Contains(cmd, `'ssh-ed25519 AAAA it'\''s@mac'`) {
		t.Errorf("key not quoted: %s", cmd[len(cmd)-80:])
	}
}

func TestScriptSyntax(t *testing.T) {
	c := exec.Command("sh", "-n")
	c.Stdin = strings.NewReader(setupScript)
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v %s", err, out)
	}
}

func TestPasswordStdinNeverBecomesScript(t *testing.T) {
	cmd, input := setupInvocation("sudo -k -S -p '' ", true, "very-secret-password", "setup", Options{PubKey: "quoted'key", Role: "exit"})
	if input != "very-secret-password\n" || strings.Contains(cmd, "very-secret-password") || !strings.Contains(cmd, "exec </dev/null") || !strings.Contains(cmd, "sh' '-c'") {
		t.Fatal("password input is not separated from script")
	}
}
