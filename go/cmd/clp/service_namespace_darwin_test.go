package main

import (
	"errors"
	"reflect"
	"testing"
)

func TestServiceNamespaceMigration(t *testing.T) {
	for _, success := range []bool{true, false} {
		t.Run(map[bool]string{true: "success", false: "rollback"}[success], func(t *testing.T) {
			var calls []string
			ops := namespaceMigration{
				exists: func(string) (bool, error) { return true, nil },
				stop:   func(label string) error { calls = append(calls, "stop "+label); return nil },
				start:  func(label, path string) error { calls = append(calls, "start "+label+" "+path); return nil },
				remove: func(path string) error { calls = append(calls, "remove "+path); return nil },
			}
			finish, err := prepareNamespaceMigration(ops)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(calls, []string{"stop com.proxai"}) {
				t.Fatalf("before install: %v", calls)
			}
			if err := finish(success); err != nil {
				t.Fatal(err)
			}
			want := []string{"stop com.proxai", "remove /Library/LaunchDaemons/com.proxai.plist"}
			if !success {
				want = []string{"stop com.proxai", "stop com.nexonm.proxai", "remove /Library/LaunchDaemons/com.nexonm.proxai.plist", "start com.proxai /Library/LaunchDaemons/com.proxai.plist"}
			}
			if !reflect.DeepEqual(calls, want) {
				t.Fatalf("got %v, want %v", calls, want)
			}
		})
	}
}

func TestServiceNamespaceAlreadyMigrated(t *testing.T) {
	finish, err := prepareNamespaceMigration(namespaceMigration{exists: func(string) (bool, error) { return false, nil }})
	if err != nil {
		t.Fatal(err)
	}
	if err := finish(true); err != nil {
		t.Fatal(err)
	}
}

func TestServiceNamespaceStopsOnUnloadFailure(t *testing.T) {
	blocked := errors.New("cannot unload old job")
	_, err := prepareNamespaceMigration(namespaceMigration{
		exists: func(string) (bool, error) { return true, nil },
		stop:   func(string) error { return blocked },
	})
	if !errors.Is(err, blocked) {
		t.Fatalf("unload failure lost: %v", err)
	}
}
