package main

import (
	"errors"
	"net"
	"reflect"
	"testing"

	"github.com/inconshreveable/log15"
	"github.com/opencontainers/runc/libcontainer"
	"github.com/opencontainers/runc/libcontainer/configs"
	host "github.com/randy-girard/flynn/host/types"
)

func guardConfig(caps ...string) *configs.Config {
	return &configs.Config{
		Capabilities: &configs.Capabilities{Bounding: caps},
		Networks: []*configs.Network{
			{Type: "loopback", Address: "127.0.0.1/0"},
			{Type: "veth", HostInterfaceName: "veth1234", MacAddress: "fe:00:00:00:00:07", Address: "100.100.7.9/24"},
		},
	}
}

func jobOfType(typ, partition string) *host.Job {
	return &host.Job{ID: "h-" + typ, Partition: partition, Metadata: map[string]string{"flynn-controller.type": typ}}
}

func TestGuardPortsTiesTheInterfaceToTheAddress(t *testing.T) {
	var got []string
	l := &LibcontainerBackend{LibcontainerConfig: &LibcontainerConfig{}}
	l.attachGuard = func(name string, mac net.HardwareAddr, ip net.IP) error {
		got = append(got, name+" "+mac.String()+" "+ip.String())
		return nil
	}
	want := []string{"veth1234 fe:00:00:00:00:07 100.100.7.9"}
	for _, job := range []*host.Job{jobOfType("dockerbuilder", "user"), jobOfType("web", "user"), jobOfType("app", "system")} {
		got = nil
		if err := l.guardPorts(log15.New(), job, guardConfig()); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %q, %v", job.ID, got, err)
		}
	}
	got = nil
	if err := l.guardPorts(log15.New(), jobOfType("app", "system"), &configs.Config{}); err != nil || got != nil {
		t.Errorf("a job on the network of the host: %q, %v", got, err)
	}
	// Virtual machines in a system job have addresses of their own there.
	l.EnableDHCP = true
	if err := l.guardPorts(log15.New(), jobOfType("app", "system"), guardConfig()); err != nil || got != nil {
		t.Errorf("a system job with DHCP: %q, %v", got, err)
	}
	if err := l.guardPorts(log15.New(), jobOfType("dockerbuilder", "user"), guardConfig()); err != nil || len(got) != 1 {
		t.Errorf("a build with DHCP: %q, %v", got, err)
	}
}

func TestAJobThatCouldForgeItsAddressDoesNotRunWithoutTheGuard(t *testing.T) {
	broken := errors.New("no such kernel module")
	l := &LibcontainerBackend{LibcontainerConfig: &LibcontainerConfig{}}
	l.attachGuard = func(string, net.HardwareAddr, net.IP) error { return broken }
	for _, c := range []struct {
		name string
		job  *host.Job
		cfg  *configs.Config
		err  bool
	}{
		{"a build", jobOfType("slugbuilder", "user"), guardConfig("CAP_CHOWN", "CAP_NET_ADMIN"), true},
		{"a user job with raw sockets", jobOfType("web", "user"), guardConfig("CAP_NET_RAW"), true},
		{"a user job", jobOfType("web", "user"), guardConfig("CAP_CHOWN"), false},
		{"a system job", jobOfType("app", "system"), guardConfig("CAP_NET_ADMIN"), false},
	} {
		if err := l.guardPorts(log15.New(), c.job, c.cfg); (err != nil) != c.err {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	bad := guardConfig("CAP_NET_ADMIN")
	bad.Networks[1].MacAddress = ""
	l.attachGuard = func(string, net.HardwareAddr, net.IP) error { t.Error("attached without a MAC"); return nil }
	if err := l.guardPorts(log15.New(), jobOfType("slugbuilder", "user"), bad); err == nil {
		t.Error("no error for a build whose MAC is unknown")
	}
}

type fakeContainer struct {
	libcontainer.Container
	cfg *configs.Config
}

func (c fakeContainer) Config() configs.Config { return *c.cfg }

// An update of flynn-host leaves the jobs running: they get the guard then.
func TestRunningJobsGetTheGuard(t *testing.T) {
	l := &LibcontainerBackend{LibcontainerConfig: &LibcontainerConfig{}}
	fail := map[string]bool{"vethbad": true}
	attached := map[string]bool{}
	l.attachGuard = func(name string, _ net.HardwareAddr, _ net.IP) error {
		attached[name] = true
		if fail[name] {
			return errors.New("failed")
		}
		return nil
	}
	container := func(id, veth string, job *host.Job) *Container {
		cfg := guardConfig("CAP_NET_ADMIN")
		cfg.Networks[1].HostInterfaceName = veth
		job.ID = id
		return &Container{job: job, container: fakeContainer{cfg: cfg}}
	}
	hostNet := container("hostnet", "vethnone", jobOfType("app", "system"))
	hostNet.job.Config.HostNetwork = true
	var stopped []string
	l.guardRunningJobs(log15.New(), []*Container{
		hostNet,
		{job: jobOfType("web", "user")},
		container("bad", "vethbad", jobOfType("dockerbuilder", "user")),
		container("good", "vethgood", jobOfType("dockerbuilder", "user")),
	}, func(id string) error { stopped = append(stopped, id); return nil })
	if want := map[string]bool{"vethbad": true, "vethgood": true}; !reflect.DeepEqual(attached, want) {
		t.Errorf("attached %v", attached)
	}
	if want := []string{"bad"}; !reflect.DeepEqual(stopped, want) {
		t.Errorf("stopped %v", stopped)
	}
}
