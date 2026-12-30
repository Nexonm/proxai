package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"testing"

	"golang.org/x/crypto/ssh"
	"proxai/internal/proxy"
)

func TestChangedFingerprintRequiresExplicitTrust(t *testing.T) {
	key := func() ssh.PublicKey {
		p, _, e := ed25519.GenerateKey(rand.Reader)
		if e != nil {
			t.Fatal(e)
		}
		k, e := ssh.NewPublicKey(p)
		if e != nil {
			t.Fatal(e)
		}
		return k
	}
	before, after := key(), key()
	old := proxy.Server{HostKey: proxy.HostKeyLine(before)}
	if e := trustKey("lab", after, old, true, true); e == nil {
		t.Fatal("-yes silently allowed changed key")
	}
	if e := trustKey("lab", after, old, true, true, ssh.FingerprintSHA256(before)); e == nil {
		t.Fatal("old fingerprint accepted")
	}
	if e := trustKey("lab", after, old, true, true, ssh.FingerprintSHA256(after)); e != nil {
		t.Fatal(e)
	}
	if e := trustKey("lab", before, old, true, true); e != nil {
		t.Fatal(e)
	}
}
