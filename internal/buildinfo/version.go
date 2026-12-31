// Package buildinfo holds the shared gateway, worker and manager version.
package buildinfo

// Version is the default for local builds. Release builds override it with
// the Git tag (without its leading v) via -ldflags -X.
var Version = "0.9.10"
