package doctor

import (
	"fmt"
	"os"
	"strings"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform"
)

// startCommand is the command that starts the per-user service on goos.
func startCommand(goos string) string {
	switch name := platform.ServiceName(goos); goos {
	case "linux":
		return "systemctl --user start " + name
	case "darwin":
		return fmt.Sprintf("launchctl kickstart gui/%d/%s", os.Getuid(), name)
	case "windows":
		return "schtasks /Run /TN " + name
	}
	return brand.DaemonBinary
}

// statusCommand is the command that shows the service state on goos.
func statusCommand(goos string) string {
	switch name := platform.ServiceName(goos); goos {
	case "linux":
		return "systemctl --user status " + name
	case "darwin":
		return fmt.Sprintf("launchctl print gui/%d/%s", os.Getuid(), name)
	case "windows":
		return "schtasks /Query /TN " + name
	}
	return brand.CLIBinary + " status"
}

// clockCommand turns on network time on goos.
func clockCommand(goos string) string {
	switch goos {
	case "linux":
		return "sudo timedatectl set-ntp true"
	case "darwin":
		return "sudo systemsetup -setusingnetworktime on"
	case "windows":
		return "w32tm /resync (from an elevated prompt, after turning on Set time automatically in Settings)"
	}
	return "turn on automatic time synchronisation in the operating system"
}

// gitCommand is the one command that installs git, or upgrades it to a version that is new
// enough, on goos. On Linux the package manager is chosen from os-release (ID and ID_LIKE);
// the distribution packages of Ubuntu LTS and Debian stable are older than the required
// version, so those two commands add the source that carries a current git.
func gitCommand(env Env) string {
	switch env.GOOS {
	case "darwin":
		return "brew install git"
	case "windows":
		return "winget install --id Git.Git -e --source winget"
	case "linux":
		ids := osReleaseIDs(env)
		has := func(id string) bool {
			for _, x := range ids {
				if x == id {
					return true
				}
			}
			return false
		}
		switch {
		case has("ubuntu"):
			return "sudo add-apt-repository -y ppa:git-core/ppa && sudo apt update && sudo apt install -y git"
		case has("debian"):
			return `. /etc/os-release && echo "deb http://deb.debian.org/debian ${VERSION_CODENAME}-backports main" | sudo tee /etc/apt/sources.list.d/backports.list && sudo apt update && sudo apt install -y -t ${VERSION_CODENAME}-backports git`
		case has("fedora"), has("rhel"), has("centos"):
			return "sudo dnf install -y git"
		}
	}
	return "install git 2.40 or newer with your package manager (downloads: https://git-scm.com/downloads)"
}

// osReleaseIDs is ID followed by the ID_LIKE words of os-release, lower case; empty when
// the file cannot be read.
func osReleaseIDs(env Env) []string {
	for _, p := range []string{"/etc/os-release", "/usr/lib/os-release"} {
		b, err := env.ReadFile(p)
		if err != nil {
			continue
		}
		var id, like string
		for _, line := range strings.Split(string(b), "\n") {
			k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
			if !ok {
				continue
			}
			v = strings.ToLower(strings.Trim(v, `"'`))
			switch k {
			case "ID":
				id = v
			case "ID_LIKE":
				like = v
			}
		}
		return append([]string{id}, strings.Fields(like)...)
	}
	return nil
}

// shq quotes a path for a POSIX shell, so a fix can be pasted whatever the path holds.
func shq(path string) string { return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'" }
