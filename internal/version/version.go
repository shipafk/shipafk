// Package version holds the build version shared by the daemon and the CLI.
package version

// Version is the release version. A release build stamps it with
// -ldflags "-X <import path of this package>.Version=<version>"; a build without the flag
// reports this development default.
var Version = "0.0.0-dev"
