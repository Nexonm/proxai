// clp-awg-server is installed as a restricted userspace service on an exit.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/amnezia-vpn/amneziawg-go/v3/conn"
	"github.com/amnezia-vpn/amneziawg-go/v3/device"
	"proxai/internal/awgserver"
)

type config struct {
	PrivateKey    string `json:"privateKey"`
	PeerPublicKey string `json:"peerPublicKey"`
	HeaderKey     string `json:"headerKey"`
	Port          int    `json:"port"`
	DNS           string `json:"dns"`
}

var hexKey = regexp.MustCompile(`^[0-9a-f]{64}$`)

func run(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var c config
	if err = json.Unmarshal(data, &c); err != nil {
		return err
	}
	if !hexKey.MatchString(c.PrivateKey) || !hexKey.MatchString(c.PeerPublicKey) || !hexKey.MatchString(c.HeaderKey) || c.Port < 1024 || c.Port > 65535 {
		return errors.New("invalid AWG configuration")
	}
	stack, err := awgserver.New(c.DNS)
	if err != nil {
		return err
	}
	dev := device.NewDevice(stack, conn.NewDefaultBind(), device.NewLogger(device.LogLevelError, "awg: "))
	defer dev.Close()
	uapi := fmt.Sprintf("private_key=%s\nlisten_port=%d\njc=3\njmin=40\njmax=70\ns1=20\ns2=30\ns3=20\ns4=20\nheader_protection_key=%s\npublic_key=%s\nallowed_ip=10.77.0.2/32\n", c.PrivateKey, c.Port, c.HeaderKey, c.PeerPublicKey)
	if err = dev.IpcSet(uapi); err != nil {
		return errors.New("invalid AWG device parameters")
	}
	if err = dev.Up(); err != nil {
		return fmt.Errorf("AWG start: %w", err)
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, os.Interrupt)
	defer signal.Stop(sig)
	if err := notifyReady(); err != nil {
		return fmt.Errorf("notify AWG readiness: %w", err)
	}
	return waitForDevice(sig, dev.Wait())
}

// Type=notify prevents systemd reporting readiness before dev.Up has bound UDP.
// Direct/manual runs have no NOTIFY_SOCKET and require no notification.
func notifyReady() error {
	path := os.Getenv("NOTIFY_SOCKET")
	if path == "" {
		return nil
	}
	c, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		return err
	}
	defer c.Close()
	if err := c.SetWriteDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return err
	}
	_, err = c.Write([]byte("READY=1"))
	return err
}

func waitForDevice(signals <-chan os.Signal, stopped <-chan struct{}) error {
	select {
	case <-signals:
		return nil
	case <-stopped:
		return errors.New("AWG device stopped unexpectedly")
	}
}
func main() {
	if len(os.Args) != 2 || strings.TrimSpace(os.Args[1]) == "" {
		log.Fatal("usage: clp-awg-server CONFIG")
	}
	if err := run(os.Args[1]); err != nil {
		log.Fatal(err)
	}
}
