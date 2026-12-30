// Package version contains the application's release version.
package version

import (
	_ "embed"
	"strings"
)

//go:embed VERSION
var release string

// Release is shared by the GUI and the macOS bundle build.
func Release() string { return strings.TrimSpace(release) }
