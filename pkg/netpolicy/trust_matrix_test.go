package netpolicy

import (
	"testing"

	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/netpolicy/trusttest"
)

// TestClassifyDecisionTable is the decision table of Classify over the
// shared job shapes (see trusttest). The step-1 characterisation of the old
// copies (commit "test: characterise every host-trust check") differs from
// it in three rows, each marked CORE-13 below.
func TestClassifyDecisionTable(t *testing.T) {
	user := Trust{Class: ClassUser}
	tenantBuild := Trust{Class: ClassBuild, TenantBuild: true, Build: true}
	system := Trust{Class: ClassSystem, System: true, HostTrusted: true}
	// CORE-69: the jobs that read the encrypted columns, and no other one.
	controller := Trust{Class: ClassSystem, System: true, HostTrusted: true, SecretsKey: true}
	want := map[string]Trust{
		"nil":                               user,
		"empty":                             user,
		"tenant web":                        user,
		"tenant app named builder, web":     user,
		"tenant app named builder, one-off": user,
		"tenant app claiming plugin meta":   user,
		"flynn-system-app=TRUE (malformed)": user,
		"flynn-system-app=1 (malformed)":    user,
		"flynn-system-app empty":            user,
		"partition System (wrong case)":     user,
		"tenant slugbuilder":                tenantBuild,
		"tenant dockerbuilder":              tenantBuild,
		// CORE-13: the host already gave the image builder the build
		// runtime; netpolicy's old build predicate said no.
		"image builder (builder/build.go)": {Class: ClassSystem, System: true, HostTrusted: true, ImageBuilder: true, Build: true},
		// The image builder rule needs flynn-system-app itself, as the
		// host's old copy did; the partition alone is system trust only.
		"app named builder on the system partition, no system meta": system,
		"system app web (controller)":                               controller,
		"system app worker (controller)":                            controller,
		"system app scheduler (controller)":                         system,
		"one-off in the controller app":                             system,
		"one-off in the controller app, type web":                   system,
		"tenant app named controller":                               user,
		"system app web (gitreceive)":                               system,
		"system partition, nil metadata":                            system,
		"system postgres engine":                                    {Class: ClassDatastore, System: true, Datastore: true},
		"datastore plugin one-off (maintenance)":                    {Class: ClassSystem, System: true, Datastore: true},
		"datastore plugin web API":                                  system,
		"engine of a plugin, own app":                               {Class: ClassDatastore, System: true, Datastore: true},
		"engine of a plugin, shared by all add-ons":                 {Class: ClassDatastore, System: true, Datastore: true},
		"one-off in the app of a plugin's engine":                   {Class: ClassSystem, System: true, Datastore: true},
		"web API of a plugin with its own engine":                   system,
		"tenant app with the name of a plugin's engine":             user,
		"tenant app that claims to be an engine":                    user,
		// CORE-13: a tenant build type is never system or host-trusted,
		// whatever marker it carries (it was host-trusted, and the AddJob
		// gate let it keep host network and host PID).
		"slugbuilder carrying the system marker (no producer today)": tenantBuild,
	}
	for _, tc := range trusttest.Cases() {
		w, ok := want[tc.Name]
		if !ok {
			t.Fatalf("no expectation for %q", tc.Name)
		}
		got := Classify(tc.Job)
		if got != w {
			t.Errorf("%s:\n got %+v\nwant %+v", tc.Name, got, w)
		}
		// The named helpers are views of Classify, never a second rule.
		if ClassifyJob(tc.Job) != got.Class || HostTrusted(tc.Job) != got.HostTrusted ||
			IsBuildJob(tc.Job) != got.Build || IsSystemJob(tc.Job) != got.System ||
			DatastoreAppJob(tc.Job) != got.Datastore || GetsSecretsKey(tc.Job) != got.SecretsKey {
			t.Errorf("%s: a helper disagrees with Classify %+v", tc.Name, got)
		}
	}
}

// A job of the controller that is not host-trusted gets no keys. The controller has no such
// job today.
func TestSecretsKeyNeedsHostTrust(t *testing.T) {
	job := &host.Job{Partition: "system", Metadata: map[string]string{
		"flynn-datastore": "true", "flynn-controller.app": "a", "flynn-controller.app_name": "controller",
		"flynn-controller.type": "worker", "flynn-controller.formation": "true"}}
	if got := Classify(job); got.HostTrusted || got.SecretsKey {
		t.Errorf("got %+v", got)
	}
}
