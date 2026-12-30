//go:build !darwin

package main

func processResources() (int, uint64, bool) { return 0, 0, false }
