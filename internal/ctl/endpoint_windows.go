package ctl

import (
	"fmt"
	"strings"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform"
)

// checkEndpoint accepts only the per-user control pipe (brand.CtlPipe plus "-<user>", see
// platform.Paths); the owner-only ACL is set by the platform named-pipe Local.
func checkEndpoint(l platform.Layout) (string, error) {
	if !strings.HasPrefix(l.Ctl, brand.CtlPipe+"-") || strings.ContainsAny(l.Ctl[len(brand.CtlPipe)+1:], `\/`) {
		return "", fmt.Errorf("ctl: %q is not the per-user control pipe", l.Ctl)
	}
	return l.Ctl, nil
}
