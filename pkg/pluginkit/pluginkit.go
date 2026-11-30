// Package pluginkit holds the plugin API code the datastore plugins (redis,
// postgres, mysql, mongodb, kafka, clickhouse) used to copy into their own
// repos (REF-PLUGINKIT): maintenance target selection, moving a replacement
// instance app onto the resource name (adopt), the instance topology log
// lines, and the attached-env guard. Plugins pin Flynn and import it;
// pkg/plugincheck fails a plugin's unit tests when a copy comes back.
package pluginkit

import (
	"fmt"
	"os"
	"sort"
	"strings"
)

// MaintenanceAuto reports the MAINTENANCE_AUTO switch: upgrade resource
// containers when the plugin API starts. Unset keeps running instances on
// their current release until `flynn-host <plugin>:maintenance`.
func MaintenanceAuto() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("MAINTENANCE_AUTO"))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// ParseMaintenanceTargets accepts --all (or "all") or a comma-separated
// instance list. An empty selection is an error so a bare command cannot
// roll every instance.
func ParseMaintenanceTargets(all bool, raw string) (only map[string]struct{}, everything bool, err error) {
	raw = strings.TrimSpace(raw)
	if all || strings.EqualFold(raw, "all") {
		return nil, true, nil
	}
	only = map[string]struct{}{}
	for _, part := range strings.Split(raw, ",") {
		if name := strings.TrimSpace(part); name != "" {
			only[name] = struct{}{}
		}
	}
	if len(only) == 0 {
		return nil, false, fmt.Errorf("pass --all or a comma-separated list of instance names")
	}
	return only, false, nil
}

// MaintenanceSelected reports whether any of names is in only; a nil only
// selects everything.
func MaintenanceSelected(only map[string]struct{}, names ...string) bool {
	if only == nil {
		return true
	}
	for _, name := range names {
		if name = strings.TrimSpace(name); name == "" {
			continue
		}
		if _, ok := only[name]; ok {
			return true
		}
	}
	return false
}

// MaintenanceMissing lists the requested names that were not seen, sorted.
func MaintenanceMissing(only, seen map[string]struct{}) []string {
	if len(only) == 0 {
		return nil
	}
	var missing []string
	for name := range only {
		if _, ok := seen[name]; !ok {
			missing = append(missing, name+": not a running instance")
		}
	}
	sort.Strings(missing)
	return missing
}
