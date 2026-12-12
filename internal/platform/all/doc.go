// Package all is the one place that imports the OS packages (internal/platform/linux,
// darwin and windows), each from a GOOS-suffixed file, so that blank-importing it from
// cmd/daemon and cmd/cli registers the running OS's service manager, master key provider
// and local channel. The platform root package never imports them: they import it.
package all
