package serversetup

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func testSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, p, e := ed25519.GenerateKey(rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	s, e := ssh.NewSignerFromKey(p)
	if e != nil {
		t.Fatal(e)
	}
	return s
}
func TestBootstrapStalledHandshakeCancellation(t *testing.T) {
	ln, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer ln.Close()
	go func() {
		c, e := ln.Accept()
		if e == nil {
			defer c.Close()
			<-time.After(time.Second)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, e = ConnectContext(ctx, Target{Addr: ln.Addr().String(), Login: "root"}, testSigner(t).PublicKey())
	if e == nil || time.Since(start) > 500*time.Millisecond {
		t.Fatal("stalled handshake did not terminate:", e)
	}
}
func TestBootstrapStrictProtocol(t *testing.T) {
	for _, tc := range []struct {
		name, out, stderr string
		status            uint32
		ok                bool
	}{{"valid", "::fact city Test\n::done\n", "", 0, true}, {"ssh-only-migration", "::fact ssh_layout migrated\n::done\n", "", 0, true}, {"password-marker", "::fact city Test\nlog done\n::done\n", "", 0, true}, {"password-fact", "::fact city done\n::done\n", "", 0, false}, {"missing", "", "::done\n", 0, false}, {"nonzero", "::done\n", "", 1, false}, {"duplicate", "::done\n::done\n", "", 0, false}, {"failed", "::fail sshd error\n::done\n", "", 0, false}} {
		t.Run(tc.name, func(t *testing.T) {
			signer := testSigner(t)
			ln, e := net.Listen("tcp", "127.0.0.1:0")
			if e != nil {
				t.Fatal(e)
			}
			defer ln.Close()
			cfg := &ssh.ServerConfig{PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil }}
			cfg.AddHostKey(signer)
			go func() {
				raw, e := ln.Accept()
				if e != nil {
					return
				}
				defer raw.Close()
				conn, chs, req, e := ssh.NewServerConn(raw, cfg)
				if e != nil {
					return
				}
				defer conn.Close()
				go ssh.DiscardRequests(req)
				for ch := range chs {
					c, rs, e := ch.Accept()
					if e != nil {
						return
					}
					for r := range rs {
						if r.Type == "exec" {
							if tc.name == "ssh-only-migration" {
								var request struct{ Command string }
								if err := ssh.Unmarshal(r.Payload, &request); err != nil || !strings.HasSuffix(request.Command, "'proxai-setup' 'setup' '--pubkey' 'test-public' '--role' 'relay' '--exit-host' '192.0.2.2' '--exit-port' '22'") {
									t.Error("wrong migration invocation")
								}
							}
							r.Reply(true, nil)
							c.Write([]byte(tc.out))
							c.Stderr().Write([]byte(tc.stderr))
							c.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{tc.status}))
							c.Close()
							break
						}
						r.Reply(false, nil)
					}
				}
			}()
			target := Target{Addr: ln.Addr().String(), Login: "root", Password: "secret"}
			if tc.name == "password-marker" || tc.name == "password-fact" {
				target.Password = "done"
			}
			if tc.name == "ssh-only-migration" {
				facts, e := UpdateSSH(context.Background(), target, signer.PublicKey(), "test-public", "relay", "192.0.2.2:22", nil)
				if e != nil || facts["ssh_layout"] != "migrated" {
					t.Fatal("SSH-only update failed:", e)
				}
				return
			}
			client, e := Connect(target, signer.PublicKey())
			if e != nil {
				t.Fatal(e)
			}
			defer client.Close()
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			facts, e := Run(ctx, client, target, "setup", Options{}, func(v Event) {
				if v.Kind == "log" && strings.Contains(v.Text, target.Password) {
					t.Error("secret leaked to display")
				}
			})
			if tc.name == "password-marker" && facts["city"] != "Test" {
				t.Fatal("valid facts corrupted")
			}
			if tc.name == "password-fact" && facts["city"] != "" {
				t.Fatal("secret fact persisted")
			}
			if (e == nil) != tc.ok {
				t.Fatal("result:", e)
			}
			var se *Error
			if e != nil && !errors.As(e, &se) {
				t.Fatal(e)
			}
		})
	}
}
