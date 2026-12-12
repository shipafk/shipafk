package platform

import (
	"errors"
	"fmt"
	"strings"

	"github.com/shipafk/shipafk/internal/brand"
)

// ErrSocketPathTooLong is returned when a unix socket path does not fit sockaddr_un.
var ErrSocketPathTooLong = errors.New("platform: socket path too long")

// Layout is where the daemon keeps its files (SPEC 3.6, 5.3) for one OS.
type Layout struct {
	Data   string // data directory
	Config string // Data/config.json
	DB     string // Data/<brand.DatabaseFile>
	Keys   string // Data/keys
	Run    string // Data/run
	Logs   string // Data/logs
	Log    string // Data/logs/<brand.LogFile>
	Ctl    string // Run/ctl.sock, or the per-user named pipe on Windows
	Hook   string // Run/hook.sock, or the per-user named pipe on Windows
}

// Paths computes the layout for goos from the given environment lookup and home directory,
// with the separator of goos, whatever the host is.
func Paths(goos string, env func(string) string, home string) Layout {
	sep := "/"
	var base string
	switch goos {
	case "windows":
		sep = `\`
		base = env("LOCALAPPDATA")
		if base == "" {
			base = home + `\AppData\Local`
		}
	case "darwin":
		base = home + "/Library/Application Support"
	default:
		base = env("XDG_DATA_HOME")
		if base == "" {
			base = home + "/.local/share"
		}
	}
	data := strings.TrimRight(base, sep) + sep + brand.DataDir
	l := Layout{
		Data:   data,
		Config: data + sep + "config.json",
		DB:     data + sep + brand.DatabaseFile,
		Keys:   data + sep + "keys",
		Run:    data + sep + "run",
		Logs:   data + sep + "logs",
	}
	l.Log = l.Logs + sep + brand.LogFile
	if goos == "windows" {
		user := env("USERNAME")
		if user == "" {
			user = home[strings.LastIndexAny(home, `\/`)+1:]
		}
		user = strings.NewReplacer(`\`, "_", "/", "_").Replace(user)
		suffix := ""
		if user != "" {
			suffix = "-" + user
		}
		l.Ctl, l.Hook = brand.CtlPipe+suffix, brand.HookPipe+suffix
		return l
	}
	l.Ctl, l.Hook = l.Run+sep+"ctl.sock", l.Run+sep+"hook.sock"
	return l
}

// CheckSocketPath returns ErrSocketPathTooLong when path cannot be bound as a unix socket
// on goos (macOS holds 103 bytes, Linux 107; Windows named pipes have no such limit).
func CheckSocketPath(goos, path string) error {
	limit := map[string]int{"darwin": 103, "linux": 107}[goos]
	if limit > 0 && len(path) > limit {
		return fmt.Errorf("%w: %d bytes, the limit on %s is %d: %q", ErrSocketPathTooLong, len(path), goos, limit, path)
	}
	return nil
}
