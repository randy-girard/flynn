package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/docker/go-units"
	"github.com/golang/groupcache/singleflight"
	"github.com/inconshreveable/log15"
	dhcp "github.com/krolaw/dhcp4"
	"github.com/miekg/dns"
	"github.com/opencontainers/runc/libcontainer"
	"github.com/opencontainers/runc/libcontainer/apparmor"
	"github.com/opencontainers/runc/libcontainer/configs"
	"github.com/opencontainers/runc/libcontainer/seccomp"
	"github.com/rancher/sparse-tools/sparse"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/host/apparmorpolicy"
	"github.com/randy-girard/flynn/host/containerinit"
	"github.com/randy-girard/flynn/host/jobenv"
	"github.com/randy-girard/flynn/host/logmux"
	"github.com/randy-girard/flynn/host/resource"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/host/volume"
	volumemanager "github.com/randy-girard/flynn/host/volume/manager"
	logagg "github.com/randy-girard/flynn/logaggregator/types"
	logutils "github.com/randy-girard/flynn/logaggregator/utils"
	"github.com/randy-girard/flynn/pkg/attempt"
	"github.com/randy-girard/flynn/pkg/blobstoreauth"
	"github.com/randy-girard/flynn/pkg/dialer"
	"github.com/randy-girard/flynn/pkg/ifname"
	"github.com/randy-girard/flynn/pkg/ipallocator"
	"github.com/randy-girard/flynn/pkg/iptables"
	"github.com/randy-girard/flynn/pkg/netpolicy"
	"github.com/randy-girard/flynn/pkg/random"
	"github.com/randy-girard/flynn/pkg/rpcplus"
	"github.com/randy-girard/flynn/pkg/shutdown"
	"github.com/randy-girard/flynn/pkg/syslog/rfc5424"
	"github.com/randy-girard/flynn/pkg/term"
	"github.com/randy-girard/flynn/pkg/verify"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

const (
	containerRoot     = "/var/lib/flynn/container"
	defaultMountFlags = syscall.MS_NOEXEC | syscall.MS_NOSUID | syscall.MS_NODEV
	defaultPartition  = "user"
	defaultMemory     = 1 * units.GiB
	RLIMIT_NPROC      = 6
)

// safeClientConfigFromFile wraps dns.ClientConfigFromFile with panic recovery
// to handle malformed /etc/resolv.conf files that cause the miekg/dns library to panic
func safeClientConfigFromFile(resolvconf string) (clientConfig *dns.ClientConfig, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic parsing %s: %v", resolvconf, r)
		}
	}()
	return dns.ClientConfigFromFile(resolvconf)
}

type LibcontainerConfig struct {
	State            *State
	VolManager       *volumemanager.Manager
	BridgeName       string
	InitPath         string
	InitLogLevel     log15.Lvl
	LogMux           *logmux.Mux
	PartitionCGroups map[string]int64
	Logger           log15.Logger
	EnableDHCP       bool
	EnginesFile      string // see netPolicy.enginesFile
}

func NewLibcontainerBackend(config *LibcontainerConfig) (Backend, error) {
	factory, err := libcontainer.New(
		containerRoot,
		libcontainer.Cgroupfs,
		libcontainer.InitArgs(os.Args[0], "libcontainer-init"),
	)
	if err != nil {
		return nil, err
	}

	if err := setupCGroups(config.PartitionCGroups); err != nil {
		return nil, err
	}

	if err := forceMemoryOvercommit(); err != nil {
		return nil, err
	}

	// SEC-004's build-job memory limit only works when the memory cgroup
	// controller is delegated to where libcontainer creates container cgroups.
	// In production flynn-host runs under a systemd unit with Delegate=yes, so
	// the probe succeeds. In ad-hoc environments (e.g. GitHub Actions runners
	// where flynn-host's parent scope has no memory delegation), the probe
	// fails and the limit is skipped to keep build jobs runnable.
	buildJobMemoryLimits := probeBuildJobMemoryLimit()
	if !buildJobMemoryLimits {
		config.Logger.Warn("memory cgroup controller not usable for build-job container cgroups; skipping SEC-004 build-job memory limit")
	}

	defaultTmpfs, err := createTmpfs(resource.DefaultTempDiskSize)
	if err != nil {
		return nil, err
	}
	shutdown.BeforeExit(func() { defaultTmpfs.Delete() })

	l := &LibcontainerBackend{
		LibcontainerConfig:   config,
		factory:              factory,
		logStreams:           make(map[string]map[string]*logmux.LogStream),
		containers:           make(map[string]*Container),
		cpuSamples:           make(map[string]cpuSample),
		defaultEnv:           make(map[string]string),
		resolvConf:           "/etc/resolv.conf",
		ipalloc:              ipallocator.New(),
		discoverdConfigured:  make(chan struct{}),
		networkConfigured:    make(chan struct{}),
		globalState:          &libcontainerGlobalState{},
		defaultTmpfs:         defaultTmpfs,
		buildJobMemoryLimits: buildJobMemoryLimits,
	}
	l.netpol = newNetPolicy(config.Logger)
	l.netpol.enginesFile = config.EnginesFile
	l.httpClient = &http.Client{Transport: &blobstoreauth.Transport{
		Base: newLayerTransport(l.discoverdDial),
	}}
	return l, nil
}

type LibcontainerBackend struct {
	*LibcontainerConfig

	factory libcontainer.Factory
	host    *Host
	ipalloc *ipallocator.IPAllocator
	// links looks up and deletes host veths; nil means netlink.
	links bridgeLinks
	// attachGuard is portguard.Attach unless a test sets it.
	attachGuard func(name string, mac net.HardwareAddr, ip net.IP) error

	bridgeAddr net.IP
	bridgeNet  *net.IPNet
	resolvConf string

	logStreamMtx sync.Mutex
	logStreams   map[string]map[string]*logmux.LogStream

	containersMtx sync.RWMutex
	containers    map[string]*Container

	// Per-container CPU sample state used to derive cpu_usage_percent from
	// the cumulative cpu_usage_nanoseconds counter. First GetJobStats call
	// for a container yields 0%; subsequent calls return the delta-based %.
	cpuSampleMtx sync.Mutex
	cpuSamples   map[string]cpuSample

	// Previous aggregate /proc/stat reading. The first GetHostStats call
	// stores it and reports 0%; the next call reports busy time since then.
	hostCPUMtx  sync.Mutex
	hostCPUPrev hostCPUTimes
	hostCPUHave bool

	envMtx     sync.RWMutex
	defaultEnv map[string]string

	discoverdConfigured chan struct{}
	networkConfigured   chan struct{}

	globalStateMtx sync.Mutex
	globalState    *libcontainerGlobalState

	defaultTmpfs    *Tmpfs
	layerLoader     singleflight.Group
	layerWork       layerWork
	httpClient      *http.Client
	discoverdClient *discoverd.Client

	// buildJobMemoryLimits is false when the memory cgroup controller cannot
	// be applied to build-job container cgroups (e.g. cgroup v2 environments
	// where the controller is not delegated to flynn-host's parent slice).
	// When false, SEC-004's build-job memory limit is skipped.
	buildJobMemoryLimits bool

	netpol *netPolicy
}

type Container struct {
	ID       string `json:"id"`
	RootPath string `json:"root_path"`
	TmpPath  string `json:"tmp_path"`
	// OverlayPath is the original overlay mount when RootPath is an idmapped
	// clone (user-namespace jobs). Empty for system/build jobs.
	OverlayPath string         `json:"overlay_path,omitempty"`
	IP          net.IP         `json:"ip"`
	MAC         string         `json:"mac"`
	Hostname    string         `json:"hostname"`
	MuxConfig   *logmux.Config `json:"mux_config"`

	container libcontainer.Container
	job       *host.Job
	l         *LibcontainerBackend
	done      chan struct{}

	// Memory limit tracking
	softLimitBytes  uint64 // Soft memory limit (memory.high)
	softLimitLogged bool   // Whether we've already logged soft limit breach
	oomOnce         sync.Once

	svcMu  sync.Mutex
	svcHBs []discoverd.Heartbeater

	*containerinit.Client
}

func writeContainerConfig(path string, job *host.Job, c *containerinit.Config, envs ...map[string]string) error {
	// SEC-014: create config file with restrictive permissions (0600) to
	// prevent other processes from reading sensitive environment variables.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	defer f.Close()

	c.Env = jobenv.ContainerEnv(netpolicy.ClassifyJob(job), envs...)

	return json.NewEncoder(f).Encode(c)
}

// ConfigureNetworking is called once during host startup and sets up the local
// bridge and forwarding rules for containers.
func (l *LibcontainerBackend) ConfigureNetworking(config *host.NetworkConfig) error {
	log := l.Logger.New("fn", "ConfigureNetworking")
	var err error
	l.bridgeAddr, l.bridgeNet, err = net.ParseCIDR(config.Subnet)
	if err != nil {
		return err
	}
	l.ipalloc.RequestIP(l.bridgeNet, l.bridgeAddr)

	la := netlink.NewLinkAttrs()
	la.Name = l.BridgeName
	bridge := netlink.Link(&netlink.Bridge{LinkAttrs: la})
	err = netlink.LinkAdd(bridge)
	bridgeExists := os.IsExist(err)
	if err != nil && !bridgeExists {
		return err
	}

	bridge, err = netlink.LinkByName(l.BridgeName)
	if err != nil {
		return err
	}
	if !bridgeExists {
		// We need to explicitly assign the MAC address to avoid it changing to a lower value
		// See: https://github.com/randy-girard/flynn/issues/223
		mac := random.Bytes(5)
		if err := netlink.LinkSetHardwareAddr(bridge, append([]byte{0xfe}, mac...)); err != nil {
			return err
		}
	}
	currAddrs, err := netlink.AddrList(bridge, netlink.FAMILY_ALL)
	if err != nil {
		return err
	}
	setIP := true
	for _, addr := range currAddrs {
		if addr.IPNet.IP.Equal(l.bridgeAddr) && bytes.Equal(addr.IPNet.Mask, l.bridgeNet.Mask) {
			setIP = false
		} else {
			if err := netlink.AddrDel(bridge, &addr); err != nil {
				return err
			}
		}
	}
	if setIP {
		if err := netlink.AddrAdd(bridge, &netlink.Addr{IPNet: &net.IPNet{IP: l.bridgeAddr, Mask: l.bridgeNet.Mask}}); err != nil {
			return err
		}
	}

	// Workaround for a kernel bug that results in a unregister_netdevice error
	// in dmesg and hang of netlink, requiring a reboot.
	//
	// Remove when the kernel bug is fixed.
	//
	// https://github.com/moby/moby/issues/5618
	// https://github.com/kubernetes/kubernetes/issues/20096
	if err := netlink.SetPromiscOn(bridge); err != nil {
		return err
	}

	if err := netlink.LinkSetUp(bridge); err != nil {
		return err
	}

	// enable IP forwarding
	ipFwd := "/proc/sys/net/ipv4/ip_forward"
	data, err := ioutil.ReadFile(ipFwd)
	if err != nil {
		return err
	}
	if !bytes.HasPrefix(data, []byte("1")) {
		if err := ioutil.WriteFile(ipFwd, []byte("1\n"), 0644); err != nil {
			return err
		}
	}

	// Set up iptables for outbound traffic masquerading from containers to the
	// rest of the network. EnableOutboundNAT excludes the /16 inferred from
	// the bridge subnet. Job isolation creates flynn-net-user before a wider
	// overlay replaces that exclusion: the user-overlay DROP references the
	// set, and installing it first makes flynn-host exit on reboot.
	if err := iptables.EnableOutboundNAT(l.BridgeName, l.bridgeNet.String()); err != nil {
		return err
	}
	overlay, told := overlayNetwork(l.bridgeNet.String(), config.Overlay)
	if err := enableBridgeNetfilter(); err != nil {
		log.Error("error enabling br_netfilter", "err", err)
		return err
	}
	egressDeny, err := iptables.EgressDenyCIDRs(os.Getenv("FLYNN_JOB_EGRESS_DENY"))
	if err != nil {
		log.Error("error reading FLYNN_JOB_EGRESS_DENY", "err", err)
		return err
	}
	if err := iptables.EnableJobIsolation(overlay, l.BridgeName, l.bridgeAddr.String(), egressDeny); err != nil {
		log.Error("error enabling job isolation", "err", err)
		return err
	}
	if !l.EnableDHCP {
		if err := iptables.DropUnknownJobs(l.BridgeName); err != nil {
			log.Error("error dropping the packets of unknown jobs", "err", err)
			return err
		}
	}
	if err := iptables.BlockIPv6(l.BridgeName); err != nil {
		log.Error("error blocking IPv6 between jobs: jobs on this host can open each other's ports with it", "err", err)
	}
	if iptables.NeedsExplicitExclusion(l.bridgeNet.String(), config.Overlay) {
		if err := iptables.UseOverlayExclusion(l.BridgeName, l.bridgeNet.String(), overlay); err != nil {
			return err
		}
	}
	if l.netpol != nil {
		l.netpol.setOverlay(overlay, told)
	}
	l.envMtx.RLock()
	extIP := l.defaultEnv["EXTERNAL_IP"]
	l.envMtx.RUnlock()
	if err := iptables.ReplaceSetIPs(iptables.NodeSet, iptables.NodeIPs(extIP, nil)); err != nil {
		log.Error("error seeding node ipset", "err", err)
		return err
	}

	// Read DNS config, discoverd uses the nameservers
	dnsConf, err := safeClientConfigFromFile("/etc/resolv.conf")
	if err != nil {
		return err
	}
	config.Resolvers = dnsConf.Servers

	// Write a resolv.conf to be bind-mounted into containers pointing at the
	// future discoverd DNS listener
	if err := os.MkdirAll("/etc/flynn", 0755); err != nil {
		return err
	}
	var resolvSearch string
	if len(dnsConf.Search) > 0 {
		resolvSearch = fmt.Sprintf("search %s\n", strings.Join(dnsConf.Search, " "))
	}
	if err := ioutil.WriteFile("/etc/flynn/resolv.conf", []byte(fmt.Sprintf("%snameserver %s\n", resolvSearch, l.bridgeAddr.String())), 0644); err != nil {
		return err
	}
	l.resolvConf = "/etc/flynn/resolv.conf"

	// Allocate IPs for running jobs
	persistedJobs := l.State.Get()
	l.containersMtx.Lock()
	defer l.containersMtx.Unlock()
	ownedIPs := make(map[string]bool)
	knownVeths := make(map[string]bool)
	for _, container := range l.containers {
		if !container.job.Config.HostNetwork {
			if container.IP != nil {
				ownedIPs[container.IP.String()] = true
			}
			for _, name := range container.hostVeths() {
				knownVeths[name] = true
			}
			b := random.Bytes(5)
			container.MAC = fmt.Sprintf("fe:%02x:%02x:%02x:%02x:%02x", b[0], b[1], b[2], b[3], b[4])
			if _, err := l.ipalloc.RequestIP(l.bridgeNet, container.IP); err != nil {
				log.Error("error requesting ip", "job.id", container.job.ID, "err", err)
			}
			if l.netpol != nil {
				id := container.job.ID
				l.netpol.trackRunning(container.job, container.IP, 5*time.Second, 12,
					func() bool { return l.JobExists(id) },
					func() error { return l.Stop(id) })
			}
		}
	}
	if l.netpol != nil {
		l.netpol.jobsRestored()
	}
	// Stop waits for containersMtx, which is held here.
	l.guardRunningJobs(log, slices.Collect(maps.Values(l.containers)), func(id string) error {
		go l.Stop(id)
		return nil
	})

	// Keep addresses that the previous process released recently, or that
	// a bridge port no restored container owns still answers for, out of
	// the fresh allocator's pool.
	var strays []strayIP
	if ports, fdb, neigh, err := scanBridgePorts(bridge); err != nil {
		log.Warn("error scanning bridge ports", "err", err)
	} else {
		var unknown []bridgePort
		strays, unknown = strayBridgeIPs(ports, knownVeths, fdb, neigh)
		for _, p := range unknown {
			log.Warn("bridge port owned by no running container, address unknown", "port", p.Name)
		}
	}
	l.restoreIPHolds(log, persistedJobs, ownedIPs, strays)

	if l.EnableDHCP {
		go func() {
			if err := dhcp.ListenAndServeIf(l.BridgeName, l); err != nil {
				shutdown.Fatal(err)
			}
		}()
	}

	close(l.networkConfigured)

	return nil
}

