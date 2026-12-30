package main

import (
	"os"
	"runtime"
	"testing"
)

func TestValidateArchitecture(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Mach-O test executable required")
	}
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err = validateArchitecture(path, runtime.GOARCH); err != nil {
		t.Fatal(err)
	}
	wrong := "amd64"
	if runtime.GOARCH == "amd64" {
		wrong = "arm64"
	}
	if err = validateArchitecture(path, wrong); err == nil {
		t.Fatal("wrong architecture accepted")
	}
}
