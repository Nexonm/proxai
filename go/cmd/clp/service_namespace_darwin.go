package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"time"
)

const (
	legacyServiceLabel = "com.proxai"
	legacyServicePlist = "/Library/LaunchDaemons/com.proxai.plist"
)

type namespaceMigration struct {
	exists func(string) (bool, error)
	stop   func(string) error
	start  func(string, string) error
	remove func(string) error
}

func serviceNamespace() namespaceMigration {
	return namespaceMigration{
		exists: func(path string) (bool, error) {
			_, err := os.Stat(path)
			if os.IsNotExist(err) {
				return false, nil
			}
			return err == nil, err
		},
		stop: stopServiceLabel,
		start: func(label, path string) error {
			out, err := exec.Command("launchctl", "bootstrap", "system", path).CombinedOutput()
			if err != nil {
				return fmt.Errorf("restore %s: %w: %s", label, err, out)
			}
			return nil
		},
		remove: func(path string) error {
			err := os.Remove(path)
			if os.IsNotExist(err) {
				return nil
			}
			return err
		},
	}
}

func stopServiceLabel(label string) error {
	loaded := func() bool { return exec.Command("launchctl", "print", "system/"+label).Run() == nil }
	if !loaded() {
		return nil
	}
	if out, err := exec.Command("launchctl", "bootout", "system/"+label).CombinedOutput(); err != nil {
		return fmt.Errorf("stop %s: %w: %s", label, err, out)
	}
	for end := time.Now().Add(10 * time.Second); loaded(); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(end) {
			return fmt.Errorf("service %s did not unload", label)
		}
	}
	return nil
}

func prepareServiceMigration() (func(bool) error, error) {
	return prepareNamespaceMigration(serviceNamespace())
}

// Stop the old job before starting the new one. Keep its plist until the new
// daemon answers, so a failed installation can restore the working service.
func prepareNamespaceMigration(ops namespaceMigration) (func(bool) error, error) {
	exists, err := ops.exists(legacyServicePlist)
	if err != nil {
		return nil, err
	}
	if !exists {
		return func(bool) error { return nil }, nil
	}
	if err := ops.stop(legacyServiceLabel); err != nil {
		return nil, err
	}
	return func(success bool) error {
		if success {
			return ops.remove(legacyServicePlist)
		}
		// Do not leave both plists to compete for the ports at the next boot.
		if err := ops.stop(serviceLabel); err != nil {
			return err
		}
		return errors.Join(ops.remove(servicePlist), ops.start(legacyServiceLabel, legacyServicePlist))
	}, nil
}

func finishServiceMigration(result *error, finish func(bool) error) {
	*result = errors.Join(*result, finish(*result == nil))
}

func uninstallServiceNamespace() error {
	ops := serviceNamespace()
	for _, entry := range [][2]string{{serviceLabel, servicePlist}, {legacyServiceLabel, legacyServicePlist}} {
		if err := ops.stop(entry[0]); err != nil {
			return err
		}
		if err := ops.remove(entry[1]); err != nil {
			return err
		}
	}
	return nil
}
