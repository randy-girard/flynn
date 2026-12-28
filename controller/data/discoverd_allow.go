package data

import (
	"fmt"
	"slices"
	"strings"

	"github.com/randy-girard/flynn/pkg/netpolicy"
	"github.com/randy-girard/flynn/pkg/pgappliance"
)

// discoverdServices is what the jobs of one app may resolve through discoverd
// DNS: the arguments of netpolicy.StampDiscoverdAllow. allow is only nil with unreadable,
// which says why the env of an add-on cannot be read (see marker).
type discoverdServices struct {
	allow, engines []string
	unreadable     string
}

// listDiscoverdServices reads the add-ons of the apps. Resource rows are written
// by a provider or the cluster key, so a tenant's release env cannot add a
// datastore here. A name that Flynn has no form for is one of the engines only
// when the app of this name is marked as a datastore of the system. The
// controller removes both marks from what a tenant sends (reservedAppMetaKey).
// One query covers every app, and a second one every such name.
func listDiscoverdServices(q rowsQuerier, appIDs []string, mark bool) (map[string]discoverdServices, error) {
	out := make(map[string]discoverdServices, len(appIDs))
	if len(appIDs) == 0 {
		return out, nil
	}
	attached := make(map[string][]netpolicy.AttachedResource, len(appIDs))
	rows, err := q.Query("resource_env_list_by_apps", fmt.Sprintf("{%s}", strings.Join(appIDs, ",")))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	secrets := newSecretReader(q, mark)
	unreadable := map[string]string{}
	for rows.Next() {
		var appID, resourceID, provider, url string
		var env []byte
		var r netpolicy.AttachedResource
		if err := rows.Scan(&appID, &resourceID, &env, &provider, &url); err != nil {
			return nil, err
		}
		if err := secrets.openJSON(secretResourceEnv, resourceID, env, &r.Env); err != nil {
			return nil, err
		}
		if reason := secrets.unreadable(); reason != "" {
			unreadable[appID] = reason
			continue
		}
		r.PlatformPostgres = provider == "postgres" || pgappliance.IsPlatformApplianceURL(url)
		attached[appID] = append(attached[appID], r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close() // q can be one connection
	var names []string
	for _, id := range appIDs {
		if reason := unreadable[id]; reason != "" {
			out[id] = discoverdServices{unreadable: reason}
			continue
		}
		var svc discoverdServices
		svc.allow, svc.engines = netpolicy.AttachedServices(attached[id])
		names = append(names, svc.engines...)
		out[id] = svc
	}
	if len(names) == 0 {
		return out, nil
	}
	isEngine, err := listEngineApps(q, names)
	if err != nil {
		return nil, err
	}
	for id, svc := range out {
		svc.engines = slices.DeleteFunc(svc.engines, func(name string) bool { return !isEngine[name] })
		out[id] = svc
	}
	return out, nil
}

// listEngineApps is which of names are the names of engine apps. Each one is a
// DNS label (netpolicy.AttachedServices), so none can end the array.
func listEngineApps(q rowsQuerier, names []string) (map[string]bool, error) {
	rows, err := q.Query("app_list_engine_names", fmt.Sprintf("{%s}", strings.Join(names, ",")))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out[name] = true
	}
	return out, rows.Err()
}

// DiscoverdServices is what a job of the app may resolve through discoverd DNS:
// the arguments of netpolicy.StampDiscoverdAllow.
func (rr *ResourceRepo) DiscoverdServices(appID string) (allow, engines []string, err error) {
	list, err := listDiscoverdServices(rr.db, []string{appID}, false)
	return list[appID].allow, list[appID].engines, err
}
