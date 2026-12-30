package serversetup

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"

	"proxai/internal/proxy"
)

// ExistingAWG protects the known peer across repeated setup or server aliases.
func ExistingAWG(c *proxy.Config, name, addr string) bool {
	return proxy.HasAWGForTarget(c, name, addr)
}

// NewAWGProfileName never intentionally reuses an existing profile name. The
// unpredictable suffix also avoids accidental simultaneous update collisions.
func NewAWGProfileName(c *proxy.Config, name string) (string, error) {
	for i := 0; i < 5; i++ {
		var nonce [8]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return "", err
		}
		candidate := "v2-" + hex.EncodeToString(nonce[:])
		if len(name) < 120 {
			candidate = name + "-" + candidate
		}
		if _, ok := c.AWGProfiles[candidate]; !ok && proxy.ValidServerName(candidate) == nil {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("could not choose an unused AWG profile name")
}

// UpgradeAWGTargetUnchanged accepts both exit and relay-labelled app-managed
// servers: AWG is an independent direct tunnel, not an SSH relay chain.
func UpgradeAWGTargetUnchanged(c *proxy.Config, name string, original proxy.Server) bool {
	current, ok := c.Servers[name]
	return ok && original.AppManaged() && current.AppManaged() && current.Addr() == original.Addr() && current.HostKey == original.HostKey && current.IsExit() == original.IsExit() && current.ExpectedIP == original.ExpectedIP
}
