// Package trusttest holds the job shapes that every host-trust check is
// tested over: netpolicy.Classify itself, the host's AddJob gate and
// container setup, the log mux and the controller's one-off memory quota.
// Each consumer's test walks Cases and compares its own answer with
// netpolicy.Classify, so a consumer that grows its own rule fails.
package trusttest

import host "github.com/randy-girard/flynn/host/types"

// Case is one job shape. Job is nil only for the "nil" case.
type Case struct {
	Name string
	Job  *host.Job
}

const appID = "6a1c4f0e-2a5b-4b8e-9d3c-1f2e3d4c5b6a"

// Cases returns fresh copies of every shape (callers may mutate them).
func Cases() []Case {
	return []Case{
		{"nil", nil},
		{"empty", &host.Job{}},
		{"tenant web", &host.Job{Partition: "user", Metadata: map[string]string{
			"flynn-controller.app": appID, "flynn-controller.app_name": "myapp", "flynn-controller.type": "web", "flynn-controller.formation": "true"}}},
		{"tenant app named builder, web", &host.Job{Partition: "user", Metadata: map[string]string{
			"flynn-controller.app": appID, "flynn-controller.app_name": "builder", "flynn-controller.type": "web", "flynn-controller.formation": "true"}}},
		{"tenant app named builder, one-off", &host.Job{Partition: "user", Metadata: map[string]string{
			"flynn-controller.app": appID, "flynn-controller.app_name": "builder", "flynn-controller.type": "runner"}}},
		{"tenant app claiming plugin meta", &host.Job{Partition: "user", Metadata: map[string]string{
			"flynn-controller.app": appID, "flynn-controller.app_name": "dashboard", "flynn-controller.type": "web", "flynn-plugin": "true"}}},
		{"flynn-system-app=TRUE (malformed)", &host.Job{Metadata: map[string]string{
			"flynn-system-app": "TRUE", "flynn-controller.app_name": "myapp", "flynn-controller.type": "web"}}},
		{"flynn-system-app=1 (malformed)", &host.Job{Metadata: map[string]string{
			"flynn-system-app": "1", "flynn-controller.app_name": "myapp", "flynn-controller.type": "web"}}},
		{"flynn-system-app empty", &host.Job{Metadata: map[string]string{
			"flynn-system-app": "", "flynn-controller.app_name": "myapp", "flynn-controller.type": "web"}}},
		{"partition System (wrong case)", &host.Job{Partition: "System", Metadata: map[string]string{
			"flynn-controller.app_name": "myapp", "flynn-controller.type": "web"}}},
		{"tenant slugbuilder", &host.Job{Partition: "background", Metadata: map[string]string{
			"flynn-controller.app": appID, "flynn-controller.app_name": "myapp", "flynn-controller.type": "slugbuilder"}}},
		{"tenant dockerbuilder", &host.Job{Partition: "background", Metadata: map[string]string{
			"flynn-controller.app": appID, "flynn-controller.app_name": "myapp", "flynn-controller.type": "dockerbuilder"}}},
		{"image builder (builder/build.go)", &host.Job{Metadata: map[string]string{
			"flynn-system-app": "true", "flynn-controller.app_name": "builder", "flynn-controller.type": "ubuntu-noble"}}},
		{"app named builder on the system partition, no system meta", &host.Job{Partition: "system", Metadata: map[string]string{
			"flynn-controller.app_name": "builder", "flynn-controller.type": "ubuntu-noble"}}},
		{"system app web (controller)", &host.Job{Partition: "system", Metadata: map[string]string{
			"flynn-system-app": "true", "flynn-controller.app": appID, "flynn-controller.app_name": "controller", "flynn-controller.type": "web", "flynn-controller.formation": "true"}}},
		{"system app worker (controller)", &host.Job{Partition: "system", Metadata: map[string]string{
			"flynn-system-app": "true", "flynn-controller.app": appID, "flynn-controller.app_name": "controller", "flynn-controller.type": "worker", "flynn-controller.formation": "true"}}},
		{"system app scheduler (controller)", &host.Job{Partition: "system", Metadata: map[string]string{
			"flynn-system-app": "true", "flynn-controller.app": appID, "flynn-controller.app_name": "controller", "flynn-controller.type": "scheduler", "flynn-controller.formation": "true"}}},
		{"one-off in the controller app", &host.Job{Partition: "system", Metadata: map[string]string{
			"flynn-system-app": "true", "flynn-controller.app": appID, "flynn-controller.app_name": "controller", "flynn-controller.type": "runner"}}},
		{"one-off in the controller app, type web", &host.Job{Partition: "system", Metadata: map[string]string{
			"flynn-system-app": "true", "flynn-controller.app": appID, "flynn-controller.app_name": "controller", "flynn-controller.type": "web"}}},
		{"tenant app named controller", &host.Job{Partition: "user", Metadata: map[string]string{
			"flynn-controller.app": appID, "flynn-controller.app_name": "controller", "flynn-controller.type": "web", "flynn-controller.formation": "true"}}},
		{"system app web (gitreceive)", &host.Job{Partition: "system", Metadata: map[string]string{
			"flynn-system-app": "true", "flynn-controller.app": appID, "flynn-controller.app_name": "gitreceive", "flynn-controller.type": "web", "flynn-controller.formation": "true"}}},
		{"system partition, nil metadata", &host.Job{Partition: "system"}},
		{"system postgres engine", &host.Job{Partition: "system", Metadata: map[string]string{
			"flynn-system-app": "true", "flynn-controller.app": appID, "flynn-controller.app_name": "postgres", "flynn-controller.type": "postgres", "flynn-controller.formation": "true"}}},
		{"datastore plugin one-off (maintenance)", &host.Job{Partition: "system", Metadata: map[string]string{
			"flynn-system-app": "true", "flynn-datastore": "true", "flynn-plugin": "true", "flynn-controller.app": appID, "flynn-controller.app_name": "redis", "flynn-controller.type": "maintenance"}}},
		{"datastore plugin web API", &host.Job{Partition: "system", Metadata: map[string]string{
			"flynn-system-app": "true", "flynn-datastore": "true", "flynn-plugin": "true", "flynn-controller.app": appID, "flynn-controller.app_name": "redis", "flynn-controller.type": "web", "flynn-controller.formation": "true"}}},
		{"engine of a plugin, own app", &host.Job{Partition: "system", Metadata: map[string]string{
			"flynn-system-app": "true", "flynn-datastore": "true", "flynn-controller.app": appID, "flynn-controller.app_name": "frobdb-harbor-48291", "flynn-controller.type": "frobdb", "flynn-controller.formation": "true"}}},
		{"engine of a plugin, shared by all add-ons", &host.Job{Partition: "system", Metadata: map[string]string{
			"flynn-system-app": "true", "flynn-datastore": "true", "flynn-plugin": "true", "flynn-controller.app": appID, "flynn-controller.app_name": "frobdb", "flynn-controller.type": "frobdb", "flynn-controller.formation": "true"}}},
		{"one-off in the app of a plugin's engine", &host.Job{Partition: "system", Metadata: map[string]string{
			"flynn-system-app": "true", "flynn-datastore": "true", "flynn-controller.app": appID, "flynn-controller.app_name": "frobdb-harbor-48291", "flynn-controller.type": "maintenance"}}},
		{"web API of a plugin with its own engine", &host.Job{Partition: "system", Metadata: map[string]string{
			"flynn-system-app": "true", "flynn-datastore": "true", "flynn-plugin": "true", "flynn-controller.app": appID, "flynn-controller.app_name": "frobdb", "flynn-controller.type": "web", "flynn-controller.formation": "true"}}},
		{"tenant app with the name of a plugin's engine", &host.Job{Partition: "user", Metadata: map[string]string{
			"flynn-controller.app": appID, "flynn-controller.app_name": "frobdb-harbor-48291", "flynn-controller.type": "frobdb", "flynn-controller.formation": "true"}}},
		{"tenant app that claims to be an engine", &host.Job{Partition: "user", Metadata: map[string]string{
			"flynn-datastore": "true", "flynn-controller.app": appID, "flynn-controller.app_name": "frobdb-harbor-48291", "flynn-controller.type": "frobdb", "flynn-controller.formation": "true"}}},
		{"slugbuilder carrying the system marker (no producer today)", &host.Job{Partition: "system", Metadata: map[string]string{
			"flynn-system-app": "true", "flynn-controller.app": appID, "flynn-controller.app_name": "dashboard", "flynn-controller.type": "slugbuilder"}}},
	}
}
