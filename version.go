// Package backend is the root of the module. It holds the one thing every
// program in it shares: the version of this source tree.
package backend

import (
	_ "embed"
	"strings"
)

// The VERSION file at the top of the repository is the only place the
// version is written. The programs carry it, and the release scripts read
// the same file to name the images they build, so the two cannot differ.
//
//go:embed VERSION
var versionFile string

// Version is the release this source tree is, for example "1.0.0".
func Version() string { return strings.TrimSpace(versionFile) }
