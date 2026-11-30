package netpolicy

import (
	"testing"

	"github.com/randy-girard/flynn/pkg/netpolicy/trusttest"
)

type trustRow struct {
	class        Class
	hostTrusted  bool
	build        bool // netpolicy's own build predicate
	system       bool
	datastoreApp bool
}

// TestTrustMatrixCharacterisation pins netpolicy's answers over the shared
// job shapes (CORE-13 step 1, written before the refactor).
func TestTrustMatrixCharacterisation(t *testing.T) {
	want := map[string]trustRow{
		"nil":                                                       {class: ClassUser},
		"empty":                                                     {class: ClassUser},
		"tenant web":                                                {class: ClassUser},
		"tenant app named builder, web":                             {class: ClassUser},
		"tenant app named builder, one-off":                         {class: ClassUser},
		"tenant app claiming plugin meta":                           {class: ClassUser},
		"flynn-system-app=TRUE (malformed)":                         {class: ClassUser},
		"flynn-system-app=1 (malformed)":                            {class: ClassUser},
		"flynn-system-app empty":                                    {class: ClassUser},
		"partition System (wrong case)":                             {class: ClassUser},
		"tenant slugbuilder":                                        {class: ClassBuild, build: true},
		"tenant dockerbuilder":                                      {class: ClassBuild, build: true},
		"image builder (builder/build.go)":                          {class: ClassSystem, hostTrusted: true, system: true},
		"system app web (controller)":                               {class: ClassSystem, hostTrusted: true, system: true},
		"system partition, nil metadata":                            {class: ClassSystem, hostTrusted: true, system: true},
		"system postgres engine":                                    {class: ClassDatastore, system: true, datastoreApp: true},
		"datastore plugin one-off (maintenance)":                    {class: ClassSystem, system: true, datastoreApp: true},
		"datastore plugin web API":                                  {class: ClassSystem, hostTrusted: true, system: true},
		"app named builder on the system partition, no system meta": {class: ClassSystem, hostTrusted: true, system: true},
		// OLD: host-trusted although it is a tenant build class job.
		"slugbuilder carrying the system marker (no producer today)": {class: ClassBuild, hostTrusted: true, build: true, system: true},
	}
	for _, tc := range trusttest.Cases() {
		w, ok := want[tc.Name]
		if !ok {
			t.Fatalf("no expectation for %q", tc.Name)
		}
		got := trustRow{class: ClassifyJob(tc.Job), hostTrusted: HostTrusted(tc.Job), datastoreApp: DatastoreAppJob(tc.Job)}
		if tc.Job != nil {
			got.build = isBuildJob(tc.Job)
			got.system = isSystemJob(tc.Job)
		}
		if got != w {
			t.Errorf("%s: got %+v, want %+v", tc.Name, got, w)
		}
	}
}
