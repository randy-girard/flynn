package plugin

import (
	"fmt"
	"strings"

	"github.com/randy-girard/flynn/pkg/plugin/dashblock"
)

// DashboardResource is the dashboard.resource block of a manifest.
type DashboardResource = dashblock.Resource

// checkDashboardResource checks the block, and the names that the dashboard takes
// for it from the rest of the manifest: the plugin's name, the title of the card
// and addon. The dashboard ignores a block that is not valid, and only its log
// says so. So the install says it.
func checkDashboardResource(r *DashboardResource, name, title string, addon *AddonSpec) error {
	if r == nil {
		return nil
	}
	if addon == nil || addon.Env == nil || addon.Env.Prefix == "" {
		return fmt.Errorf("%s: dashboard.resource needs addon.env.prefix", ManifestName)
	}
	if err := r.Check(dashblock.Names{
		Name: strings.ToLower(strings.TrimSpace(name)), Title: title,
		Type: addon.Type, Provider: addon.Provider, Aliases: addon.Aliases,
		Prefix: addon.Env.Prefix, Conventional: addon.Env.Conventional,
	}); err != nil {
		return fmt.Errorf("%s: %w", ManifestName, err)
	}
	return nil
}