func (l *LibcontainerBackend) ServeDHCP(p dhcp.Packet, msgType dhcp.MessageType, options dhcp.Options) (d dhcp.Packet) {
	log := l.Logger.New("fn", "ServeDHCP")
	replyOptions := dhcp.Options{
		dhcp.OptionSubnetMask:       l.bridgeNet.Mask,
		dhcp.OptionRouter:           l.bridgeAddr.To4(),
		dhcp.OptionDomainNameServer: l.bridgeAddr.To4(),
	}
	switch msgType {
	case dhcp.Discover:
		log.Info("dhcp discover", "mac", p.CHAddr(), "options", options)
		l.containersMtx.RLock()
		defer l.containersMtx.RUnlock()
		for _, container := range l.containers {
			if container.MAC == p.CHAddr().String() {
				log.Info("dhcp offer", "mac", p.CHAddr(), "container.id", container.ID, "container.ip", container.IP)
				replyOptions[dhcp.OptionHostName] = []byte(container.Hostname)
				return dhcp.ReplyPacket(
					p,
					dhcp.Offer,
					l.bridgeAddr.To4(),
					container.IP,
					time.Hour,
					replyOptions.SelectOrderOrAll(options[dhcp.OptionParameterRequestList]),
				)
			}
		}
	case dhcp.Request:
		if server, ok := options[dhcp.OptionServerIdentifier]; ok && !net.IP(server).Equal(l.bridgeAddr) {
			return nil // Message not for this dhcp server
		}
		reqIP := net.IP(options[dhcp.OptionRequestedIPAddress])
		if reqIP == nil {
			reqIP = net.IP(p.CIAddr())
		}
		log.Info("dhcp request", "mac", p.CHAddr(), "ip", reqIP)

		if len(reqIP) == 4 && !reqIP.Equal(net.IPv4zero) {
			l.containersMtx.RLock()
			defer l.containersMtx.RUnlock()
			for _, container := range l.containers {
				if container.MAC == p.CHAddr().String() && container.IP.Equal(reqIP) {
					log.Info("dhcp ack", "mac", p.CHAddr(), "container.id", container.ID, "container.ip", container.IP)
					replyOptions[dhcp.OptionHostName] = []byte(container.Hostname)
					return dhcp.ReplyPacket(
						p,
						dhcp.ACK,
						l.bridgeAddr.To4(),
						reqIP,
						time.Hour,
						replyOptions.SelectOrderOrAll(options[dhcp.OptionParameterRequestList]),
					)
				}
			}
		}
		log.Info("dhcp nak", "mac", p.CHAddr())
		return dhcp.ReplyPacket(p, dhcp.NAK, l.bridgeAddr, nil, 0, nil)
	}
	return nil
}

func (l *LibcontainerBackend) SetDefaultEnv(k, v string) {
	l.envMtx.Lock()
	l.defaultEnv[k] = v
	l.envMtx.Unlock()
	if k == "DISCOVERD" {
		l.discoverdClient = discoverd.NewClientWithURL(v)
		if l.netpol != nil {
			l.netpol.Start(l.discoverdClient)
		}
		select {
		case <-l.discoverdConfigured:
		default:
			close(l.discoverdConfigured)
		}
	}
}

// assignListenPorts gives every port of the job a number.
func assignListenPorts(job *host.Job) error {
	for _, p := range job.Config.Ports {
		if p.Proto != "tcp" && p.Proto != "udp" {
			return fmt.Errorf("unknown port proto %q", p.Proto)
		}
	}
	host.ApplyListenPorts(job.Config.Ports)
	return nil
}

func (l *LibcontainerBackend) SetHost(h *Host) {
	l.host = h
	if l.netpol != nil {
		l.netpol.hostKey = h.currentAuthKey
	}
}

// containerInitConfig is what the init of a container takes from its job.
func containerInitConfig(job *host.Job, rootPath string) *containerinit.Config {
	c := &containerinit.Config{
		Args:      resolveContainerArgs(rootPath, job.Config.Args),
		TTY:       job.Config.TTY,
		OpenStdin: job.Config.Stdin,
		WorkDir:   job.Config.WorkingDir,
		Uid:       job.Config.Uid,
		Gid:       job.Config.Gid,
		Resources: job.Resources,
		RunsToEnd: host.RunsToEnd(job),
	}
	for _, port := range job.Config.Ports {
		c.Ports = append(c.Ports, port)
	}
	return c
}

