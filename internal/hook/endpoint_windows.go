package hook

import (
	"fmt"
	"strings"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform"
)

// checkEndpoint accepts only the per-user hook pipe (brand.HookPipe plus "-<user>", see
// platform.Paths); the owner-only ACL is set by the platform named-pipe Local.
func checkEndpoint(l platform.Layout) (string, error) {
	if !strings.HasPrefix(l.Hook, brand.HookPipe+"-") || strings.ContainsAny(l.Hook[len(brand.HookPipe)+1:], `\/`) {
		return "", fmt.Errorf("hook: %q is not the per-user hook pipe", l.Hook)
	}
	return l.Hook, nil
}
