//go:build !darwin

package main

func cmdUpdate(_ []string) int { return macOnly("update") }

func cmdServiceWithUpdateLock(o *opts, args []string) int { return cmdService(o, args) }