func (l *LibcontainerBackend) Run(job *host.Job, runConfig *RunConfig, rateLimitBucket *RateLimitBucket) (err error) {
	log := l.Logger.New("fn", "run", "job.id", job.ID)

	// if the job has been stopped, just return
	active := l.State.GetJob(job.ID)
	if active == nil {
		log.Error("skipping start of unknown job")
		return fmt.Errorf("job %s not found", job.ID)
	}
	if active.ForceStop {
		log.Info("skipping start of stopped job")
		return nil
	}

	log.Info("starting job", "job.args", job.Config.Args)

	defer func() {
		if err != nil {
			l.State.SetStatusFailed(job.ID, err)
		}
	}()

	lockUntrustedJob(job)

	// set defaults and apply job profiles
	if job.Partition == "" {
		job.Partition = defaultPartition
	}
	if job.Config.LinuxCapabilities == nil {
		src := host.DefaultCapabilities
		if netpolicy.ClassifyJob(job) == netpolicy.ClassUser || netpolicy.DatastoreAppJob(job) {
			src = host.UserJobCapabilities
		}
		caps := append([]string(nil), src...)
		job.Config.LinuxCapabilities = &caps
	}
	if job.Config.AllowedDevices == nil {
		job.Config.AllowedDevices = &host.DefaultAllowedDevices
	}
	if job.Config.AutoCreatedDevices == nil {
		job.Config.AutoCreatedDevices = &host.DefaultAutoCreatedDevices
	}
	for _, name := range job.Profiles {
		profileFn, ok := jobProfiles[name]
		if !ok {
			return fmt.Errorf("unknown job profile: %s", name)
		}
		if err := profileFn(job); err != nil {
			return fmt.Errorf("error applying %s profile: %s", name, err)
		}
	}

	if _, ok := l.PartitionCGroups[job.Partition]; !ok {
		return fmt.Errorf("host: invalid job partition %q", job.Partition)
	}

	wait := func(ch chan struct{}) {
		if rateLimitBucket != nil {
			// unblock the rate limiter whilst waiting
			rateLimitBucket.Put()
			defer rateLimitBucket.Wait()
		}
		<-ch
	}
	if !job.Config.HostNetwork {
		wait(l.networkConfigured)
	}
	if _, ok := job.Config.Env["DISCOVERD"]; !ok {
		wait(l.discoverdConfigured)
	}

	if runConfig == nil {
		runConfig = &RunConfig{}
	}
	// Before Track, which tells the other hosts the ports of an engine.
	l.State.mtx.Lock()
	err = assignListenPorts(job)
	l.State.mtx.Unlock()
	if err != nil {
		log.Error("error allocating port", "err", err)
		return err
	}
	container := &Container{
		ID: job.ID,
		MuxConfig: &logmux.Config{
			AppID:   job.Metadata["flynn-controller.app"],
			HostID:  l.State.id,
			JobType: job.Metadata["flynn-controller.type"],
			JobID:   job.ID,
			JobName: host.JobShortName(job),
		},
		l:    l,
		job:  job,
		done: make(chan struct{}),
	}
	if !job.Config.HostNetwork {
		b := random.Bytes(5)
		container.MAC = fmt.Sprintf("fe:%02x:%02x:%02x:%02x:%02x", b[0], b[1], b[2], b[3], b[4])
		container.IP, err = l.ipalloc.RequestIP(l.bridgeNet, runConfig.IP)
		if err != nil {
			log.Error("error requesting ip", "err", err)
			return err
		}
		log.Info("obtained ip", "network", l.bridgeNet.String(), "ip", container.IP.String(), "mac", container.MAC)
		l.State.SetContainerIP(job.ID, container.IP)
	}
	defer func() {
		if err != nil {
			go container.cleanup()
		}
	}()
	if container.IP != nil && l.netpol != nil {
		// After the cleanup defer, so a failed isolation releases the IP.
		if err = l.netpol.Track(job, container.IP); err != nil {
			log.Error("error isolating job", "err", err)
			return err
		}
	}

	log.Info("setting up rootfs")
	defer l.reportLayers(job.ID)()
	rootPath := filepath.Join("/var/lib/flynn/image/mnt", job.ID)
	tmpPath := filepath.Join("/var/lib/flynn/image/tmp", job.ID)
	for _, path := range []string{rootPath, tmpPath} {
		if err := os.MkdirAll(path, 0755); err != nil {
			log.Error("error setting up rootfs", "err", err)
			return err
		}
	}
	container.RootPath = rootPath
	container.TmpPath = tmpPath
	var idmap *userNSSpec
	if useUserNS(job) {
		s := userNSSpecForJob(job.ID)
		idmap = &s
	}
	diffDir, err := l.setupRootOverlay(rootPath, tmpPath, job, idmap)
	if err != nil {
		log.Error("error setting up rootfs", "err", err)
		return err
	}

	// Ensure the rootfs /tmp is world-writable (1777) before libcontainer
	// mounts a tmpfs over it. libcontainer chmods the freshly-mounted tmpfs
	// back to the mountpoint's original mode (see rootfs_linux.go), so the
	// tmpfs mode= option alone is ignored; some system images ship /tmp as
	// 0755, which prevents non-root processes (e.g. mariadb's mysql user)
	// from creating temp files. Setting it here makes the tmpfs inherit 1777.
	tmpInRoot := filepath.Join(rootPath, "tmp")
	if err := os.MkdirAll(tmpInRoot, 0777); err != nil {
		log.Error("error creating rootfs /tmp", "err", err)
		return err
	}
	if err := os.Chmod(tmpInRoot, os.ModeSticky|0777); err != nil {
		log.Error("error creating rootfs /tmp", "err", err)
		return err
	}

	container.RootPath = rootPath
	container.TmpPath = tmpPath

	cgroupMountFlags := defaultMountFlags
	// SEC-011: only allow writeable cgroups for system jobs to prevent
	// user containers from manipulating their own resource limits.
	// Build jobs (dockerbuilder) run BuildKit, whose nested runc executor
	// must create its own cgroup subtree (e.g. /sys/fs/cgroup/buildkit) for
	// each build step. Combined with a cgroup namespace (added below) this is
	// contained to the job's own cgroup and does not touch the host tree.
	if cgroupsReadonly(job) {
		cgroupMountFlags |= syscall.MS_RDONLY
	}

	config := &configs.Config{
		Rootfs: rootPath,
		Capabilities: &configs.Capabilities{
			Bounding:    *job.Config.LinuxCapabilities,
			Inheritable: *job.Config.LinuxCapabilities,
			Effective:   *job.Config.LinuxCapabilities,
			Permitted:   *job.Config.LinuxCapabilities,
			Ambient:     *job.Config.LinuxCapabilities,
		},
		Namespaces: configs.Namespaces([]configs.Namespace{
			{Type: configs.NEWNS},
			{Type: configs.NEWUTS},
			{Type: configs.NEWIPC},
			// NEWUSER is prepended later for ClassUser jobs (idmapped overlay).
		}),
		Cgroups: &configs.Cgroup{
			Path: filepath.Join("/flynn", job.Partition, job.ID),
			Resources: &configs.Resources{
				AllowedDevices: host.ConfigDevices(*job.Config.AllowedDevices),
				// Default memory limits - will be overwritten if specific limit is set below
				// or cleared for build jobs. No memory.high (soft limit) - that would trigger
				// aggressive kernel reclaim and make the container very slow when over limit.
				Memory:     defaultMemory * 2, // Hard limit = 2x default
				MemorySwap: defaultMemory,     // Swap limit = default, so total = 2x default
				// STAB-002: always cap pids.max so a fork bomb cannot exhaust
				// host PID space. Overwritten below when max_procs is set.
				PidsLimit: resource.DefaultPidsLimit,
			},
		},
		// SEC-012: expanded masked paths matching Docker defaults to prevent
		// information leakage and attacks via /proc and /sys pseudofiles.
		MaskPaths: []string{
			"/proc/acpi",
			"/proc/asound",
			"/proc/kcore",
			"/proc/keys",
			"/proc/latency_stats",
			"/proc/timer_list",
			"/proc/timer_stats",
			"/proc/sched_debug",
			"/proc/scsi",
			"/sys/firmware",
			"/sys/devices/virtual/powercap",
		},
		ReadonlyPaths: []string{
			"/proc/bus",
			"/proc/fs",
			"/proc/irq",
			"/proc/sys",
			"/proc/sysrq-trigger",
		},
		Devices: host.ConfigDevices(*job.Config.AutoCreatedDevices),
		Mounts: []*configs.Mount{
			{
				Source:      "proc",
				Destination: "/proc",
				Device:      "proc",
				Flags:       defaultMountFlags,
			},
			{
				Source:      "sysfs",
				Destination: "/sys",
				Device:      "sysfs",
				Flags:       defaultMountFlags | syscall.MS_RDONLY,
			},
			{
				Source:      "tmpfs",
				Destination: "/dev",
				Device:      "tmpfs",
				Flags:       syscall.MS_NOSUID | syscall.MS_STRICTATIME,
				Data:        "mode=755",
			},
			{
				Source:      "devpts",
				Destination: "/dev/pts",
				Device:      "devpts",
				Flags:       syscall.MS_NOSUID | syscall.MS_NOEXEC,
				Data:        "newinstance,ptmxmode=0666,mode=0620,gid=5",
			},
			{
				Source:      "shm",
				Destination: "/dev/shm",
				Device:      "tmpfs",
				Data:        "mode=1777,size=65536k",
				Flags:       defaultMountFlags,
			},
			{
				Device:      "tmpfs",
				Source:      "tmpfs",
				Destination: "/tmp",
				Data:        "mode=1777",
				// Allow execution from /tmp (e.g. flynn-builder gobin cache); omit MS_NOEXEC.
				Flags: syscall.MS_NOSUID | syscall.MS_NODEV,
			},
			{
				Destination: "/sys/fs/cgroup",
				Device:      "cgroup",
				Flags:       cgroupMountFlags,
			},
		},
	}

	// SEC-006: default Seccomp profile blocking dangerous syscalls
	// Based on Docker's default profile — deny-list approach with Allow default.
	// Only apply if seccomp is supported (requires seccomp build tag + libseccomp).
	//
	// Build jobs (dockerbuilder/slugbuilder) run BuildKit, which spawns its own
	// nested runc for each build step. That nested runc needs unshare/setns/
	// pivot_root/mount to create build-step containers, so build jobs run
	// seccomp-unconfined (like a typical CI/build sandbox). They are already
	// privileged (CAP_SYS_ADMIN, writeable cgroups, private cgroup namespace).
	if seccomp.IsEnabled() && !netpolicy.IsBuildJob(job) {
		syscallDenyList := []*configs.Syscall{
			{Name: "acct", Action: configs.Errno},
			{Name: "add_key", Action: configs.Errno},
			{Name: "bpf", Action: configs.Errno},
			{Name: "clock_adjtime", Action: configs.Errno},
			{Name: "clock_settime", Action: configs.Errno},
			{Name: "create_module", Action: configs.Errno},
			{Name: "delete_module", Action: configs.Errno},
			{Name: "finit_module", Action: configs.Errno},
			{Name: "get_kernel_syms", Action: configs.Errno},
			{Name: "init_module", Action: configs.Errno},
			{Name: "ioperm", Action: configs.Errno},
			{Name: "iopl", Action: configs.Errno},
			{Name: "kcmp", Action: configs.Errno},
			{Name: "kexec_file_load", Action: configs.Errno},
			{Name: "kexec_load", Action: configs.Errno},
			{Name: "keyctl", Action: configs.Errno},
			{Name: "lookup_dcookie", Action: configs.Errno},
			{Name: "nfsservctl", Action: configs.Errno},
			{Name: "perf_event_open", Action: configs.Errno},
			{Name: "pivot_root", Action: configs.Errno},
			{Name: "query_module", Action: configs.Errno},
			{Name: "reboot", Action: configs.Errno},
			{Name: "request_key", Action: configs.Errno},
			{Name: "setns", Action: configs.Errno},
			{Name: "settimeofday", Action: configs.Errno},
			{Name: "stime", Action: configs.Errno},
			{Name: "swapoff", Action: configs.Errno},
			{Name: "swapon", Action: configs.Errno},
			{Name: "unshare", Action: configs.Errno},
			{Name: "userfaultfd", Action: configs.Errno},
			{Name: "_sysctl", Action: configs.Errno},
			// Block mount/unmount for normal apps (build jobs are unconfined above).
			{Name: "mount", Action: configs.Errno},
			{Name: "move_mount", Action: configs.Errno},
			{Name: "open_tree", Action: configs.Errno},
			{Name: "umount2", Action: configs.Errno},
		}
		config.Seccomp = &configs.Seccomp{
			DefaultAction: configs.Allow,
			Syscalls:      syscallDenyList,
		}
	}

	// SEC-007: AppArmor flynn-default when the kernel LSM is on and the
	// profile is loaded. User jobs keep this profile; runc queues
	// change_onexec before NEWUSER so attach is not EPERM.
	if apparmor.IsEnabled() {
		profileData, _ := ioutil.ReadFile("/sys/kernel/security/apparmor/profiles")
		config.AppArmorProfile = apparmorpolicy.ProfileForJob(netpolicy.IsBuildJob(job), true, string(profileData))
	}

	if !job.Config.HostPIDNamespace {
		config.Namespaces = append(config.Namespaces, configs.Namespace{Type: configs.NEWPID})
	}
	// Private cgroup view so /sys/fs/cgroup shows only this job, not sibling
	// tenants or host systemd units. Build jobs keep a private cgroup ns even
	// with HostPID so BuildKit's nested runc stays inside the job subtree.
	if !job.Config.HostPIDNamespace || netpolicy.IsBuildJob(job) {
		config.Namespaces = append(config.Namespaces, configs.Namespace{Type: configs.NEWCGROUP})
	}

	if spec, ok := job.Resources[resource.TypeMaxFD]; ok && spec.Limit != nil && spec.Request != nil {
		log.Info(fmt.Sprintf("setting max fd limit to %d / %d", *spec.Request, *spec.Limit))
		config.Rlimits = append(config.Rlimits, configs.Rlimit{
			Type: syscall.RLIMIT_NOFILE,
			Hard: uint64(*spec.Limit),
			Soft: uint64(*spec.Request),
		})
	}

	if spec, ok := job.Resources[resource.TypeMaxProcs]; ok && spec.Limit != nil && spec.Request != nil {
		log.Info(fmt.Sprintf("setting max processes limit to %d / %d", *spec.Request, *spec.Limit))
		config.Rlimits = append(config.Rlimits, configs.Rlimit{
			Type: RLIMIT_NPROC,
			Hard: uint64(*spec.Limit),
			Soft: uint64(*spec.Request),
		})
	}
	// STAB-002: pids cgroup limit is per-job; RLIMIT_NPROC is per-uid and
	// shared across jobs mapped to the same uid, so it cannot contain a
	// fork bomb on its own. Always apply PidsLimit, including when the job
	// skipped resource.SetDefaults.
	config.Cgroups.Resources.PidsLimit = jobPidsLimit(job)

	log.Info("mounting container directories and files")
	jobIDParts := strings.SplitN(job.ID, "-", 2)
	var hostname string
	if len(jobIDParts) == 1 {
		hostname = jobIDParts[0]
	} else {
		hostname = jobIDParts[1]
	}
	if len(hostname) > 64 {
		hostname = hostname[:64]
	}
	container.Hostname = hostname
	if err := os.MkdirAll(filepath.Join(tmpPath, "etc"), 0755); err != nil {
		log.Error("error creating container /etc", "err", err)
		return err
	}
	sharedDir := filepath.Join(tmpPath, ".container-shared")
	if err := os.MkdirAll(sharedDir, 0700); err != nil {
		log.Error("error creating .container-shared", "err", err)
		return err
	}
	if err := os.Chmod(sharedDir, 0700); err != nil {
		log.Error("error restricting .container-shared", "err", err)
		return err
	}
	initCopy := filepath.Join(tmpPath, "containerinit")
	if err := copyFileMode(l.InitPath, initCopy, 0500); err != nil {
		log.Error("error copying container init", "err", err)
		return err
	}
	resolvCopy := filepath.Join(tmpPath, "resolv.conf")
	if err := copyFileMode(l.resolvConf, resolvCopy, 0644); err != nil {
		log.Error("error copying resolv.conf", "err", err)
		return err
	}

	config.Mounts = append(config.Mounts,
		bindMount(initCopy, "/.containerinit", false),
		bindMount(resolvCopy, "/etc/resolv.conf", false),
		bindMount(sharedDir, "/.container-shared", true),
	)
	// /.container-diff exposes the overlay upperdir layout. Build jobs need
	// it to squash the layer; user workloads do not.
	if exposeContainerDiff(job) {
		config.Mounts = append(config.Mounts, bindMount(diffDir, host.DiffPath, false))
	}

	// Write secret credential files (mode 0600, root-owned) and bind-mount them
	// read-only into the container. Secret content deliberately never enters the
	// job env or /.containerconfig, so attacker-controlled build steps cannot
	// read it via `env` or /proc/self/environ.
	if len(job.Config.Secrets) > 0 {
		secretsDir := filepath.Join(tmpPath, ".container-secrets")
		if err := os.MkdirAll(secretsDir, 0700); err != nil {
			log.Error("error creating .container-secrets", "err", err)
			return err
		}
		for i, secret := range job.Config.Secrets {
			if secret.Path == "" {
				return errors.New("host: invalid empty secret path")
			}
			hostPath := filepath.Join(secretsDir, strconv.Itoa(i))
			if err := ioutil.WriteFile(hostPath, secret.Data, 0600); err != nil {
				log.Error("error writing secret file", "err", err)
				return err
			}
			config.Mounts = append(config.Mounts, bindMount(hostPath, secret.Path, false))
		}
	}
	config.Mounts = append(config.Mounts, l.host.secretsKeyMounts(job)...)
	for _, m := range job.Config.Mounts {
		if m.Target == "" {
			return errors.New("host: invalid empty mount target")
		}
		if m.Device == "" {
			// assume it is a bind mount
			config.Mounts = append(config.Mounts, bindMount(m.Target, m.Location, m.Writeable))
			continue
		}
		config.Mounts = append(config.Mounts, &configs.Mount{
			Source:      m.Target,
			Destination: m.Location,
			Device:      m.Device,
			Data:        m.Data,
			Flags:       m.Flags,
		})
	}

	// apply volumes. User-ns jobs get an idmapped clone so the ZFS/ext
	// dataset itself is not permanently remapped for the next job.
	var volIDMaps [][2]string
	mapUserNS := useUserNS(job)
	for _, v := range job.Config.Volumes {
		vol := l.VolManager.GetVolume(v.VolumeID)
		if vol == nil {
			err := fmt.Errorf("job %s required volume %s, but that volume does not exist", job.ID, v.VolumeID)
			log.Error("missing required volume", "volumeID", v.VolumeID, "err", err)
			return err
		}
		src := vol.Location()
		if mapUserNS {
			dst := filepath.Join(tmpPath, idmapVolDir, v.VolumeID)
			volIDMaps = append(volIDMaps, [2]string{src, dst})
			src = dst
		}
		config.Mounts = append(config.Mounts, bindMount(src, v.Target, v.Writeable))
	}

	// mutating job state, take state write lock
	l.State.mtx.Lock()
	if job.Config.Env == nil {
		job.Config.Env = make(map[string]string)
	}
	for k, v := range host.ListenPortEnv(job.Config.Ports) {
		job.Config.Env[k] = v
	}

	if container.IP != nil {
		job.Config.Env["EXTERNAL_IP"] = container.IP.String()
	}
	// release the write lock, we won't mutate global structures from here on out
	l.State.mtx.Unlock()

	initConfig := containerInitConfig(job, rootPath)
	initConfig.LogLevel = l.InitLogLevel
	initConfig.Hostname = hostname
	initConfig.MAC = container.MAC
	if container.IP != nil {
		initConfig.IP = container.IP.String() + "/24"
		initConfig.Gateway = l.bridgeAddr.String()
	}

	log.Info("writing config")
	configPath := filepath.Join(tmpPath, ".containerconfig")
	// Only trusted system jobs receive the host API auth key, so they can
	// talk to the cluster (e.g. the gitreceive receiver launching build jobs
	// via the host API). User-pushed app jobs AND user-facing build jobs
	// (slug/dockerbuilder, which run attacker-controlled build steps) are
	// deliberately excluded so they cannot authenticate to the host API. See
	// netpolicy.Trust for the decision table.
	systemEnv := map[string]string{}
	// Data-plane engines are system apps but must not receive the host API key.
	if netpolicy.HostTrusted(job) {
		if l.host != nil {
			if key := l.host.currentAuthKey(); key != "" {
				systemEnv["FLYNN_HOST_AUTH_KEY"] = key
			}
		}
	}
	// System and datastore jobs register with discoverd from containerinit.
	// User and build jobs do not get the key: ContainerEnv strips it from
	// /.containerconfig even if a release env copied it in. flynn-host
	// registers user HTTP backends.
	if key := os.Getenv("DISCOVERD_AUTH_KEY"); key != "" {
		systemEnv["DISCOVERD_AUTH_KEY"] = key
	}
	userEnv := userJobInitEnv(job)
	l.envMtx.RLock()
	err = writeContainerConfig(configPath, job, initConfig,
		map[string]string{
			"PATH": "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
			"TERM": "xterm",
			"HOME": userJobHome(mapUserNS),
		},
		l.defaultEnv,
		job.Config.Env,
		systemEnv,
		userEnv,
		map[string]string{
			"HOSTNAME": hostname,
		},
	)
	l.envMtx.RUnlock()
	if err != nil {
		log.Error("error writing config", "err", err)
		return err
	}
	config.Mounts = append(config.Mounts, bindMount(configPath, "/.containerconfig", false))

	if job.Config.HostNetwork {
		// allow host network jobs to configure the network
		config.Capabilities.Bounding = append(config.Capabilities.Bounding, "CAP_NET_ADMIN")
		config.Capabilities.Inheritable = append(config.Capabilities.Inheritable, "CAP_NET_ADMIN")
		config.Capabilities.Effective = append(config.Capabilities.Effective, "CAP_NET_ADMIN")
		config.Capabilities.Permitted = append(config.Capabilities.Permitted, "CAP_NET_ADMIN")
		config.Capabilities.Ambient = append(config.Capabilities.Ambient, "CAP_NET_ADMIN")
	} else {
		ifaceName, err := ifname.Generate("veth", 4)
		if err != nil {
			return err
		}
		config.Hostname = hostname
		config.Namespaces = append(config.Namespaces, configs.Namespace{Type: configs.NEWNET})
		config.Sysctl = jobTCPLimits()
		config.Networks = []*configs.Network{
			{
				Type:    "loopback",
				Address: "127.0.0.1/0",
				Gateway: "localhost",
			},
			{
				Type:              "veth",
				Name:              "eth0",
				Bridge:            l.BridgeName,
				MacAddress:        initConfig.MAC,
				Address:           initConfig.IP,
				Gateway:           initConfig.Gateway,
				Mtu:               1500,
				HostInterfaceName: ifaceName,
			},
		}
	}
	var softLimitBytes uint64
	if spec, ok := job.Resources[resource.TypeMemory]; ok && spec.Limit != nil {
		limit := *spec.Limit
		softLimitBytes = uint64(limit)
		// Two-tier memory limits (no kernel soft limit - that would throttle and make the app very slow):
		// - Hard limit (memory.max): 2x the configured limit - kills container when exceeded
		// - Swap limit (memory.swap.max): Equal to configured limit, so total = limit + swap = 2x limit
		// We do NOT set memory.high (MemoryReservation) - it triggers aggressive reclaim and causes
		// extreme slowness. We only log when usage exceeds the configured limit via monitorMemoryUsage.
		config.Cgroups.Resources.Memory = limit * 2 // Hard limit (memory.max) = 2x configured limit
		config.Cgroups.Resources.MemorySwap = limit // Swap limit, so total = 2x limit
	} else {
		softLimitBytes = uint64(defaultMemory)
	}
	// Build jobs (image builder and slugbuilder) need more memory for mksquashfs etc.
	// Set a 12 GiB hard limit instead of leaving them unlimited (SEC-004).
	// Only when the memory controller is usable for our container cgroups;
	// otherwise leave unlimited (pre-SEC-004 behavior) so build jobs can run
	// at all in environments without memory cgroup delegation.
	if netpolicy.IsBuildJob(job) {
		if l.buildJobMemoryLimits {
			config.Cgroups.Resources.Memory = 12 * units.GiB * 2 // Hard limit (memory.max) = 24 GiB
			config.Cgroups.Resources.MemorySwap = 12 * units.GiB // Swap limit, so total = 24 GiB
		} else {
			config.Cgroups.Resources.Memory = 0
			config.Cgroups.Resources.MemorySwap = 0
		}
		// Build jobs need CAP_MKNOD (extract rootfs tarballs with device nodes like
		// /dev/console) and CAP_SYS_CHROOT (chroot into extracted rootfs for setup).
		// SEC-015 removed these from defaults but builders require them.
		// dockerbuilder additionally runs BuildKit, whose snapshotter and nested
		// runc perform bind mounts / mount namespaces, which require CAP_SYS_ADMIN.
		// The nested runc also sets up a cgroup v2 device filter via eBPF; querying
		// and attaching BPF_CGROUP_DEVICE programs requires CAP_NET_ADMIN (prog load
		// is already covered by CAP_SYS_ADMIN via bpf_capable()).
		// CAP_NET_RAW is part of BuildKit's default RUN-step capability set; the
		// outer container's bounding set must be a superset of what the nested build
		// steps request, otherwise runc fails with "can't apply capabilities".
		for _, cap := range buildJobExtraCapabilities() {
			config.Capabilities.Bounding = append(config.Capabilities.Bounding, cap)
			config.Capabilities.Inheritable = append(config.Capabilities.Inheritable, cap)
			config.Capabilities.Effective = append(config.Capabilities.Effective, cap)
			config.Capabilities.Permitted = append(config.Capabilities.Permitted, cap)
			config.Capabilities.Ambient = append(config.Capabilities.Ambient, cap)
		}
	}
	if mapUserNS {
		spec := userNSSpecForJob(job.ID)
		// Create bind destinations as host 0, then chown the overlay upper
		// so runc inside NEWUSER can open them. Seeding after all mounts
		// are assembled covers /.containerinit, /.containerconfig, volumes.
		if err := seedOverlayMountTargets(rootPath, config.Mounts); err != nil {
			log.Error("error seeding overlay mount targets", "err", err)
			return err
		}
		if err := prepareUserNSOverlayRoot(rootPath, spec); err != nil {
			log.Error("error preparing overlay root for mapped uid", "err", err)
			return err
		}
		for _, dir := range []string{
			filepath.Join(tmpPath, "upperfs", "overlay-upperdir"),
			filepath.Join(tmpPath, "upperfs", "overlay-workdir"),
		} {
			if err := chownTree(dir, spec.HostID, spec.HostID); err != nil {
				log.Error("error chowning overlay upper to mapped root", "err", err)
				return err
			}
		}
		applyUserNSConfig(config, spec)
		log.Info("enabling user namespace", "host_uid", spec.HostID, "size", spec.Size)
		if err := chownJobTmp(tmpPath, spec.HostID, spec.HostID); err != nil {
			log.Error("error chowning container tmp to mapped root", "err", err)
			return err
		}
		if err := prepareUserNSMounts(volIDMaps, spec); err != nil {
			log.Error("error applying idmapped mounts", "err", err)
			return err
		}
	}

	if spec, ok := job.Resources[resource.TypeCPU]; ok && spec.Limit != nil {
		// cpu.shares is replaced by cpu.weight in cgroups v2
		// cpu.shares range: 2-262144, default 1024
		// cpu.weight range: 1-10000, default 100
		// Conversion: weight ≈ shares * 100 / 1024
		cpuShares := milliCPUToShares(uint64(*spec.Limit))
		cpuWeight := (cpuShares * 100) / 1024
		if cpuWeight < 1 {
			cpuWeight = 1
		}
		if cpuWeight > 10000 {
			cpuWeight = 10000
		}
		config.Cgroups.Resources.CpuWeight = cpuWeight
	}

	c, err := l.factory.Create(job.ID, config)
	if err != nil {
		return err
	}

	noNewPriv := true
	process := &libcontainer.Process{
		Init:            true,
		Args:            []string{"/.containerinit", job.ID},
		User:            "0:0",      // Use numeric UID:GID to avoid /etc/passwd lookup in minimal base images
		NoNewPrivileges: &noNewPriv, // SEC-005: prevent privilege escalation via setuid/setgid binaries
	}
	if err := c.Run(process); err != nil {
		// change_onexec EPERM is either the post-restart LSM window or a
		// write after NEWUSER. nsexec queues the profile before unshare;
		// retry confined starts until attach works. Never drop the profile.
		confinedFailures := 0
		for err != nil {
			confinedFailures++
			if apparmorpolicy.DecideStart(config.AppArmorProfile, err, confinedFailures, apparmorpolicy.ConfinedStartAttempts) != apparmorpolicy.StartRetryConfined {
				c.Destroy()
				return err
			}
			delay, _ := apparmorpolicy.NextConfinedStartDelay(confinedFailures, apparmorpolicy.ConfinedStartAttempts)
			log.Warn("confined start failed, retrying with AppArmor", "attempt", confinedFailures, "delay", delay, "err", err)
			confinedStartSleep(delay)
			c.Destroy()
			if rerr := regenerateVethHostNames(config); rerr != nil {
				return rerr
			}
			c, err = l.factory.Create(job.ID, config)
			if err != nil {
				return err
			}
			process = &libcontainer.Process{
				Init:            true,
				Args:            []string{"/.containerinit", job.ID},
				User:            "0:0",
				NoNewPrivileges: &noNewPriv,
			}
			err = c.Run(process)
		}
	}
	go process.Wait()

	pid, err := process.Pid()
	if err != nil {
		c.Destroy()
		return err
	}
	l.State.SetContainerPID(job.ID, pid)

	if err := l.guardPorts(log, job, config); err != nil {
		c.Destroy()
		return err
	}

	container.container = c
	container.softLimitBytes = softLimitBytes

	go container.watch(nil, nil)

	log.Info("job started")
	return nil
}

