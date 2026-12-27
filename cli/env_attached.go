package main

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/randy-girard/flynn/controller/client"
	"github.com/randy-girard/flynn/pkg/pluginkit"
	"github.com/randy-girard/flynn/pkg/resname"
)

// rejectLockedSet blocks env:set and env:unset of keys currently injected by a
// resource attachment (pluginkit.RejectAttachedEnvChange, the rule the
// datastore plugins' env-set check uses too). After the resource is removed
// those keys are gone, so a later env:set is allowed. env:unset also takes one
// that came with a copy of another app's env (resname.FreeToUnset).
func rejectLockedSet(locked map[string]string, updates map[string]*string) error {
	return pluginkit.RejectAttachedEnvChange(locked, updates)
}

func flynnNames(env map[string]*string) []string {
	var keys []string
	for k := range env {
		if strings.HasPrefix(k, "FLYNN_") {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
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
	// The names that only the cluster knows start with FLYNN_.
	var engines resname.Engines
	if keys := flynnNames(env); len(keys) > 0 {
		if engines, err = enginesOf(envs...); err != nil {
			return fmt.Errorf("cannot change %s: reading the plugin catalog, which says whether an add-on set it, failed: %w", strings.Join(keys, ", "), err)
		}
	}
	locked := engines.LockedKeys(releaseEnv, envs...)
	for key, value := range env {
		if value == nil && resname.FreeToUnset(key, releaseEnv[key], envs...) {
			delete(locked, key)
		}
	}
	return rejectLockedSet(locked, env)
}
