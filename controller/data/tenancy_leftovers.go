package data

import ct "github.com/randy-girard/flynn/controller/types"

// accountHandleSQL is the handle of the account in column, or the account itself.
func accountHandleSQL(column string) string {
	return `COALESCE((SELECT handle FROM handles WHERE account = ` + column + `), ` + column + `, '')`
}

// serviceOwnersSQL are the names that an app must have to own the service in column: the
// service itself and each start of it that ends before a "-". See ct.ServiceOwnerNames.
func serviceOwnersSQL(column string) string {
	return `(SELECT left(` + column + `, i - 1) AS name FROM generate_series(2, length(` + column + `) + 1) i
		WHERE substr(` + column + ` || '-', i, 1) = '-')`
}

const differentAccountSQL = `lower(COALESCE(a.owner_account, '')) <> lower(COALESCE(o.owner_account, ''))`

// tenancyLeftoverQueries give the columns of ct.TenancyLeftover after its kind.
var tenancyLeftoverQueries = []struct{ kind, query string }{
	// CORE-30-F3. A transfer is a decision of somebody who may make it, also one to the
	// account that has the app already.
	{ct.TenancyAppOfNoAdmin, `
		SELECT a.name, ` + accountHandleSQL("a.owner_account") + `, '', u.handle, ''
		FROM apps a JOIN users u ON u.id = a.created_by
		WHERE a.deleted_at IS NULL AND a.meta->>'flynn-system-app' IS DISTINCT FROM 'true'
		  AND NOT u.cluster_admin AND a.owner_account <> '' AND lower(a.owner_account) <> 'user:' || u.id
		  AND NOT EXISTS (SELECT 1 FROM memberships m
		    WHERE m.user_id = u.id AND m.subject = a.owner_account AND m.role IN ('owner', 'admin'))
		  AND NOT EXISTS (SELECT 1 FROM account_collaborators ac
		    WHERE ac.user_id = u.id AND ac.account = a.owner_account AND ac.role = 'admin')
		  AND a.owner_account IS DISTINCT FROM (SELECT data->>'to' FROM core_audit
		    WHERE action = 'app.transfer' AND app_id = a.app_id ORDER BY id DESC LIMIT 1)
		ORDER BY a.name`},
	// From before NEW-246: see other_accounts_use_name.
	{ct.TenancySharedName, `
		SELECT a.name, ` + accountHandleSQL("a.owner_account") + `, a.name, o.name, ` + accountHandleSQL("o.owner_account") + `
		FROM apps a CROSS JOIN LATERAL ` + serviceOwnersSQL("a.name") + ` n JOIN apps o ON o.name = n.name AND o.app_id <> a.app_id
		WHERE a.deleted_at IS NULL AND a.meta->>'flynn-system-app' IS DISTINCT FROM 'true'
		  AND o.deleted_at IS NULL AND o.meta->>'flynn-system-app' IS DISTINCT FROM 'true'
		  AND ` + differentAccountSQL + `
		  AND (a.name = o.name || '-web' OR EXISTS (SELECT 1 FROM release_services s
		    WHERE s.app_id = o.app_id AND s.service >= a.name || '-' AND s.service < a.name || '.'))
		ORDER BY a.name, o.name`},
	// From before NEW-242, or made by a cluster admin. The app with the longest name owns
	// the service, also one of the system.
	{ct.TenancyForeignRoute, `
		SELECT a.name, ` + accountHandleSQL("a.owner_account") + `, r.typ || '/' || r.id || ' to ' || r.service, o.name, ` + accountHandleSQL("o.owner_account") + `
		FROM (SELECT 'http' AS typ, id, parent_ref, service FROM http_routes WHERE deleted_at IS NULL
		  UNION ALL SELECT 'tcp', id, parent_ref, service FROM tcp_routes WHERE deleted_at IS NULL) r
		JOIN apps a ON r.parent_ref = 'controller/apps/' || a.app_id
		CROSS JOIN LATERAL (SELECT o.* FROM ` + serviceOwnersSQL("r.service") + ` n JOIN apps o ON o.name = n.name
		  WHERE o.deleted_at IS NULL ORDER BY length(o.name) DESC LIMIT 1) o
		WHERE a.deleted_at IS NULL AND a.meta->>'flynn-system-app' IS DISTINCT FROM 'true'
		  AND o.meta->>'flynn-system-app' IS DISTINCT FROM 'true'
		  AND ` + differentAccountSQL + `
		ORDER BY a.name, r.service, r.id`},
	// CORE-39-F1: migration 97 gave the port to the oldest one. See migrateInstancePorts.
	{ct.TenancySharedPort, `
		SELECT COALESCE((SELECT string_agg(p.name, ', ' ORDER BY p.name) FROM app_resources ar JOIN apps p USING (app_id)
		    WHERE ar.resource_id = a.resource_id AND ar.deleted_at IS NULL AND p.deleted_at IS NULL), ''),
		  ` + accountHandleSQL("a.owner_account") + `, a.external_id || ' port ' || a.port, COALESCE(o.external_id, ''), ` + accountHandleSQL("o.owner_account") + `
		FROM (SELECT resource_id, external_id, owner_account, ` + instancePortFromEnvSQL + ` AS port
		  FROM resources WHERE deleted_at IS NULL AND instance_port IS NULL AND jsonb_typeof(env) = 'object') a
		LEFT JOIN resources o ON o.instance_port = a.port AND o.deleted_at IS NULL
		WHERE a.port IS NOT NULL
		ORDER BY a.port, a.external_id`},
}

// ListLeftovers lists what a controller refuses now, and an older one did not.
func (r *TenancyRepo) ListLeftovers() ([]*ct.TenancyLeftover, error) {
	out := []*ct.TenancyLeftover{}
	for _, q := range tenancyLeftoverQueries {
		rows, err := r.db.Query(q.query)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			l := &ct.TenancyLeftover{Kind: q.kind}
			if err := rows.Scan(&l.App, &l.Account, &l.Subject, &l.Other, &l.OtherAccount); err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, l)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}
