package main

import (
	"errors"

	"github.com/randy-girard/flynn/controller/client"
	"github.com/randy-girard/flynn/pkg/pluginkit"
	"github.com/randy-girard/flynn/pkg/resname"
)

// rejectLockedSet blocks env:set and env:unset of keys currently injected by a
// resource attachment (pluginkit.RejectAttachedEnvChange, the rule the
// datastore plugins' env-set check uses too). After the resource is removed
// those keys are gone, so a later env:set is allowed.
func rejectLockedSet(locked map[string]string, updates map[string]*string) error {
	return pluginkit.RejectAttachedEnvChange(locked, updates)
}

func rejectEnvSetAttachedURLs(client controller.Client, app string, env map[string]*string) error {
	resources, err := client.AppResourceList(app)
	if err != nil {
		if errors.Is(err, controller.ErrNotFound) {
			return nil
		}
		return err
	}
	releaseEnv := map[string]string{}
	if release, err := client.GetAppRelease(app); err == nil && release != nil {
		for k, v := range release.Env {
			releaseEnv[k] = v
		}
		if envProc != "" {
			if proc, ok := release.Processes[envProc]; ok {
				for k, v := range proc.Env {
					releaseEnv[k] = v
				}
			}
		}
	} else if err != nil && !errors.Is(err, controller.ErrNotFound) {
		return err
	}
	var envs []map[string]string
	for _, r := range resources {
		if r != nil && r.Env != nil {
			envs = append(envs, r.Env)
		}
	}
	return rejectLockedSet(resname.LockedKeys(releaseEnv, envs...), env)
}
