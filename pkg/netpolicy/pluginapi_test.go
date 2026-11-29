package netpolicy

import (
	"testing"

	host "github.com/randy-girard/flynn/host/types"
)

// NEW-44: a plugin CLI job the controller started with a per-job token is a
// user job that may also resolve the controller, which proxies its plugin
// API calls. Nothing else changes for it.
func TestOverlayInstanceMetaMarksPluginAPIJobs(t *testing.T) {
	job := &host.Job{ID: "node1-p", Metadata: map[string]string{
		"flynn-controller.app_name": "shop",
		"flynn-controller.type":     "runner",
		MetaJobPluginAPI:            "plugin-app-id",
		MetaJobDiscoverdAllow:       "redis-lagoon-59415",
	}}
	if !PluginAPIJob(job) || ClassifyJob(job) != ClassUser {
		t.Fatalf("plugin api job class %v", ClassifyJob(job))
	}
	meta := OverlayInstanceMeta(job)
	if meta["class"] != "user" || meta[MetaPluginAPI] != "true" || meta[MetaDiscoverdAllow] != "redis-lagoon-59415" {
		t.Fatalf("meta = %v", meta)
	}
	plain := OverlayInstanceMeta(&host.Job{ID: "node1-u", Metadata: map[string]string{"flynn-controller.app_name": "shop", "flynn-controller.type": "runner"}})
	if _, ok := plain[MetaPluginAPI]; ok || PluginAPIInstance(plain) {
		t.Fatalf("plain user job marked: %v", plain)
	}
	sys := OverlayInstanceMeta(&host.Job{ID: "node1-s", Partition: "system", Metadata: map[string]string{MetaJobPluginAPI: "x"}})
	if _, ok := sys[MetaPluginAPI]; ok {
		t.Fatalf("system job marked: %v", sys)
	}
}

func TestPluginAPIMayResolveOnlyTheController(t *testing.T) {
	meta := map[string]string{MetaPluginAPI: "true"}
	if !PluginAPIMayResolve(meta, false, "controller") {
		t.Fatal("plugin api job cannot resolve the controller")
	}
	for _, tc := range []struct {
		meta    map[string]string
		leader  bool
		service string
	}{
		{meta, true, "controller"},
		{meta, false, "redis-plugin"},
		{meta, false, "blobstore"},
		{meta, false, "discoverd"},
		{map[string]string{}, false, "controller"},
		{map[string]string{MetaPluginAPI: "false"}, false, "controller"},
	} {
		if PluginAPIMayResolve(tc.meta, tc.leader, tc.service) {
			t.Errorf("%v leader=%v %s resolves", tc.meta, tc.leader, tc.service)
		}
	}
}
