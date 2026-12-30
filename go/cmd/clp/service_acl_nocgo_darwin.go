//go:build darwin && !cgo

package main

// Non-cgo developer builds retain ACLs; startup checks still report a denied
// operation and the installer rolls back instead of claiming success.
type storageACL struct{}

func readStorageACL(int) (storageACL, error) { return storageACL{}, nil }
func (storageACL) present() bool             { return false }
func (storageACL) close()                    {}
func (storageACL) clear(int) error           { return nil }
func (storageACL) restore(int) error         { return nil }