func (l *LibcontainerBackend) setupRootOverlay(rootPath, scratchPath string, job *host.Job, idmap *userNSSpec) (string, error) {
	log := l.Logger.New("fn", "setupRootOverlay", "job.id", job.ID)
	layers := make([]string, 0, len(job.Mountspecs)+1)
	for _, spec := range job.Mountspecs {
		if spec.Type != host.MountspecTypeSquashfs {
			return "", fmt.Errorf("unknown mountspec type: %q", spec.Type)
		}
		log.Info("mounting squashfs layer", "id", spec.ID)
		path, err := l.mountSquashfs(spec)
		if err != nil {
			return "", err
		}
		layers = append(layers, path)
	}
	log.Info("mounting writable layer")
	var tmpfs string
	var err error
	if idmap != nil {
		// ext2-on-zvol has no FS_ALLOW_IDMAP (EINVAL). User jobs use a
		// tmpfs upper so overlay copy-up stays host-writable; squashfs
		// lowers are idmapped separately.
		size := int64(1 << 30)
		if spec, ok := job.Resources[resource.TypeTempDisk]; ok && spec.Limit != nil {
			size = *spec.Limit
		}
		tmpfs, err = mountUserNSWritable(scratchPath, size)
	} else {
		tmpfs, err = l.mountTmpfs(job)
	}
	if err != nil {
		return "", err
	}
	layers = append(layers, tmpfs)
	for _, dir := range []string{
		filepath.Join(tmpfs, "overlay-upperdir"),
		filepath.Join(tmpfs, "overlay-workdir"),
		filepath.Join(tmpfs, "overlay-upperdir", "tmp"),
	} {
		if err := os.Mkdir(dir, 0755); err != nil {
			return "", err
		}
	}
	if err := os.Chmod(filepath.Join(tmpfs, "overlay-upperdir", "tmp"), os.ModeSticky|0777); err != nil {
		return "", err
	}
	if idmap != nil {
		upper := filepath.Join(tmpfs, "overlay-upperdir")
		if err := os.Mkdir(filepath.Join(upper, ".container-shared"), 0700); err != nil {
			return "", err
		}
		if err := os.Mkdir(filepath.Join(upper, "etc"), 0755); err != nil && !os.IsExist(err) {
			return "", err
		}
		for _, f := range []string{
			filepath.Join(upper, ".containerinit"),
			filepath.Join(upper, "etc", "resolv.conf"),
		} {
			if err := os.WriteFile(f, nil, 0755); err != nil {
				return "", err
			}
		}
	}
	if idmap != nil && len(layers) > 1 {
		// Overlay upper/work cannot be idmapped (copy-up returns EROFS).
		// Idmap squashfs lowers only; the tmpfs upper stays host-writable.
		log.Info("idmapping squashfs layers", "host_uid", idmap.HostID, "size", idmap.Size)
		mapped, err := idmapCloneLayers(scratchPath, layers[:len(layers)-1], *idmap)
		if err != nil {
			return "", err
		}
		layers = append(mapped, tmpfs)
	}
	dirs := make([]string, len(layers))
	for i, layer := range layers {
		// append mount paths in reverse order as overlay
		// lower dirs are stacked from right to left
		dirs[len(layers)-i-1] = layer
	}
	upperDir := filepath.Join(tmpfs, "overlay-upperdir")
	workDir := filepath.Join(tmpfs, "overlay-workdir")
	if idmap != nil {
		// Chown upper/work before mount so overlay `/` is the mapped
		// root from the start. Chown after mount does not update the
		// cached overlay root inode (mkdir /www → EACCES in NEWUSER).
		if err := chownTree(upperDir, idmap.HostID, idmap.HostID); err != nil {
			return "", err
		}
		if err := chownTree(workDir, idmap.HostID, idmap.HostID); err != nil {
			return "", err
		}
	}
	layerCount := len(dirs) - 1
	if layerCount > maxDirectOverlayLayers {
		log.Info("materializing image layers", "count", layerCount)
	}
	merged := l.layerWork.begin()
	lowerdir, err := overlayLowerdir(dirs[1:], scratchPath)
	merged()
	if err != nil {
		return "", err
	}
	log.Info("mounting root overlay", "lowerdir", lowerdir)
	if err := mountOverlay(lowerdir, upperDir, workDir, rootPath); err != nil {
		return "", fmt.Errorf("mounting root overlay: %s", err)
	}
	return upperDir, nil
}

// resolveContainerArgs resolves the first command argument to an absolute path
// when it exists under rootfs in a standard binary directory.
func resolveContainerArgs(rootfs string, args []string) []string {
	if len(args) == 0 || strings.Contains(args[0], "/") {
		return args
	}
	for _, dir := range []string{"/usr/local/sbin", "/usr/local/bin", "/usr/sbin", "/usr/bin", "/sbin", "/bin"} {
		p := filepath.Join(rootfs, dir, args[0])
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			out := append([]string{}, args...)
			out[0] = filepath.Join(dir, args[0])
			return out
		}
	}
	return args
}

