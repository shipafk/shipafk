package hosted

import (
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

// Unavailable is the handler of a hosted method that cannot be served: the error of a
// feature that is turned off.
func Unavailable() rpc.Handler {
	// An empty set has every switch off, so Wrap answers without a handler.
	return feature.New(nil, nil).Wrap(feature.Key(""), nil)
}
