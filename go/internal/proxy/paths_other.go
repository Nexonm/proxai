//go:build !darwin

package proxy

// On other platforms an actual save still reports permission failure.
func checkReplaceAccess(string) error { return nil }