func (l *LibcontainerBackend) mountSquashfs(m *host.Mountspec) (string, error) {
	// use the layerLoader to ensure only one caller downloads any
	// given layer ID
	path, err := l.layerLoader.Do(m.ID, func() (interface{}, error) {
		if vol := l.VolManager.GetVolume(m.ID); vol != nil {
			if vm, ok := vol.(interface{ EnsureMounted() error }); ok {
				if err := vm.EnsureMounted(); err != nil {
					return "", fmt.Errorf("error remounting squashfs layer %s: %s", m.ID, err)
				}
			}
			loc := vol.Location()
			if _, err := os.Stat(loc); err == nil {
				return loc, nil
			}
			return "", fmt.Errorf("error getting squashfs layer %s: mount path %s is missing", m.ID, loc)
		}

		if m.URL == "" {
			return "", fmt.Errorf("error getting squashfs layer %s: missing URL", m.ID)
		}

		verifier, err := verify.NewVerifier(m.Hashes, m.Size)
		if err != nil {
			return "", fmt.Errorf("error getting squashfs layer %s: %s", m.ID, err)
		}

		u, err := url.Parse(m.URL)
		if err != nil {
			return "", err
		}

		fetched := l.layerWork.begin()
		defer fetched()
		var layer io.Reader
		switch u.Scheme {
		case "file":
			f, err := os.Open(u.Path)
			if err != nil {
				return "", fmt.Errorf("error getting squashfs layer %s: %s", m.URL, err)
			}
			defer f.Close()
			layer = f
		case "http", "https":
			res, err := l.httpClient.Get(m.URL)
			if err != nil {
				return "", fmt.Errorf("error getting squashfs layer from %s: %s", m.URL, err)
			}
			defer res.Body.Close()
			if res.StatusCode != http.StatusOK {
				return "", fmt.Errorf("error getting squashfs layer from %s: unexpected HTTP status %s", m.URL, res.Status)
			}
			layer = res.Body
		default:
			return "", fmt.Errorf("unknown layer URI scheme: %s", u.Scheme)
		}

		// write the layer to a temp file and verify it has the
		// expected hashes
		tmp, err := ioutil.TempFile("", "flynn-layer-")
		if err != nil {
			return "", err
		}
		defer os.Remove(tmp.Name())
		defer tmp.Close()
		if _, err := io.Copy(tmp, verifier.Reader(layer)); err != nil {
			return "", fmt.Errorf("error getting squashfs layer from %s: %s", m.URL, err)
		}
		if err := verifier.Verify(); err != nil {
			return "", fmt.Errorf("error getting squashfs layer from %s: %s", m.URL, err)
		}

		if _, err := tmp.Seek(0, io.SeekStart); err != nil {
			return "", fmt.Errorf("error seeking squashfs layer temp file: %s", err)
		}
		// The volume manager counts from here on. It may have to wait for an operation of
		// another kind first, and that is not the time of a layer.
		fetched()
		vol, err := l.VolManager.ImportFilesystem("default", &volume.Filesystem{
			ID:         m.ID,
			Data:       tmp,
			Size:       m.Size,
			Type:       volume.VolumeTypeSquashfs,
			MountFlags: syscall.MS_RDONLY,
			Meta:       m.Meta,
		})
		if err != nil {
			return "", fmt.Errorf("error importing squashfs layer: %s", err)
		}

		return vol.Location(), nil
	})
	if err != nil {
		return "", err
	}
	return path.(string), nil
}

func (l *LibcontainerBackend) mountTmpfs(job *host.Job) (string, error) {
	tmpfs := l.defaultTmpfs
	if spec, ok := job.Resources[resource.TypeTempDisk]; ok && spec.Limit != nil && *spec.Limit != tmpfs.Size {
		var err error
		tmpfs, err = createTmpfs(*spec.Limit)
		if err != nil {
			return "", err
		}
		defer tmpfs.Delete()
	}

	f, err := os.Open(tmpfs.Path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	vol, err := l.VolManager.ImportFilesystem("default", &volume.Filesystem{
		ID:         job.ID,
		Data:       sparse.NewBufferedFileIoProcessorByFP(f),
		Size:       tmpfs.Size,
		Type:       volume.VolumeTypeExt2,
		MountFlags: syscall.MS_NOATIME,
	})
	if err != nil {
		return "", fmt.Errorf("error importing tmpfs: %s", err)
	}

	return vol.Location(), nil
}

// discoverdDial is a discoverd aware dialer which resolves a discoverd host to
// an address using the configured discoverd client as the host is likely not
// using discoverd to resolve DNS queries
func (l *LibcontainerBackend) discoverdDial(network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(host, ".discoverd") {
		// ensure discoverd is configured
		<-l.discoverdConfigured
		// lookup the service and pick a random address
		service := strings.TrimSuffix(host, ".discoverd")
		addrs, err := l.discoverdClient.Service(service).Addrs()
		if err != nil {
			return nil, err
		} else if len(addrs) == 0 {
			return nil, fmt.Errorf("lookup %s: no such host", host)
		}
		addr = addrs[random.Math.Intn(len(addrs))]
	}
	return newLayerDialer(layerTCPUserTimeout).Dial(network, addr)
}

// Layer downloads must fail fast when the serving host vanishes. Without
// these, a GET written to a pooled connection to a rebooted host sits in TCP
// retransmission (~15 minutes with tcp_retries2=15) before the transport
// retries it on a fresh connection, stalling the job start for that long.
var (
	layerTCPUserTimeout        = 30 * time.Second
	layerResponseHeaderTimeout = 60 * time.Second
	layerIdleConnTimeout       = 90 * time.Second
)

func newLayerTransport(dial dialer.DialFunc) *http.Transport {
	return &http.Transport{
		Dial:                  dialer.RetryDial(dial),
		ResponseHeaderTimeout: layerResponseHeaderTimeout,
		IdleConnTimeout:       layerIdleConnTimeout,
	}
}

func newLayerDialer(userTimeout time.Duration) *net.Dialer {
	return &net.Dialer{
		Timeout:   dialer.Default.Timeout,
		KeepAlive: dialer.Default.KeepAlive,
		Control:   setTCPUserTimeout(userTimeout),
	}
}

// setTCPUserTimeout fails a connection whose sent data stays unacknowledged
// for d; it also bounds keepalive probing of an idle connection.
func setTCPUserTimeout(d time.Duration) func(network, address string, c syscall.RawConn) error {
	return func(network, address string, c syscall.RawConn) error {
		var sockErr error
		err := c.Control(func(fd uintptr) {
			sockErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, int(d.Milliseconds()))
		})
		if err != nil {
			return err
		}
		return sockErr
	}
}

var containerDestroyAttempts = attempt.Strategy{
	Total: 10 * time.Second,
	Delay: 100 * time.Millisecond,
}

func (c *Container) watch(ready chan<- error, buffer host.LogBuffer) error {
	log := c.l.Logger.New("fn", "watch", "job.id", c.job.ID)
	log.Info("start watching container")

	readyErr := func(err error) {
		if ready != nil {
			ready <- err
		}
	}

	defer func() {
		// there is no guarantee the container has fully terminated by
		// this point, so try to destroy it multiple times to prevent
		// leaking the container's cgroup (and thus file descriptors
		// for the oom notification)
		if err := containerDestroyAttempts.Run(c.container.Destroy); err != nil {
			log.Warn("error destroying container", "err", err)
		}
		c.l.containersMtx.Lock()
		delete(c.l.containers, c.job.ID)
		c.l.containersMtx.Unlock()
		c.l.cpuSampleMtx.Lock()
		delete(c.l.cpuSamples, c.job.ID)
		c.l.cpuSampleMtx.Unlock()
		c.cleanup()
		close(c.done)
	}()

	var symlinked bool
	var err error
	symlink := "/tmp/containerinit-rpc." + c.job.ID
	socketPath := path.Join(c.TmpPath, containerinit.SocketPath)
	for startTime := time.Now(); time.Since(startTime) < 10*time.Second; time.Sleep(time.Millisecond) {
		if !symlinked {
			// We can't connect to the socket file directly because
			// the path to it is longer than 108 characters (UNIX_PATH_MAX).
			// Create a temporary symlink to connect to.
			if err = os.Symlink(socketPath, symlink); err != nil && !os.IsExist(err) {
				log.Error("error symlinking socket", "err", err)
				continue
			}
			defer os.Remove(symlink)
			symlinked = true
		}

		c.Client, err = containerinit.NewClient(symlink)
		if err == nil {
			break
		}
	}
	if err != nil {
		log.Error("error connecting to container", "err", err)
		readyErr(err)
		c.l.State.SetStatusFailed(c.job.ID, errors.New("failed to connect to container"))
		return err
	}
	defer c.Client.Close()

	c.l.containersMtx.Lock()
	c.l.containers[c.job.ID] = c
	c.l.containersMtx.Unlock()

	readyErr(nil)

	if c.followsLogs() {
		if err := c.followLogs(log, buffer); err != nil {
			return err
		}
	}

	notifyOOM, err := c.subscribeOOM()
	if err != nil {
		log.Warn("unable to subscribe to OOM notifications", "err", err)
	} else {
		go func() {
			for range notifyOOM {
				c.noteHardOOM()
			}
		}()
	}

	// Monitor memory usage to detect soft limit breaches
	if c.softLimitBytes > 0 {
		go c.monitorMemoryUsage(log)
	}

	log.Info("watching for changes")
	for change := range c.Client.StreamState() {
		log.Info("state change", "state", change.State.String())
		if change.Error != "" {
			err := errors.New(change.Error)
			log.Error("error in change state", "err", err)
			c.Client.Resume()
			c.l.State.SetStatusFailed(c.job.ID, err)
			return err
		}
		switch change.State {
		case containerinit.StateInitial:
			log.Info("waiting for attach")
			c.l.State.WaitAttach(c.job.ID)
			log.Info("resuming")
			c.Client.Resume()
			log.Info("resumed")
		case containerinit.StateRunning:
			log.Info("container running")
			c.l.State.SetStatusRunning(c.job.ID)
			if err := c.registerJobServices(log); err != nil {
				log.Error("error registering job services", "err", err)
				c.Stop()
				c.l.State.SetStatusFailed(c.job.ID, err)
				return err
			}

			// if the job was stopped before it started, exit
			if c.l.State.GetJob(c.job.ID).ForceStop {
				c.Stop()
			}
		case containerinit.StateExited:
			log.Info("container exited", "status", change.ExitStatus)
			// The cgroup memory.events poll often loses the race with
			// teardown: the directory is gone before the next tick, so
			// oom_kill is never observed. Status 137 is that kill.
			if memoryKillExit(change.ExitStatus) {
				c.noteHardOOM()
			}
			c.Client.Resume()
			c.l.State.SetStatusDone(c.job.ID, change.ExitStatus)
			return nil
		case containerinit.StateFailed:
			log.Info("container failed to start")
			c.Client.Resume()
			c.l.State.SetStatusFailed(c.job.ID, errors.New("container failed to start"))
			return nil
		}
	}
	log.Error("unknown failure")
	c.l.State.SetStatusFailed(c.job.ID, errors.New("unknown failure"))

	return nil
}

func (c *Container) followLogs(log log15.Logger, buffer host.LogBuffer) error {
	// logStreamMtx only guards the logStreams map. GetStreams and
	// LogMux.Follow block on the container; holding the lock across them
	// stalled every later job on the host, so an omni router roll stayed
	// "starting" until the scale timed out.
	c.l.logStreamMtx.Lock()
	if _, ok := c.l.logStreams[c.job.ID]; ok {
		c.l.logStreamMtx.Unlock()
		return nil
	}
	c.l.logStreamMtx.Unlock()

	log.Info("getting stdout")
	stdout, stderr, initLog, err := c.Client.GetStreams()
	if err != nil {
		log.Error("error getting streams", "err", err)
		return err
	}

	nonblocking := func(file *os.File) (net.Conn, error) {
		// convert to a net.Conn so we do non-blocking I/O on the fd and Close
		// will make calls to Read return straight away (using read(2) would
		// not have this same behaviour, meaning we could potentially read
		// from the stream after we have closed and returned the buffer).
		defer file.Close()
		return net.FileConn(file)
	}

	logStreams := make(map[string]*logmux.LogStream, 3)
	stdoutR, err := nonblocking(stdout)
	if err != nil {
		log.Error("error streaming stdout", "err", err)
		return err
	}
	logStreams["stdout"] = c.l.LogMux.Follow(stdoutR, buffer["stdout"], logagg.MsgIDStdout, c.MuxConfig)

	stderrR, err := nonblocking(stderr)
	if err != nil {
		log.Error("error streaming stderr", "err", err)
		return err
	}
	logStreams["stderr"] = c.l.LogMux.Follow(stderrR, buffer["stderr"], logagg.MsgIDStderr, c.MuxConfig)

	initLogR, err := nonblocking(initLog)
	if err != nil {
		log.Error("error streaming initial log", "err", err)
		return err
	}
	logStreams["initLog"] = c.l.LogMux.Follow(initLogR, buffer["initLog"], logagg.MsgIDInit, c.MuxConfig)
	c.l.logStreamMtx.Lock()
	if _, ok := c.l.logStreams[c.job.ID]; ok {
		c.l.logStreamMtx.Unlock()
		for _, s := range logStreams {
			s.Close()
		}
		return nil
	}
	c.l.logStreams[c.job.ID] = logStreams
	c.l.logStreamMtx.Unlock()

	return nil
}

func (c *Container) cleanup() error {
	log := c.l.Logger.New("fn", "cleanup", "job.id", c.job.ID)
	log.Info("starting cleanup")
	c.closeJobServices()

	c.closeLogStreams(log)

	if c.IP != nil && c.l.bridgeNet != nil {
		if c.l.netpol != nil {
			c.l.netpol.Untrack(c.job, c.IP)
		}
		// Delete the host veth before the address can be reused: the
		// namespace (and so the veth) can outlive the job by minutes.
		c.l.releaseContainerIP(log, c.job.ID, c.IP, c.hostVeths())
	} else {
		// A restored container that failed to reconnect is cleaned up before
		// networking is configured. Drop its veth; ConfigureNetworking holds
		// its address from the job's persisted end time.
		c.l.deleteHostVeths(log, c.IP, c.hostVeths())
	}
	for _, v := range c.job.Config.Volumes {
		if !v.DeleteOnStop {
			continue
		}
		if err := c.l.VolManager.DestroyVolume(v.VolumeID); err != nil {
			log.Error("error destroying volume", "vol.id", v.VolumeID, "err", err)
		}
	}

	if c.RootPath != "" {
		unmountUnder(c.RootPath)
	}
	if c.TmpPath != "" {
		unmountUnder(c.TmpPath)
	}

	// remove the tmpfs volume (which has the same ID as the job)
	if c.job != nil && !useUserNS(c.job) {
		if err := c.l.VolManager.DestroyVolume(c.job.ID); err != nil {
			log.Error("error removing tmpfs volume", "err", err)
		}
	}

	os.RemoveAll(c.TmpPath)
	log.Info("finished cleanup")
	c.l.State.SendCleanupEvent(c.job.ID)
	return nil
}

// logStreamCloseTimeout bounds how long job cleanup and CloseLogs wait for
// one log stream's follow goroutine to return.
var logStreamCloseTimeout = 10 * time.Second

