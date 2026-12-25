package discovery

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/ioutil"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/randy-girard/flynn/pkg/version"
	"golang.org/x/crypto/ssh"
)

// client gives up on a service that does not answer: a daemon that starts waits
// for it.
var client = &http.Client{Timeout: 15 * time.Second}

type Info struct {
	ClusterURL  string
	InstanceURL string
	Name        string
}

type Instance struct {
	ID            string         `json:"id,omitempty"`
	ClusterID     string         `json:"cluster_id,omitempty"`
	FlynnVersion  string         `json:"flynn_version,omitempty"`
	SSHPublicKeys []SSHPublicKey `json:"ssh_public_keys,omitempty"`
	URL           string         `json:"url,omitempty"`
	Name          string         `json:"name,omitempty"`
	CreatedAt     *time.Time     `json:"created_at,omitempty"`
}

type SSHPublicKey struct {
	Type string `json:"type"`
	Data []byte `json:"data"`
}

func RegisterInstance(info Info) (string, error) {
	data := struct {
		Data Instance `json:"data"`
	}{Instance{
		Name:          info.Name,
		URL:           info.InstanceURL,
		SSHPublicKeys: make([]SSHPublicKey, 0, 4),
		FlynnVersion:  version.String(),
	}}

	for _, t := range []string{"dsa", "rsa", "ecdsa", "ed25519"} {
		keyData, err := ioutil.ReadFile(fmt.Sprintf("/etc/ssh/ssh_host_%s_key.pub", t))
		if err != nil {
			// TODO(titanous): log this?
			continue
		}
		k, _, _, _, err := ssh.ParseAuthorizedKey(keyData)
		if err != nil {
			// TODO(titanous): log this?
			continue
		}
		data.Data.SSHPublicKeys = append(data.Data.SSHPublicKeys, SSHPublicKey{Type: t, Data: k.Marshal()})
	}

	jsonData, err := json.Marshal(&data)
	if err != nil {
		return "", err
	}
	uri := info.ClusterURL + "/instances"
	req, err := http.NewRequest(http.MethodPost, uri, bytes.NewReader(jsonData))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	setClusterAuth(req, info.ClusterURL)
	res, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusCreated && res.StatusCode != http.StatusConflict {
		return "", urlError("POST", uri, res.StatusCode)
	}
	if err := json.NewDecoder(res.Body).Decode(&data); err != nil {
		return "", err
	}
	return data.Data.ID, nil
}

func GetCluster(uri string) ([]*Instance, error) {
	clusterURL := uri
	uri += "/instances"
	req, err := http.NewRequest(http.MethodGet, uri, nil)
	if err != nil {
		return nil, err
	}
	setClusterAuth(req, clusterURL)
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != 200 {
		res.Body.Close()
		return nil, urlError("GET", uri, res.StatusCode)
	}
	defer res.Body.Close()

	var data struct {
		Data []*Instance `json:"data"`
	}
	err = json.NewDecoder(res.Body).Decode(&data)
	return data.Data, err
}

func setClusterAuth(req *http.Request, clusterURL string) {
	if id := clusterIDFromURL(clusterURL); id != "" {
		req.Header.Set("Authorization", "Bearer "+id)
	}
}

func clusterIDFromURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	path := strings.Trim(u.Path, "/")
	if path == "" {
		return ""
	}
	parts := strings.Split(path, "/")
	return parts[len(parts)-1]
}

// ExampleServer is a documentation-only discovery API base URL. There is no
// public hosted discovery service; operators must set DISCOVERY_SERVER to
// their own compatible API (for example the in-cluster discovery plugin).
const ExampleServer = "https://discovery.example.com"

func NewToken() (string, error) {
	server := strings.TrimRight(os.Getenv("DISCOVERY_SERVER"), "/")
	if server == "" {
		return "", fmt.Errorf("DISCOVERY_SERVER is not set; point it at a discovery API (example: DISCOVERY_SERVER=%s flynn-host init --init-discovery)", ExampleServer)
	}
	key := strings.TrimSpace(os.Getenv("CONTROLLER_KEY"))
	if key == "" {
		return "", fmt.Errorf("CONTROLLER_KEY is not set; POST /clusters requires it")
	}
	uri := server + "/clusters"

	req, err := http.NewRequest("POST", uri, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", fmt.Sprintf("flynn-host/%s %s-%s", version.String(), runtime.GOOS, runtime.GOARCH))
	req.Header.Set("Authorization", "Bearer "+key)
	res, err := client.Do(req)
	if err != nil {
		return "", err
	}
	if res.StatusCode != http.StatusCreated {
		return "", urlError("POST", uri, res.StatusCode)
	}

	base, err := url.Parse(uri)
	if err != nil {
		return "", err
	}
	cluster, err := url.Parse(res.Header.Get("Location"))
	if err != nil {
		return "", err
	}

	return base.ResolveReference(cluster).String(), nil
}

func urlError(method, uri string, status int) error {
	return &url.Error{
		Op:  method,
		URL: uri,
		Err: statusError(status),
	}
}

// statusError is an HTTP status that is not the expected one.
type statusError int

func (e statusError) Error() string { return fmt.Sprintf("unexpected status %d", int(e)) }
