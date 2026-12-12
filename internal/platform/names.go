package platform

import "github.com/shipafk/shipafk/internal/brand"

// ServiceName is the service identity on goos: the systemd unit (linux), the LaunchAgent
// label (darwin) or the Scheduled Task name (windows), all from the brand constants.
// Any other goos has no service and gets "".
func ServiceName(goos string) string {
	switch goos {
	case "linux":
		return brand.SystemdUnit
	case "darwin":
		return brand.LaunchAgentLabel
	case "windows":
		return brand.ScheduledTaskName
	}
	return ""
}