// closeLogStreams takes the job's log streams out of the map under
// logStreamMtx and closes them after unlocking it. Holding the lock across
// LogStream.Close let one stuck stream stop every later job's followLogs on
// the host: a host-infra flannel job stayed "starting" and flynn-host update
// failed on the host-infra step (EDGE-60).
func (c *Container) closeLogStreams(log log15.Logger) {
	c.l.logStreamMtx.Lock()
	streams := c.l.logStreams[c.job.ID]
	delete(c.l.logStreams, c.job.ID)
	c.l.logStreamMtx.Unlock()
	for fd, s := range streams {
		if _, ok := s.CloseTimeout(logStreamCloseTimeout); !ok {
			log.Error("log stream did not close, leaving it", "fd", fd, "timeout", logStreamCloseTimeout)
		}
	}
}

func (c *Container) WaitStop(timeout time.Duration) error {
	job := c.l.State.GetJob(c.job.ID)
	if job.Status == host.StatusDone || job.Status == host.StatusFailed {
		return nil
	}
	select {
	case <-c.done:
		return nil
	case <-time.After(timeout):
		return fmt.Errorf("Timed out: %v", timeout)
	}
}

func (c *Container) Stop() error {
	return stopContainer(c.Signal, c.WaitStop, 30*time.Second)
}

// stopContainer sends SIGTERM, waits up to grace, then sends SIGKILL. The
// SIGKILL RPC often fails because containerinit exits before replying once
// the app dies; that is a successful stop when the job ends shortly after.
func stopContainer(signal func(int) error, waitStop func(time.Duration) error, grace time.Duration) error {
	if err := signal(int(syscall.SIGTERM)); err != nil {
		return err
	}
	if err := waitStop(grace); err == nil {
		return nil
	}
	err := signal(int(syscall.SIGKILL))
	if err == nil {
		return nil
	}
	if waitStop(5*time.Second) == nil {
		return nil
	}
	return err
}

func (l *LibcontainerBackend) Stop(id string) error {
	c, err := l.getContainer(id)
	if err != nil {
		return err
	}
	err = c.Stop()
	if err == rpcplus.ErrShutdown {
		// if the process is disconnected, the stop was probably successful
		err = nil
	}
	return err
}

func (l *LibcontainerBackend) JobExists(id string) bool {
	l.containersMtx.RLock()
	defer l.containersMtx.RUnlock()
	_, ok := l.containers[id]
	return ok
}

func (l *LibcontainerBackend) getContainer(id string) (*Container, error) {
	l.containersMtx.RLock()
	defer l.containersMtx.RUnlock()
	c := l.containers[id]
	if c == nil {
		return nil, errors.New("unknown container")
	}
	return c, nil
}

