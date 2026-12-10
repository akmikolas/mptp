// Package version holds the mptp build version.
package version

// Version is the current mptp release version.
//
// It is a var (not a const) so that the release pipeline can inject the real
// version at link time, e.g.
//
//	-ldflags "-X 'github.com/akmikolas/mptp/internal/version.Version=0.3.0'"
//
// When no injection happens it keeps the value baked into the source tree.
var Version = "0.2.0"
