package hosted

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
)

// PackageState is the state of one system package of the owner.
type PackageState string

// The package states of server.packages.get. The image reports only installed and failed.
const (
	PackageInstalled PackageState = "installed"
	PackageFailed    PackageState = "failed"
	PackagePending   PackageState = "pending"
	PackageRemoving  PackageState = "removing"
)

// MaxPackages is the longest list of packages.
const MaxPackages = 50

// The files of the server image: the daemon writes the list, the image the state.
const (
	PackageListFile  = "/data/packages/list"
	PackageStateFile = "/run/packages/state.json"
)

// maxPackageFile bounds what is read of either file.
const maxPackageFile = 64 << 10

var packageName = regexp.MustCompile(`^[a-z0-9][a-z0-9.+-]{1,62}$`)

var (
	errTooManyPackages = &rpc.Error{Code: -32000, DataCode: "invalid_argument", Message: "A server takes at most 50 packages."}
	errPackageName     = &rpc.Error{Code: -32000, DataCode: "invalid_argument", Message: "This is not a package name."}
	errPackageTwice    = &rpc.Error{Code: -32000, DataCode: "invalid_argument", Message: "A package is on the list twice."}

	errNotPlainFile = errors.New("hosted: not a plain file")
	errFileTooLong  = errors.New("hosted: the file is too long")
)

// Package is one package of the answer of server.packages.get.
type Package struct {
	Name  string       `json:"name"`
	State PackageState `json:"state"`
}

// Packages is the answer of server.packages.get and server.packages.set.
type Packages struct {
	Packages      []Package `json:"packages"`
	RestartNeeded bool      `json:"restart_needed"`
}

// SetPackages is the params of server.packages.set.
type SetPackages struct {
	Packages []string `json:"packages"`
}

// ImageState is the file the server image writes at each start about the owner's packages.
type ImageState struct {
	Packages map[string]PackageState `json:"packages"`
}

// PackageFiles are the two files of the owner's packages. Neither is read through a
// symbolic link.
type PackageFiles struct {
	List  string
	State string
}

// Get joins the list with what the image reported. A missing file is empty. With a state
// file that cannot be used, every package of the list is pending.
func (f PackageFiles) Get() (Packages, error) {
	names, err := f.list()
	if err != nil {
		return Packages{}, err
	}
	state := f.state()
	res := Packages{Packages: []Package{}}
	listed := map[string]bool{}
	for _, name := range names {
		listed[name] = true
		st, ok := state[name]
		if !ok {
			st, res.RestartNeeded = PackagePending, true
		}
		res.Packages = append(res.Packages, Package{name, st})
	}
	for name, st := range state {
		if !listed[name] && st == PackageInstalled && packageName.MatchString(name) {
			res.Packages = append(res.Packages, Package{name, PackageRemoving})
			res.RestartNeeded = true
		}
	}
	slices.SortFunc(res.Packages, func(a, b Package) int { return strings.Compare(a.Name, b.Name) })
	return res, nil
}

// Set replaces the whole list and answers like Get. A refused list changes nothing.
// Nothing is installed: the image does that at its next start.
func (f PackageFiles) Set(names []string) (Packages, error) {
	if len(names) > MaxPackages {
		return Packages{}, errTooManyPackages
	}
	sorted := slices.Sorted(slices.Values(names))
	for i, name := range sorted {
		if !packageName.MatchString(name) {
			return Packages{}, errPackageName
		}
		if i > 0 && sorted[i-1] == name {
			return Packages{}, errPackageTwice
		}
	}
	var b strings.Builder
	for _, name := range sorted {
		b.WriteString(name + "\n")
	}
	if err := replaceFile(f.List, b.String()); err != nil {
		return Packages{}, err
	}
	return f.Get()
}

// list is the valid names of the list file. A symbolic link or anything else that is not a
// plain file counts as missing.
func (f PackageFiles) list() ([]string, error) {
	b, err := readPlain(f.List)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errNotPlainFile) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for line := range strings.SplitSeq(string(b), "\n") {
		if name := strings.TrimSpace(line); packageName.MatchString(name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	names = slices.Compact(names)
	return names[:min(len(names), MaxPackages)], nil
}

// state is what the image reported, empty when the file is missing or damaged.
func (f PackageFiles) state() map[string]PackageState {
	b, err := readPlain(f.State)
	if err != nil {
		return nil
	}
	var s ImageState
	if json.Unmarshal(b, &s) != nil {
		return nil
	}
	for _, st := range s.Packages {
		if st != PackageInstalled && st != PackageFailed {
			return nil
		}
	}
	return s.Packages
}

// readPlain reads the plain file at path, never through a symbolic link: what was opened
// must be what stood at path.
func readPlain(path string) ([]byte, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, errNotPlainFile
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(before, opened) {
		return nil, errNotPlainFile
	}
	b, err := io.ReadAll(io.LimitReader(file, maxPackageFile+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxPackageFile {
		return nil, errFileTooLong
	}
	return b, nil
}

// replaceFile writes content to a new file beside path and renames it over path, so a
// reader sees the old list or the new one, and a link at path is replaced, not followed.
func replaceFile(path, content string) (err error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".list-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = file.Close()
			_ = os.Remove(file.Name())
		}
	}()
	if _, err := file.WriteString(content); err != nil {
		return err
	}
	// The image reads the list as another user.
	if err := file.Chmod(0o644); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

// Unavailable is the handler of a hosted method that cannot be served: the error of a
// feature that is turned off.
func Unavailable() rpc.Handler {
	// An empty set has every switch off, so Wrap answers without a handler.
	return feature.New(nil, nil).Wrap(feature.Key(""), nil)
}
