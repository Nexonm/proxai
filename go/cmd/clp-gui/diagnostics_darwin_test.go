package main

import "testing"

func TestProcessResources(t *testing.T) {
	threads, rss, ok := processResources()
	if !ok || threads < 1 || rss == 0 {
		t.Fatalf("invalid process resources: threads=%d rss=%d ok=%v", threads, rss, ok)
	}
}
