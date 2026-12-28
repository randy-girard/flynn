package authz

import "testing"

func TestHasAppPermissionGranular(t *testing.T) {
	if !HasAppPermission([]string{PermAppLogsRead}, PermAppLogsRead) {
		t.Fatal("logs:read should cover logs:read")
	}
	if HasAppPermission([]string{PermAppLogsRead}, PermAppScaleRead) {
		t.Fatal("logs:read must not cover scale:read")
	}
	if !HasAppPermission([]string{PermAppScaleWrite}, PermAppScaleRead) {
		t.Fatal("scale:write implies scale:read")
	}
	if HasAppPermission([]string{PermAppWrite}, PermAppTeamWrite) {
		t.Fatal("manage must not cover team:write")
	}
	if !HasAppPermission([]string{PermAppAdmin}, PermAppTeamWrite) {
		t.Fatal("admin covers team:write")
	}
	if !CanCreateRelease([]string{PermAppEnvWrite}) {
		t.Fatal("env:write may POST /releases")
	}
	if CanCreateRelease([]string{PermAppScaleWrite}) {
		t.Fatal("scale:write must not POST /releases")
	}
	if CanCreateRelease([]string{PermAppDeploy}) {
		t.Fatal("deploy must not POST /releases")
	}
	if !CanCreateRelease([]string{PermAppWrite}) {
		t.Fatal("manage (app:write) may POST /releases")
	}
	if !CanCreateRelease([]string{PermAppAdmin}) {
		t.Fatal("admin may POST /releases")
	}
	view := ExpandedAppPermissions([]string{PermAppRead})
	if len(view) < 2 || !HasAppPermission(view, PermAppLogsRead) || HasAppPermission(view, PermAppDeploy) {
		t.Fatalf("view expansion=%v", view)
	}
}

// CORE-90: the dashboard, the enterprise plugin and stored tokens have lists of fine grants from
// before app:sinks:write. Such a list was app:write, and stays that.
func TestAnOldListStaysAppWrite(t *testing.T) {
	old := []string{
		PermAppDeploy, PermAppScaleWrite, PermAppEnvWrite, PermAppAlertsWrite, PermAppJobsRun,
		PermAppJobsStop, PermAppSchedulerWrite, PermAppRoutesWrite, PermAppResourcesWrite,
		PermAppGitHubWrite, PermAppDelete,
	}
	if !HasAppPermission(old, PermAppWrite) || HasAppPermission(old, PermAppAdmin) {
		t.Error("the list of Manage is no app:write any more")
	}
	if HasAppPermission(old, PermAppSinksWrite) {
		t.Error("an old list gives the log sinks, which nobody chose")
	}
	if !HasAppPermission(append(old, PermAppTeamWrite), PermAppAdmin) {
		t.Error("the list of Admin is no app:admin any more")
	}
	for i := range old {
		if HasAppPermission(append(append([]string{}, old[:i]...), old[i+1:]...), PermAppWrite) {
			t.Errorf("app:write without %s", old[i])
		}
	}
	for role, want := range map[string]bool{"view": false, "deploy": false, "manage": true, "admin": true} {
		r, _ := DefaultRoleByID(role)
		if got := HasAppPermission(r.Permissions, PermAppSinksWrite); got != want {
			t.Errorf("%s has the log sinks: %v, want %v", role, got, want)
		}
	}
	if !HasAppPermission([]string{PermAppSinksWrite}, PermAppLogsRead) || HasAppPermission([]string{PermAppSinksWrite}, PermAppEnvRead) {
		t.Error("app:sinks:write must give the log and not the env")
	}
}
