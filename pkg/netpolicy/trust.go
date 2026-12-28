package netpolicy

import host "github.com/randy-girard/flynn/host/types"

// Trust is the one host-trust decision for a job. Every question of the
// kind "is this a system job", "is this a build job", "may this job keep
// host network, host PID, writable cgroups, device profiles or receive the
// host API key" is answered from Classify, on the host (the AddJob gate,
// container setup, the log mux) and in the controller (the one-off memory
// quota). Do not add a second copy of any rule here; a guard test
// (TestNoHostTrustCopiesOutsideNetpolicy) fails if one appears.
//
// Inputs are the job's Partition and three metadata keys:
// flynn-system-app, flynn-controller.type and flynn-controller.app_name
// (plus the datastore keys read by isDatastoreProcess). The controller
// strips flynn-system-app, flynn-datastore, flynn-plugin and every
// flynn-controller.* key from tenant requests, and forces partition
// "system" to "user", so a tenant cannot set them. Values match exactly:
// "TRUE", "1" or partition "System" are not system markers.
//
// Decision table (first matching row wins):
//
//	shape                                         Class      System TenantBuild ImageBuilder Datastore HostTrusted Build
//	nil job                                       user       -      -           -            -         -           -
//	type slugbuilder|dockerbuilder (any marker)   build      -      yes         -            -         -           yes
//	no system marker (tenant app, any app name)   user       -      -           -            -         -           -
//	marker, app builder, flynn-system-app=true    system     yes    -           yes          -         yes         yes
//	marker, datastore engine (not web, formation) datastore  yes    -           -            yes       -           -
//	marker, one-off in a datastore app            system     yes    -           -            yes       -           -
//	marker, anything else (incl. plugin web APIs) system     yes    -           -            -         yes         -
//
// "marker" means Partition=="system" or flynn-system-app=="true".
//
// SecretsKey is yes only for a HostTrusted web or worker job of the app
// controller that is no one-off.
type Trust struct {
	// Class is the overlay firewall class.
	Class Class
	// System: a Flynn system job. Its log lines go to system sinks.
	System bool
	// TenantBuild: a slugbuilder or dockerbuilder job. It runs code from
	// a git push or a Dockerfile, so it is never System or HostTrusted,
	// even if it carries a system marker.
	TenantBuild bool
	// ImageBuilder: the maintainer image builder (builder/build.go), which
	// sets flynn-system-app itself. The app name alone is never enough.
	ImageBuilder bool
	// Datastore: an engine or a one-off job in a datastore app. A system
	// job, but not host-trusted: its host-escape settings are stripped.
	Datastore bool
	// HostTrusted: receives FLYNN_HOST_AUTH_KEY and may keep host network,
	// host PID, writable cgroups, device profiles and host binds.
	HostTrusted bool
	// Build: needs the build runtime (no seccomp, the build AppArmor
	// profile, a writable private cgroup, the 12 GiB build memory cap and
	// the build capabilities). Tenant builders and the image builder.
	Build bool
	// SecretsKey: gets the master keys of the stored secrets as a file
	// (CORE-69). Only the jobs that read the encrypted columns do.
	SecretsKey bool
}

// Classify returns the host-trust decision for job. A nil job is an
// untrusted user job.
func Classify(job *host.Job) Trust {
	if job == nil {
		return Trust{Class: ClassUser}
	}
	switch job.Metadata["flynn-controller.type"] {
	case "slugbuilder", "dockerbuilder":
		return Trust{Class: ClassBuild, TenantBuild: true, Build: true}
	}
	if job.Partition != "system" && job.Metadata["flynn-system-app"] != "true" {
		return Trust{Class: ClassUser}
	}
	t := Trust{Class: ClassSystem, System: true}
	if job.Metadata["flynn-controller.app_name"] == "builder" && job.Metadata["flynn-system-app"] == "true" {
		t.ImageBuilder = true
		t.Build = true
	}
	if !t.ImageBuilder && isDatastoreProcess(job) {
		t.Datastore = true
		if !isOneOffJob(job) {
			t.Class = ClassDatastore
		}
	}
	t.HostTrusted = !t.Datastore
	if t.HostTrusted && job.Metadata["flynn-controller.app_name"] == "controller" && !isOneOffJob(job) {
		switch job.Metadata["flynn-controller.type"] {
		case "web", "worker":
			t.SecretsKey = true
		}
	}
	return t
}

// ClassifyJob assigns an overlay firewall class. HostNetwork jobs have no
// overlay IP and should not be registered.
func ClassifyJob(job *host.Job) Class { return Classify(job).Class }

// HostTrusted reports whether a job may receive the host API key and keep
// host-escape settings. Data-plane engines are system apps, but they are not
// host-trusted. The image builder and plugin web APIs stay trusted.
func HostTrusted(job *host.Job) bool { return Classify(job).HostTrusted }

// IsBuildJob reports whether a job needs the build runtime: a tenant
// slugbuilder or dockerbuilder, or the system image builder.
func IsBuildJob(job *host.Job) bool { return Classify(job).Build }

// IsSystemJob reports a Flynn system job (system partition or
// flynn-system-app), never a tenant build. Datastore engines count; use
// HostTrusted for anything that grants host access.
func IsSystemJob(job *host.Job) bool { return Classify(job).System }

// DatastoreAppJob reports an engine or a one-off job in a datastore app:
// not the app's web API. Such jobs are not host-trusted, keep only the user
// job capabilities and lose host-escape settings, whatever their network
// class.
func DatastoreAppJob(job *host.Job) bool { return Classify(job).Datastore }

// GetsSecretsKey reports whether a job gets the master keys of the stored
// secrets.
func GetsSecretsKey(job *host.Job) bool { return Classify(job).SecretsKey }
