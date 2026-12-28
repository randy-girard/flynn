package main

import (
	"errors"
	"net/http"
	"path/filepath"
	"time"

	"github.com/julienschmidt/httprouter"
	"github.com/opencontainers/runc/libcontainer/configs"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/host/secretskey"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/cluster"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/netpolicy"
)

// secretsKeyMounts is the directory with the master keys of the stored secrets, for the jobs
// of the controller that need them and for no other job (CORE-69). It is a part of neither
// the env nor the config of the job, which the host API shows. The job gets the directory
// before there is a key too, and sees the key when it comes.
func (h *Host) secretsKeyMounts(job *host.Job) []*configs.Mount {
	if h == nil || h.secretsKey == nil || !netpolicy.GetsSecretsKey(job) {
		return nil
	}
	dir := h.secretsKey.JobDir()
	if dir == "" {
		return nil
	}
	return []*configs.Mount{bindMount(dir, filepath.Dir(secretskey.JobFile), false)}
}

// GetSecretsKey names the keys of this host. No route of the host API returns a key.
func (h *jobAPI) GetSecretsKey(w http.ResponseWriter, _ *http.Request, _ httprouter.Params) {
	set, err := h.host.secretsKey.Load()
	info := set.Info()
	if err != nil {
		info.Error = err.Error()
	}
	httphelper.JSON(w, 200, info)
}

// PutSecretsKey takes the keys of the cluster from the operator or from another host.
func (h *jobAPI) PutSecretsKey(w http.ResponseWriter, req *http.Request, _ httprouter.Params) {
	var in host.SecretsKeyFile
	if err := httphelper.DecodeJSON(req, &in); err != nil {
		httphelper.Error(w, err)
		return
	}
	set, err := secretskey.Parse([]byte(in.File))
	if err != nil {
		httphelper.ValidationError(w, "file", err.Error())
		return
	}
	if err := h.host.secretsKey.Put(set, in.Replace...); err != nil {
		var conflict *secretskey.ConflictError
		if errors.As(err, &conflict) {
			httphelper.ConflictError(w, err.Error())
			return
		}
		h.host.log.Error("cannot store the secrets key", "err", err)
		httphelper.Error(w, err)
		return
	}
	h.host.log.Info("stored the secrets key", "key.ids", set.KeyIDs(), "generation", set.Generation)
	httphelper.JSON(w, 200, set.Info())
}

const secretsKeySyncInterval = 15 * time.Second

// syncSecretsKey brings the keys of this host to a host that joins, and to one that was down
// when they changed.
func (h *Host) syncSecretsKey() {
	hc := &http.Client{Timeout: 10 * time.Second}
	s := &secretskey.Syncer{Store: h.secretsKey, Log: h.log.New("component", "secrets-key"), Hosts: func() ([]secretskey.Host, error) {
		instances, err := discoverd.NewService("flynn-host").Instances()
		return h.secretsKeyPeers(instances, hc), err
	}}
	for range time.Tick(secretsKeySyncInterval) {
		s.Sync()
	}
}

// secretsKeyPeers are the other hosts. Without a host API key there is no peer: the keys
// never go to a host that takes them from everybody.
func (h *Host) secretsKeyPeers(instances []*discoverd.Instance, hc *http.Client) (peers []secretskey.Host) {
	key := h.currentAuthKey()
	if key == "" {
		return nil
	}
	var hosts []*cluster.Host
	for _, inst := range instances {
		if id := inst.Meta["id"]; id != "" && id != h.id {
			hosts = append(hosts, cluster.NewHostWithKey(id, inst.Addr, hc, nil, key))
		}
	}
	for _, p := range cluster.UniqueHosts(hosts) {
		peers = append(peers, p)
	}
	return peers
}
