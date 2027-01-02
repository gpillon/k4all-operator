// Package version says which release of k4all-operator a binary is.
package version

import "strings"

// Version is the release tag the image was built from, such as v0.10.0. The
// Dockerfile sets it (-ldflags -X); it is empty in any other build.
var Version = ""

// Release is Version, or "" when the binary is of no release: a build by hand,
// or the image of a branch ("latest").
func Release() string {
	if Version == "latest" {
		return ""
	}
	return Version
}

// Same tells whether a and b name the same version, with or without the "v"
// in front.
func Same(a, b string) bool {
	return strings.TrimPrefix(a, "v") == strings.TrimPrefix(b, "v")
}
