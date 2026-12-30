package main

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

func processResources() (int, uint64, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-M", "-p", strconv.Itoa(os.Getpid()), "-o", "rss=").Output()
	if err != nil {
		return 0, 0, false
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) < 2 {
		return 0, 0, false
	}
	fields := strings.Fields(lines[1])
	if len(fields) == 0 {
		return 0, 0, false
	}
	rss, err := strconv.ParseUint(fields[len(fields)-1], 10, 64)
	if err != nil {
		return 0, 0, false
	}
	return len(lines) - 1, rss * 1024, true
}
