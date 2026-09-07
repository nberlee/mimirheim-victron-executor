// Package version carries the build identity of the executor.
package version

// These values are set at build time with -ldflags "-X ...".
var (
	// Version is the release version.
	Version = "dev"
	// Commit is the git commit the binary was built from.
	Commit = "unknown"
	// BuildDate is the build timestamp.
	BuildDate = "unknown"
)

// String returns a one-line build identity.
func String() string {
	return Version + " (commit " + Commit + ", built " + BuildDate + ")"
}
