package types

import "sort"

// ServiceNames lists the discoverd names a release declares, in a stable
// order: ProcessType.Service and every port's host.Service.Name.
func (r *Release) ServiceNames() []string {
	if r == nil {
		return nil
	}
	types := make([]string, 0, len(r.Processes))
	for typ := range r.Processes {
		types = append(types, typ)
	}
	sort.Strings(types)
	seen := map[string]struct{}{}
	var out []string
	add := func(name string) {
		if name == "" {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	for _, typ := range types {
		proc := r.Processes[typ]
		add(proc.Service)
		for _, p := range proc.Ports {
			if p.Service != nil {
				add(p.Service.Name)
			}
		}
	}
	return out
}

// MaxAppName is the longest name an app can have.
const MaxAppName = 100

// ServiceOwnerNames lists the app names that may own a discoverd service,
// longest first. Flynn services are "<appName>" or "<appName>-<processType>",
// and app names themselves may contain hyphens. The first one that is an app
// owns the service. No app has a name longer than MaxAppName, so there are never
// more than that many.
func ServiceOwnerNames(service string) []string {
	if service == "" {
		return nil
	}
	var out []string
	if len(service) <= MaxAppName {
		out = append(out, service)
	}
	for i := min(len(service)-1, MaxAppName); i > 0; i-- {
		if service[i] == '-' {
			out = append(out, service[:i])
		}
	}
	return out
}