// waitStartingContainer polls until the container is connected or the job
// leaves "starting". The job record is visible before the container client
// connects, and an interactive attach in that window used to fail the push.
func (l *LibcontainerBackend) waitStartingContainer(id string) (*Container, error) {
	deadline := time.Now().Add(2 * time.Minute)
	for {
		if c, err := l.getContainer(id); err == nil {
			return c, nil
		}
		job := l.State.GetJob(id)
		if job == nil || job.Status != host.StatusStarting || !time.Now().Before(deadline) {
			return nil, host.ErrJobNotRunning
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (l *LibcontainerBackend) ResizeTTY(id string, height, width uint16) error {
	container, err := l.getContainer(id)
	if err != nil {
		return err
	}
	if !container.job.Config.TTY {
		return errors.New("job doesn't have a TTY")
	}
	pty, err := container.GetPtyMaster()
	if err != nil {
		return err
	}
	defer pty.Close()
	return term.SetWinsize(pty.Fd(), &term.Winsize{Height: height, Width: width})
}

func (l *LibcontainerBackend) Signal(id string, sig int) error {
	container, err := l.getContainer(id)
	if err != nil {
		return err
	}
	return container.Signal(sig)
}

func (l *LibcontainerBackend) DiscoverdDeregister(id string) error {
	container, err := l.getContainer(id)
	if err != nil {
		return err
	}
	container.closeJobServices()
	return container.DiscoverdDeregister()
}

func (l *LibcontainerBackend) Attach(req *AttachRequest) (err error) {
	client, err := l.getContainer(req.Job.Job.ID)
	if err != nil {
		interactive := req.Job.Job.Config.TTY || req.Stdin != nil
		if host.AttachWaitsForStartingContainer(req.Job.Status, interactive) {
			client, err = l.waitStartingContainer(req.Job.Job.ID)
			if err != nil {
				return err
			}
		} else if interactive {
			return host.ErrJobNotRunning
		} else if req.Job.Job.Config.DisableLog {
			// if the container has exited and logging was disabled, return EOF
			if req.Attached != nil {
				req.Attached <- struct{}{}
			}
			return io.EOF
		}
	}

	defer func() {
		if client != nil && (req.Job.Job.Config.TTY || req.Stream) && err == io.EOF {
			<-client.done
			job := l.State.GetJob(req.Job.Job.ID)
			if job.Status == host.StatusDone || job.Status == host.StatusCrashed {
				err = ExitError(*job.ExitStatus)
				return
			}
			err = errors.New(*job.Error)
		}
	}()

	if req.Job.Job.Config.TTY {
		pty, err := client.GetPtyMaster()
		if err != nil {
			return err
		}
		defer pty.Close()
		if err := term.SetWinsize(pty.Fd(), &term.Winsize{Height: req.Height, Width: req.Width}); err != nil {
			return err
		}
		if req.Attached != nil {
			req.Attached <- struct{}{}
		}

		done := make(chan struct{}, 2)
		if req.Stdin != nil {
			go func() {
				io.Copy(pty, req.Stdin)
				done <- struct{}{}
			}()
		}
		if req.Stdout != nil {
			out := io.Writer(req.Stdout)
			var ttyLog *logmux.LineWriter
			if !req.Job.Job.Config.DisableLog && l.LogMux != nil && client.MuxConfig != nil {
				cfg := client.MuxConfig
				ttyLog = &logmux.LineWriter{WriteLine: func(line string) {
					l.LogMux.Write(logagg.MsgIDStdout, cfg, line)
				}}
				out = io.MultiWriter(req.Stdout, ttyLog)
			}
			go func() {
				io.Copy(out, pty)
				if ttyLog != nil {
					ttyLog.Flush()
				}
				done <- struct{}{}
			}()
		}

		<-done
		l.Logger.Info("one side of the TTY went away, stopping job", "fn", "attach", "job.id", req.Job.Job.ID)
		client.Stop()
		return io.EOF
	}
	if req.Stdin != nil {
		stdinPipe, err := client.GetStdin()
		if err != nil {
			return err
		}
		go func() {
			io.Copy(stdinPipe, req.Stdin)
			stdinPipe.Close()
		}()
	}

	if req.Job.Job.Config.DisableLog {
		stdout, stderr, initLog, err := client.GetStreams()
		if err != nil {
			return err
		}
		defer stdout.Close()
		defer stderr.Close()
		defer initLog.Close()
		if req.Attached != nil {
			req.Attached <- struct{}{}
		}
		var wg sync.WaitGroup
		cp := func(w io.Writer, r io.Reader) {
			if w == nil {
				w = ioutil.Discard
			}
			wg.Add(1)
			go func() {
				io.Copy(w, r)
				wg.Done()
			}()
		}
		cp(req.InitLog, initLog)
		cp(req.Stdout, stdout)
		cp(req.Stderr, stderr)
		wg.Wait()
		return io.EOF
	}

	if req.Attached != nil {
		req.Attached <- struct{}{}
	}

	ch := make(chan *rfc5424.Message)
	stream, err := l.LogMux.StreamLog(req.Job.Job.Metadata["flynn-controller.app"], req.Job.Job.ID, req.Logs, req.Stream, ch)
	if err != nil {
		return err
	}
	defer stream.Close()

	for msg := range ch {
		var w io.Writer
		switch logutils.StreamType(msg) {
		case logagg.StreamTypeStdout, logagg.StreamTypeSystem:
			w = req.Stdout
		case logagg.StreamTypeStderr:
			w = req.Stderr
		case logagg.StreamTypeInit:
			w = req.InitLog
		}
		if w == nil {
			continue
		}
		if _, err := w.Write(append(msg.Msg, '\n')); err != nil {
			return nil
		}
	}

	return io.EOF
}

func (l *LibcontainerBackend) Cleanup(except []string) error {
	log := l.Logger.New("fn", "Cleanup")
	shouldSkip := func(id string) bool {
		for _, s := range except {
			if id == s {
				return true
			}
		}
		return false
	}
	l.containersMtx.Lock()
	ids := make([]string, 0, len(l.containers))
	for id := range l.containers {
		if shouldSkip(id) {
			continue
		}
		ids = append(ids, id)
	}
	l.containersMtx.Unlock()
	log.Info("starting cleanup", "count", len(ids))
	errs := make(chan error)
	for _, id := range ids {
		go func(id string) {
			log.Info("stopping job", "job.id", id)
			err := l.Stop(id)
			if err != nil {
				log.Error("error stopping job", "job.id", id, "err", err)
			}
			errs <- err
		}(id)
	}
	var err error
	for i := 0; i < len(ids); i++ {
		stopErr := <-errs
		if stopErr != nil {
			err = stopErr
		}
	}
	log.Info("finished")
	return err
}

type libcontainerGlobalState struct {
	NetworkConfig   *host.NetworkConfig
	DiscoverdConfig *host.DiscoverdConfig
}

func (l *LibcontainerBackend) persistGlobalState() error {
	data, _ := json.Marshal(l.globalState)
	return l.State.PersistBackendGlobalState(data)
}

/*
Loads a series of jobs, and reconstructs whatever additional backend state was saved.

This may include reconnecting rpc systems and communicating with containers
(thus this may take a significant moment; it's not just deserializing).
*/
func (l *LibcontainerBackend) UnmarshalState(jobs map[string]*host.ActiveJob, jobBackendStates map[string][]byte, backendGlobalState []byte, buffers host.LogBuffers) error {
	log := l.Logger.New("fn", "UnmarshalState")
	containers := make(map[string]*Container)
	for k, v := range jobBackendStates {
		container := &Container{}
		if err := json.Unmarshal(v, container); err != nil {
			return fmt.Errorf("failed to deserialize backed container state: %s", err)
		}
		if container.MuxConfig == nil {
			container.MuxConfig = &logmux.Config{}
		}
		container.MuxConfig.HostID = l.State.id
		c, err := l.factory.Load(container.ID)
		if err != nil {
			// After a hard reboot the runc state files are often empty or
			// gone. Skip them so the host daemon can start; persistent jobs
			// (discoverd, flannel) resurrect once Restore sees JobExists=false.
			log.Error("skipping container after restore; state missing or corrupt", "container.id", container.ID, "job.id", k, "err", err)
			if j, ok := jobs[k]; ok {
				l.State.SetStatusFailed(j.Job.ID, fmt.Errorf("error loading container state: %s", err))
			}
			continue
		}
		container.container = c
		containers[k] = container
	}
	readySignals := make(map[string]chan error)
	// for every job with a matching container, attempt to restablish a connection
	for _, j := range jobs {
		container, ok := containers[j.Job.ID]
		if !ok {
			continue
		}
		container.l = l
		container.job = j.Job
		container.done = make(chan struct{})
		container.MuxConfig.AppID = j.Job.Metadata["flynn-controller.app"]
		container.MuxConfig.JobType = j.Job.Metadata["flynn-controller.type"]
		container.MuxConfig.JobID = j.Job.ID
		container.MuxConfig.JobName = host.JobShortName(j.Job)
		readySignals[j.Job.ID] = make(chan error, 1)
		go container.watch(readySignals[j.Job.ID], buffers[j.Job.ID])
	}
	// gather connection attempts and finish reconstruction if success.  failures will time out.
	for _, j := range jobs {
		if _, ok := containers[j.Job.ID]; !ok {
			continue
		}
		if err := <-readySignals[j.Job.ID]; err != nil {
			log.Error("failed to reconnect to container after restore", "job.id", j.Job.ID, "err", err)
			l.State.SetStatusFailed(j.Job.ID, err)
			delete(readySignals, j.Job.ID)
			continue
		}
		log.Info("reconnected to running container", "job.id", j.Job.ID)
	}
	if len(backendGlobalState) > 0 {
		state := &libcontainerGlobalState{}
		if err := json.Unmarshal(backendGlobalState, state); err != nil {
			return err
		}
		log.Info("using stored global backend config")

		if state.NetworkConfig != nil && state.NetworkConfig.Subnet != "" {
			cfg := *state.NetworkConfig
			if cfg.JobID == "" {
				cfg.JobID = runningSystemJobID(jobs, "flannel", "app")
			}
			if cfg.JobID != "" {
				if _, ok := readySignals[cfg.JobID]; ok {
					log.Info("using stored network config", "job.id", cfg.JobID)
					go l.host.ConfigureNetworking(&cfg)
				} else {
					// After a reboot the flannel container is gone; still bring
					// the bridge up so overlay jobs can start while flannel
					// itself is being resurrected.
					log.Info("re-applying stored network config; flannel job isn't running", "job.id", cfg.JobID, "subnet", cfg.Subnet)
					go l.host.ConfigureNetworking(&cfg)
				}
			} else {
				// Subnet is persisted but the flannel job id was not (common after
				// notify races). Re-apply networking so jobs blocked on
				// networkConfigured can start after a daemon restart.
				log.Info("re-applying stored network config without flannel job", "subnet", cfg.Subnet)
				go l.host.ConfigureNetworking(&cfg)
			}
		}

		if state.DiscoverdConfig != nil && state.DiscoverdConfig.URL != "" {
			cfg := *state.DiscoverdConfig
			if cfg.JobID == "" {
				cfg.JobID = runningSystemJobID(jobs, "discoverd", "app")
			}
			// Connect only if the discoverd container actually came back.
			// After a reboot it is gone; ConfigureDiscoverd Fatals on
			// connection-refused and kills the host before resurrect()
			// can start a new discoverd. The resurrected job POSTs
			// /host/discoverd when it is ready.
			if cfg.JobID != "" {
				if _, ok := readySignals[cfg.JobID]; ok {
					log.Info("using stored discoverd config", "job.id", cfg.JobID)
					go l.host.ConfigureDiscoverd(&cfg)
				} else {
					log.Info("got stored discoverd config, but associated job isn't running", "job.id", cfg.JobID)
				}
			} else {
				log.Info("got stored discoverd config, but no discoverd job is running")
			}
		}
	} else {
		log.Info("no stored global backend config")

	}
	return nil
}

// runningSystemJobID returns a running system job ID for the given app/type.
func runningSystemJobID(jobs map[string]*host.ActiveJob, app, typ string) string {
	for _, j := range jobs {
		if j.Status != host.StatusRunning && j.Status != host.StatusStarting {
			continue
		}
		if j.Job.Metadata["flynn-controller.app_name"] == app && j.Job.Metadata["flynn-controller.type"] == typ {
			return j.Job.ID
		}
	}
	return ""
}

func (l *LibcontainerBackend) SetDiscoverdConfig(config *host.DiscoverdConfig) {
	l.globalStateMtx.Lock()
	l.globalState.DiscoverdConfig = config
	l.persistGlobalState()
	l.globalStateMtx.Unlock()
}

func (l *LibcontainerBackend) SetNetworkConfig(config *host.NetworkConfig) {
	l.globalStateMtx.Lock()
	l.globalState.NetworkConfig = config
	l.persistGlobalState()
	l.globalStateMtx.Unlock()
}

func (l *LibcontainerBackend) MarshalJobState(jobID string) ([]byte, error) {
	l.containersMtx.RLock()
	defer l.containersMtx.RUnlock()
	if associatedState, exists := l.containers[jobID]; exists {
		return json.Marshal(associatedState)
	}
	return nil, nil
}

// openLogsTimeout is how long OpenLogs waits for the containers. One that answers later is
// still followed then.
var openLogsTimeout = 10 * time.Second

// OpenLogs follows the logs of all containers. The init of a container that hangs does not
// answer, or not for a long time. So it asks without containersMtx, which each new job needs,
// and goes on without the container. The same goes for one that returns an error.
func (l *LibcontainerBackend) OpenLogs(buffers host.LogBuffers) error {
	l.containersMtx.RLock()
	containers := maps.Clone(l.containers)
	l.containersMtx.RUnlock()

	log := l.Logger.New("fn", "OpenLogs")
	followed := make(chan string, len(containers))
	waiting := make(map[string]struct{}, len(containers))
	for id, c := range containers {
		if !c.followsLogs() {
			continue
		}
		waiting[id] = struct{}{}
		go func() {
			c.followLogs(log.New("job.id", id), buffers[id]) // logs its error
			followed <- id
		}()
	}
	timeout := time.After(openLogsTimeout)
	for len(waiting) > 0 {
		select {
		case id := <-followed:
			delete(waiting, id)
		case <-timeout:
			log.Error("some containers do not answer, going on without their logs", "job.ids", slices.Sorted(maps.Keys(waiting)))
			return nil
		}
	}
	return nil
}

// followsLogs is whether the output of the job goes to the logs from a pipe.
func (c *Container) followsLogs() bool {
	return !c.job.Config.DisableLog && !c.job.Config.TTY
}

func (l *LibcontainerBackend) CloseLogs() (host.LogBuffers, error) {
	log := l.Logger.New("fn", "CloseLogs")
	l.logStreamMtx.Lock()
	all := l.logStreams
	l.logStreams = make(map[string]map[string]*logmux.LogStream)
	l.logStreamMtx.Unlock()
	buffers := make(host.LogBuffers, len(all))
	for id, streams := range all {
		log.Info("closing", "job.id", id)
		buffer := make(host.LogBuffer, len(streams))
		for fd, stream := range streams {
			buf, ok := stream.CloseTimeout(logStreamCloseTimeout)
			if !ok {
				log.Error("log stream did not close, handing over no buffer", "job.id", id, "fd", fd)
			}
			buffer[fd] = buf
		}
		buffers[id] = buffer
	}
	return buffers, nil
}

func bindMount(src, dest string, writeable bool) *configs.Mount {
	flags := syscall.MS_BIND | syscall.MS_REC | syscall.MS_NOSUID | syscall.MS_NODEV
	if !writeable {
		flags |= syscall.MS_RDONLY
	}
	return &configs.Mount{
		Source:      src,
		Destination: dest,
		Device:      "bind",
		Flags:       flags,
	}
}

// lockUntrustedJob strips host-escape knobs a tenant release can set
// (CAP_SYS_ADMIN, host binds, device profiles, writable cgroups, host net/PID).
// Host-trusted jobs are unchanged. Data-plane engines are system apps but are
// not host-trusted; their /data volume is not a bind mount and stays. Build
// jobs keep Flynn-applied extra caps and a writable cgroup, but cannot bring
// their own cap list, device profiles, or runtime-socket binds.
func lockUntrustedJob(job *host.Job) {
	if job == nil || netpolicy.HostTrusted(job) {
		return
	}
	job.Config.HostNetwork = false
	job.Config.HostPIDNamespace = false
	job.Profiles = nil
	job.Config.AllowedDevices = nil
	job.Config.AutoCreatedDevices = nil
	job.Config.LinuxCapabilities = nil
	if netpolicy.IsBuildJob(job) {
		job.Config.WriteableCgroups = true
		job.Config.Mounts = filterSafeJobMounts(job.Config.Mounts)
		return
	}
	job.Config.WriteableCgroups = false
	job.Config.Mounts = nil
}

func filterSafeJobMounts(mounts []host.Mount) []host.Mount {
	if len(mounts) == 0 {
		return nil
	}
	out := make([]host.Mount, 0, len(mounts))
	for _, m := range mounts {
		if unsafeHostBind(m) {
			continue
		}
		out = append(out, m)
	}
	return out
}

func unsafeHostBind(m host.Mount) bool {
	if m.Device != "" && m.Device != "bind" {
		return false
	}
	src := filepath.Clean(m.Target)
	if src == "" || src == "." || src == "/" {
		return true
	}
	base := filepath.Base(src)
	if strings.Contains(base, ".sock") {
		return true
	}
	for _, p := range []string{
		"/var/run", "/run", "/etc", "/root", "/var/lib/flynn",
		"/proc", "/sys", "/dev", "/boot", "/lib/modules", "/usr/lib/modules",
	} {
		if src == p || strings.HasPrefix(src, p+"/") {
			return true
		}
	}
	return false
}

// buildJobExtraCapabilities lists the Linux capabilities granted to build jobs
// (dockerbuilder/slugbuilder) on top of the defaults. CAP_MKNOD/CAP_SYS_CHROOT
// are needed to extract and chroot into rootfs tarballs; CAP_SYS_ADMIN,
// CAP_NET_ADMIN and CAP_NET_RAW are needed by BuildKit's nested runc (bind
// mounts, cgroup v2 eBPF device filter, and the default RUN-step cap set).
func buildJobExtraCapabilities() []string {
	return []string{"CAP_MKNOD", "CAP_SYS_CHROOT", "CAP_SYS_ADMIN", "CAP_NET_ADMIN", "CAP_NET_RAW"}
}

// cgroupsReadonly reports whether /sys/fs/cgroup should be mounted read-only for
// a job. Build jobs (BuildKit's nested runc manages its own cgroup subtree) and
// system jobs that opt into WriteableCgroups get a writable mount; every other
// job gets read-only cgroups so it cannot manipulate its own resource limits
// (SEC-011).
// cgroupsReadonly: build jobs always get a writable (private) cgroup; any
// other job only when it asks and is host-trusted (netpolicy.Classify).
func cgroupsReadonly(job *host.Job) bool {
	t := netpolicy.Classify(job)
	if t.Build {
		return false
	}
	return !job.Config.WriteableCgroups || !t.HostTrusted
}

func exposeContainerDiff(job *host.Job) bool {
	return netpolicy.ClassifyJob(job) != netpolicy.ClassUser
}

func copyFileMode(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Chmod(dst, mode)
}

// userJobInitEnv asks containerinit not to copy DISCOVERD into the workload
// and not to register HTTP backends; flynn-host does that instead.
func userJobInitEnv(job *host.Job) map[string]string {
	if netpolicy.ClassifyJob(job) != netpolicy.ClassUser {
		return nil
	}
	return map[string]string{
		containerinit.HideDiscoverdEnv:      "1",
		containerinit.HostRegistersServices: "1",
	}
}

func (c *Container) noteHardOOM() {
	if c == nil {
		return
	}
	c.oomOnce.Do(func() {
		if c.l != nil && c.l.LogMux != nil {
			c.l.LogMux.Write(logagg.MsgIDSystem, c.MuxConfig, hardMemoryLimitLog)
		}
		if c.l != nil && c.l.host != nil && c.l.host.webhookDispatcher != nil && c.job != nil {
			c.l.host.webhookDispatcher.Send(host.CodeMemoryHard, "Hard memory limit exceeded (OOM kill)", host.SeverityCritical, c.job.ID, nil, map[string]string{
				"soft_limit_bytes": fmt.Sprintf("%d", c.softLimitBytes),
			})
		}
	})
}

// subscribeOOM watches for cgroup OOM kills. libcontainer NotifyOOM uses
// cgroup v1 memory.oom_control; on the unified hierarchy we poll memory.events.
func (c *Container) subscribeOOM() (<-chan struct{}, error) {
	if c.container != nil {
		if ch, err := c.container.NotifyOOM(); err == nil {
			return ch, nil
		}
	}
	dir := findExistingDir(jobCgroupCandidates(c.job.Partition, c.job.ID))
	if dir == "" {
		return nil, fmt.Errorf("cgroup directory not found for job %s", c.job.ID)
	}
	eventsPath := memoryEventsPath(dir)
	if _, err := os.Stat(eventsPath); err == nil {
		return watchMemoryEvents(eventsPath, oomEventPollInterval, c.done)
	}
	if _, err := os.Stat(memoryOOMControlPath(dir)); err != nil {
		return nil, fmt.Errorf("open %s: %w", memoryOOMControlPath(dir), err)
	}
	return nil, fmt.Errorf("cgroup v1 oom_control present but NotifyOOM failed for %s", dir)
}

// monitorMemoryUsage periodically checks memory usage and logs when soft limit is exceeded
func (c *Container) monitorMemoryUsage(log log15.Logger) {
	if c.softLimitBytes == 0 {
		return
	}

	ticker := time.NewTicker(5 * time.Second) // Check every 5 seconds
	defer ticker.Stop()

	for {
		select {
		case <-c.done:
			return
		case <-ticker.C:
			if c.container == nil {
				continue
			}

			stats, err := c.container.Stats()
			if err != nil {
				// Container may have exited, stop monitoring
				return
			}

			if stats.CgroupStats == nil {
				continue
			}

			memUsage := stats.CgroupStats.MemoryStats.Usage.Usage
			if memUsage > c.softLimitBytes && !c.softLimitLogged {
				if c.l.LogMux != nil {
					c.l.LogMux.Write(logagg.MsgIDSystem, c.MuxConfig, fmt.Sprintf(
						"Soft memory limit exceeded (%d of %d bytes, %.0f%%)",
						memUsage, c.softLimitBytes, float64(memUsage)*100.0/float64(c.softLimitBytes),
					))
				}
				c.softLimitLogged = true
				if wd := c.l.host.webhookDispatcher; wd != nil {
					wd.Send(host.CodeMemorySoft, "Soft memory limit exceeded", host.SeverityWarning, c.job.ID, nil, map[string]string{
						"usage_bytes":      fmt.Sprintf("%d", memUsage),
						"soft_limit_bytes": fmt.Sprintf("%d", c.softLimitBytes),
						"usage_percent":    fmt.Sprintf("%.1f", float64(memUsage)*100.0/float64(c.softLimitBytes)),
					})
				}
			} else if memUsage <= c.softLimitBytes && c.softLimitLogged {
				// Memory usage dropped below soft limit, reset flag
				c.softLimitLogged = false
			}
		}
	}
}

// jobPidsLimit returns the cgroup pids.max for a job. System and build jobs
// share the default: 4096 is well above postgres workers + connections and
// BuildKit nested runc / parallel compile. Override with max_procs.
func jobPidsLimit(job *host.Job) int64 {
	if job == nil {
		return resource.DefaultPidsLimit
	}
	return resource.PidsLimit(job.Resources)
}

func milliCPUToShares(milliCPU uint64) uint64 {
	// Taken from lmctfy https://github.com/google/lmctfy/blob/master/lmctfy/controllers/cpu_controller.cc
	const (
		minShares     = 2
		sharesPerCPU  = 1024
		milliCPUToCPU = 1000
	)

	if milliCPU == 0 {
		// zero shares is invalid, 2 is the minimum
		return minShares
	}
	// Conceptually (milliCPU / milliCPUToCPU) * sharesPerCPU, but factored to improve rounding.
	shares := (milliCPU * sharesPerCPU) / milliCPUToCPU
	if shares < minShares {
		return minShares
	}
	return shares
}

const cgroupRoot = "/sys/fs/cgroup"

// probeBuildJobMemoryLimit reports whether memory.max can be written for a
// cgroup at the location libcontainer creates build-job container cgroups.
// On cgroup v2, libcontainer joins absolute configs.Cgroup.Path values under
// filepath.Base(mnt) of the cgroup mountpoint, which on the unified hierarchy
// resolves to /sys/fs/cgroup/cgroup/<inner>. The "user" partition is the
// default home for build jobs.
//
// Returns false when the memory controller is not enabled in the parent
// cgroup's subtree_control (the typical situation on GitHub Actions runners
// where flynn-host's parent slice has no memory delegation).
func probeBuildJobMemoryLimit() bool {
	probeDir := filepath.Join(cgroupRoot, "cgroup", "flynn", "user", ".probe-mem-limit")
	if err := os.MkdirAll(probeDir, 0755); err != nil {
		return false
	}
	defer os.Remove(probeDir)
	if err := ioutil.WriteFile(filepath.Join(probeDir, "memory.max"), []byte("max"), 0644); err != nil {
		return false
	}
	return true
}

func setupCGroups(partitions map[string]int64) error {
	// cgroups v2 uses a unified hierarchy - all controllers are under /sys/fs/cgroup
	// We need to enable the controllers we want for our subtree

	// Create the flynn parent cgroup
	flynnPath := filepath.Join(cgroupRoot, "flynn")
	if err := os.MkdirAll(flynnPath, 0755); err != nil {
		return fmt.Errorf("error creating flynn cgroup: %s", err)
	}

	// Enable controllers for the flynn subtree by writing to the parent's cgroup.subtree_control
	// We need to enable: cpu, cpuset, memory, io (replaces blkio), pids
	controllers := "+cpu +cpuset +memory +io +pids"
	if err := ioutil.WriteFile(filepath.Join(cgroupRoot, "cgroup.subtree_control"), []byte(controllers), 0644); err != nil {
		// Not all controllers may be available, try to continue
		// Some controllers might already be enabled or not available
	}

	// Also enable controllers for flynn's children
	if err := ioutil.WriteFile(filepath.Join(flynnPath, "cgroup.subtree_control"), []byte(controllers), 0644); err != nil {
		// Not all controllers may be available, try to continue
	}

	for name, shares := range partitions {
		if err := createCGroupPartition(name, shares); err != nil {
			return err
		}
	}
	return nil
}

func createCGroupPartition(name string, cpuShares int64) error {
	// cgroups v2 uses a unified hierarchy
	partitionPath := filepath.Join(cgroupRoot, "flynn", name)
	if err := os.MkdirAll(partitionPath, 0755); err != nil {
		return fmt.Errorf("error creating partition cgroup: %s", err)
	}

	// Set up cpuset - read from cpuset.cpus.effective and cpuset.mems.effective
	flynnPath := filepath.Join(cgroupRoot, "flynn")
	for _, param := range []string{"cpuset.cpus", "cpuset.mems"} {
		effectiveParam := param + ".effective"
		// First check if flynn parent has values set
		data, err := ioutil.ReadFile(filepath.Join(flynnPath, effectiveParam))
		if err != nil {
			// Try reading from root cgroup
			data, err = ioutil.ReadFile(filepath.Join(cgroupRoot, effectiveParam))
			if err != nil {
				return fmt.Errorf("error reading cgroup param %s: %s", effectiveParam, err)
			}
		}
		if len(bytes.TrimSpace(data)) == 0 {
			// Read from root effective values
			data, err = ioutil.ReadFile(filepath.Join(cgroupRoot, effectiveParam))
			if err != nil {
				return fmt.Errorf("error reading root cgroup param %s: %s", effectiveParam, err)
			}
		}

		// Write cpuset.cpus and cpuset.mems to the partition (not the .effective version)
		if err := ioutil.WriteFile(filepath.Join(partitionPath, param), bytes.TrimSpace(data), 0644); err != nil {
			return fmt.Errorf("error writing cgroup param %s: %s", param, err)
		}
	}

	// cpu.shares is replaced by cpu.weight in cgroups v2
	// cpu.shares range: 2-262144, default 1024
	// cpu.weight range: 1-10000, default 100
	// Conversion: weight = 1 + ((shares - 2) * 9999) / 262142
	// Simplified: weight ≈ shares * 100 / 1024
	cpuWeight := (cpuShares * 100) / 1024
	if cpuWeight < 1 {
		cpuWeight = 1
	}
	if cpuWeight > 10000 {
		cpuWeight = 10000
	}
	if err := ioutil.WriteFile(filepath.Join(partitionPath, "cpu.weight"), strconv.AppendInt(nil, cpuWeight, 10), 0644); err != nil {
		return fmt.Errorf("error writing cgroup param cpu.weight: %s", err)
	}

	// Enable controllers for container cgroups that will be created under this partition
	// This is critical - without this, container cgroups won't have access to controllers
	controllers := "+cpu +cpuset +memory +io +pids"
	if err := ioutil.WriteFile(filepath.Join(partitionPath, "cgroup.subtree_control"), []byte(controllers), 0644); err != nil {
		// Log but don't fail - some controllers might not be available
		// The cpuset controller is the most important one for container creation
	}

	return nil
}

type Tmpfs struct {
	Path string
	Size int64
}

func (t *Tmpfs) Delete() error {
	return os.Remove(t.Path)
}

func createTmpfs(size int64) (*Tmpfs, error) {
	f, err := ioutil.TempFile("", "flynn-ext2-")
	if err != nil {
		return nil, err
	}
	defer f.Close()

	if err := f.Truncate(size); err != nil {
		return nil, err
	}

	cmd := exec.Command("mkfs.ext2", "-F", "-L", "rootfs", "-m", "0", f.Name())
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("error creating ext2 filesystem: %s: %s", err, out)
	}

	return &Tmpfs{Path: f.Name(), Size: size}, nil
}

func forceMemoryOvercommit() error {
	path := "/proc/sys/vm/overcommit_memory"
	data, err := ioutil.ReadFile(path)
	if err != nil {
		return err
	}
	if !bytes.HasPrefix(data, []byte("1")) {
		if err := ioutil.WriteFile(path, []byte("1"), 0640); err != nil {
			return fmt.Errorf("error forcing overcommit: %s", err)
		}
	}
	return nil
}

// cpuSample is the previous cumulative CPU reading for one container, used to
// derive cpu_usage_percent from cgroup cpuacct's monotonic total counter.
type cpuSample struct {
	ns uint64
	t  time.Time
}

// cpuPercentDelta returns CPU usage as a percentage of one core between the
// previously recorded sample for `id` and the current reading. Values can
// exceed 100% on multi-core hosts (one container saturating two cores reports
// 200%). The first call for a container records the baseline and returns 0.
// A non-monotonic counter (e.g. cgroup reset) also resets the baseline.
func (l *LibcontainerBackend) cpuPercentDelta(id string, ns uint64, now time.Time) float64 {
	l.cpuSampleMtx.Lock()
	defer l.cpuSampleMtx.Unlock()
	prev, ok := l.cpuSamples[id]
	l.cpuSamples[id] = cpuSample{ns: ns, t: now}
	if !ok || ns < prev.ns {
		return 0
	}
	elapsed := now.Sub(prev.t).Nanoseconds()
	if elapsed <= 0 {
		return 0
	}
	return float64(ns-prev.ns) / float64(elapsed) * 100
}

// GetJobStats returns runtime resource usage stats for a specific job/container.
func (l *LibcontainerBackend) GetJobStats(id string) (*host.ContainerStats, error) {
	l.containersMtx.RLock()
	container, ok := l.containers[id]
	l.containersMtx.RUnlock()

	if !ok {
		return nil, fmt.Errorf("job not found: %s", id)
	}

	if container.container == nil {
		return nil, fmt.Errorf("container not initialized for job: %s", id)
	}

	stats, err := container.container.Stats()
	if err != nil {
		return nil, fmt.Errorf("error getting container stats: %s", err)
	}

	result := &host.ContainerStats{
		JobID:                id,
		Timestamp:            time.Now(),
		MemorySoftLimitBytes: container.softLimitBytes,
	}

	// CPU stats
	if stats.CgroupStats != nil {
		cpuStats := stats.CgroupStats.CpuStats
		result.CPUUsageNanoseconds = cpuStats.CpuUsage.TotalUsage
		result.CPUThrottledPeriods = cpuStats.ThrottlingData.ThrottledPeriods
		result.CPUThrottledTimeNs = cpuStats.ThrottlingData.ThrottledTime
		result.CPUUsagePercent = l.cpuPercentDelta(id, result.CPUUsageNanoseconds, result.Timestamp)

		// Memory stats
		memStats := stats.CgroupStats.MemoryStats
		result.MemoryUsageBytes = memStats.Usage.Usage
		result.MemoryLimitBytes = host.ReportedMemoryLimit(memStats.Usage.Limit)
		result.MemoryMaxUsage = memStats.Usage.MaxUsage
		result.MemoryCacheBytes = memStats.Cache

		// Get RSS from detailed stats if available
		if rss, ok := memStats.Stats["rss"]; ok {
			result.MemoryRSSBytes = rss
		}

		// PIDs stats
		result.PIDsCurrent = stats.CgroupStats.PidsStats.Current
		result.PIDsLimit = stats.CgroupStats.PidsStats.Limit

		// I/O stats - aggregate Read and Write operations
		for _, entry := range stats.CgroupStats.BlkioStats.IoServiceBytesRecursive {
			switch entry.Op {
			case "Read":
				result.IOReadBytes += entry.Value
			case "Write":
				result.IOWriteBytes += entry.Value
			}
		}
	}

	// Network stats - aggregate across all interfaces
	for _, iface := range stats.Interfaces {
		result.NetworkRxBytes += iface.RxBytes
		result.NetworkTxBytes += iface.TxBytes
		result.NetworkRxPackets += iface.RxPackets
		result.NetworkTxPackets += iface.TxPackets
	}

	return result, nil
}

// GetAllJobsStats returns runtime resource usage stats for all jobs/containers on this host.
func (l *LibcontainerBackend) GetAllJobsStats() (*host.AllJobsStats, error) {
	l.containersMtx.RLock()
	containerIDs := make([]string, 0, len(l.containers))
	for id := range l.containers {
		containerIDs = append(containerIDs, id)
	}
	l.containersMtx.RUnlock()

	result := &host.AllJobsStats{
		HostID:    l.host.id,
		Timestamp: time.Now(),
		Jobs:      make([]*host.ContainerStats, 0, len(containerIDs)),
	}

	for _, id := range containerIDs {
		stats, err := l.GetJobStats(id)
		if err != nil {
			// Skip containers that error (may have exited)
			continue
		}
		result.Jobs = append(result.Jobs, stats)
	}

	return result, nil
}

// GetHostStats returns aggregated resource usage stats for the host.
func (l *LibcontainerBackend) GetHostStats() (*host.HostResourceStats, error) {
	result := &host.HostResourceStats{
		HostID:    l.host.id,
		Timestamp: time.Now(),
	}

	// CPU count
	result.CPUCount = runtime.NumCPU()

	// Host CPU% from /proc/stat. The first sample is a baseline and reports 0.
	if err := l.readHostCPU(result); err != nil && l.Logger != nil {
		l.Logger.Warn("error reading host cpu stats", "err", err)
	}

	// Memory stats from /proc/meminfo
	if err := l.readMemInfo(result); err != nil {
		return nil, fmt.Errorf("error reading memory info: %s", err)
	}

	// Load average from /proc/loadavg
	if err := l.readLoadAvg(result); err != nil {
		return nil, fmt.Errorf("error reading load average: %s", err)
	}

	// Uptime from /proc/uptime
	if err := l.readUptime(result); err != nil {
		return nil, fmt.Errorf("error reading uptime: %s", err)
	}

	// Disk stats for the host root filesystem
	if err := fillDiskStats(result); err != nil && l.Logger != nil {
		l.Logger.Warn("error reading host disk stats", "err", err)
	}

	// Network stats from /proc/net/dev
	if err := l.readNetStats(result); err != nil {
		// Non-fatal, just log
	}

	// Job counts
	l.containersMtx.RLock()
	result.TotalJobsCount = len(l.containers)
	runningCount := 0
	for _, c := range l.containers {
		if c.container != nil {
			status, err := c.container.Status()
			if err == nil && status == libcontainer.Running {
				runningCount++
			}
		}
	}
	l.containersMtx.RUnlock()
	result.RunningJobsCount = runningCount

	return result, nil
}

// readMemInfo reads memory statistics from /proc/meminfo
func (l *LibcontainerBackend) readMemInfo(stats *host.HostResourceStats) error {
	data, err := ioutil.ReadFile("/proc/meminfo")
	if err != nil {
		return err
	}

	lines := strings.Split(string(data), "\n")
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}

		// Values in /proc/meminfo are in kB
		value, _ := strconv.ParseUint(fields[1], 10, 64)
		value *= 1024 // Convert to bytes

		switch fields[0] {
		case "MemTotal:":
			stats.MemoryTotalBytes = value
		case "MemFree:":
			stats.MemoryFreeBytes = value
		case "MemAvailable:":
			stats.MemoryAvailableBytes = value
		case "Buffers:":
			stats.MemoryBuffersBytes = value
		case "Cached:":
			stats.MemoryCachedBytes = value
		}
	}

	stats.MemoryUsedBytes = stats.MemoryTotalBytes - stats.MemoryAvailableBytes

	return nil
}

