package productioncheck

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
	host "github.com/randy-girard/flynn/host/types"
)

type appsAPI struct {
	APIError
	apps     []*ct.App
	releases map[string]*ct.Release
}

func (a appsAPI) Get(path string, out interface{}) error {
	if path != "/apps" || a.Err != nil {
		return a.Err
	}
	raw, err := json.Marshal(a.apps)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func (a appsAPI) GetAppRelease(id string) (*ct.Release, error) {
	if r := a.releases[id]; r != nil {
		return r, nil
	}
	return nil, ct.ErrNotFound
}

// NEW-92: a user app that is older than a plugin may have the name of the
// plugin's service. The controller then does not call the plugin.
func TestPluginServiceLine(t *testing.T) {
	plugin := map[string]string{"flynn-system-app": "true", "flynn-plugin": "true"}
	app := func(name string, meta map[string]string) *ct.App {
		return &ct.App{ID: "id-" + name, Name: name, Meta: meta}
	}
	api := appsAPI{
		apps: []*ct.App{
			app("pipeline-plugin", plugin), app("scheduler-plugin", plugin), app("discovery-plugin", plugin), app("new-plugin", plugin),
			app("discovery", map[string]string{"flynn-system-app": "true"}), app("shop", nil),
		},
		releases: map[string]*ct.Release{
			"id-pipeline-plugin":  {Processes: map[string]ct.ProcessType{"web": {Service: "pipeline"}}},
			"id-scheduler-plugin": {Processes: map[string]ct.ProcessType{"web": {Ports: []ct.Port{{Service: &host.Service{Name: "scheduler-api"}}}}}},
			"id-discovery-plugin": {Processes: map[string]ct.ProcessType{"web": {Service: "discovery"}}},
		},
	}
	rows := func() (out []Row) {
		addPluginServiceLine(func(r Row) { out = append(out, r) }, api)
		return out
	}
	if got := rows(); len(got) != 0 {
		t.Fatalf("no user app has a plugin's name: %+v", got)
	}

	// "scheduler" owns scheduler-api until a more specific app exists.
	api.apps = append(api.apps, app("pipeline", nil), app("scheduler", nil), app("github", nil))
	var got [][2]string
	for _, r := range rows() {
		if r.Check != "plugin-service" || r.Action == "" {
			t.Errorf("row %+v", r)
		}
		got = append(got, [2]string{r.Status, r.Detail})
	}
	want := [][2]string{
		{"fail", "app pipeline has the service name of pipeline-plugin (pipeline)"},
		{"fail", "app scheduler has the service name of scheduler-plugin (scheduler-api)"},
		{"warn", "app github has the name of a plugin that is not installed"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}

	inCheck := 0
	for _, r := range Collect(Config{API: api}) {
		if r.Check == "plugin-service" {
			inCheck++
		}
	}
	if inCheck != len(want) {
		t.Errorf("production:check has %d of %d rows", inCheck, len(want))
	}

	api.Err = errors.New("no route")
	if got := rows(); len(got) != 1 || got[0].Status != "fail" || got[0].Detail != "error=no route" {
		t.Errorf("unreadable: %+v", got)
	}
}