// readLoadAvg reads load average from /proc/loadavg
func (l *LibcontainerBackend) readLoadAvg(stats *host.HostResourceStats) error {
	data, err := ioutil.ReadFile("/proc/loadavg")
	if err != nil {
		return err
	}

	fields := strings.Fields(string(data))
	if len(fields) >= 3 {
		stats.LoadAvg1, _ = strconv.ParseFloat(fields[0], 64)
		stats.LoadAvg5, _ = strconv.ParseFloat(fields[1], 64)
		stats.LoadAvg15, _ = strconv.ParseFloat(fields[2], 64)
	}

	return nil
}

// readUptime reads uptime from /proc/uptime
func (l *LibcontainerBackend) readUptime(stats *host.HostResourceStats) error {
	data, err := ioutil.ReadFile("/proc/uptime")
	if err != nil {
		return err
	}

	fields := strings.Fields(string(data))
	if len(fields) >= 1 {
		stats.UptimeSeconds, _ = strconv.ParseFloat(fields[0], 64)
	}

	return nil
}

// readNetStats reads network statistics from /proc/net/dev
func (l *LibcontainerBackend) readNetStats(stats *host.HostResourceStats) error {
	data, err := ioutil.ReadFile("/proc/net/dev")
	if err != nil {
		return err
	}

	lines := strings.Split(string(data), "\n")
	for _, line := range lines {
		// Skip header lines
		if strings.Contains(line, "|") || strings.TrimSpace(line) == "" {
			continue
		}

		// Skip loopback interface
		if strings.HasPrefix(strings.TrimSpace(line), "lo:") {
			continue
		}

		fields := strings.Fields(line)
		if len(fields) < 10 {
			continue
		}

		// Format: iface: rx_bytes rx_packets rx_errs rx_drop ... tx_bytes tx_packets tx_errs tx_drop ...
		rxBytes, _ := strconv.ParseUint(fields[1], 10, 64)
		rxPackets, _ := strconv.ParseUint(fields[2], 10, 64)
		txBytes, _ := strconv.ParseUint(fields[9], 10, 64)
		txPackets, _ := strconv.ParseUint(fields[10], 10, 64)

		stats.NetworkRxBytes += rxBytes
		stats.NetworkRxPackets += rxPackets
		stats.NetworkTxBytes += txBytes
		stats.NetworkTxPackets += txPackets
	}

	return nil
}
