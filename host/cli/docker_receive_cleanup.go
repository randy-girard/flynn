package cli

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/blobstoreauth"
)

// legacyDockerReceiveManualCommand is what the restore tells the operator
// to run when it could not delete the legacy docker-receive registry files.
// The blobstore image (busybox) has no curl (EDGE-110), so it is run on a
// cluster host, which reaches a blobstore job by its address.
const legacyDockerReceiveManualCommand = `on a cluster host: curl -fsS -u ":$KEY" -X DELETE http://ADDR/docker-receive, with KEY one key (the first, when it is a comma-separated list) of 'flynn -a blobstore env:get AUTH_KEY' and ADDR the address (ip:port) of a running blobstore web job; if that answers 500 on an external backend, run 'flynn -a blobstore run /bin/flynn-blobstore cleanup'`

// dockerReceiveArtifacts names the artifacts that still point at the legacy
// docker-receive registry or at files under /docker-receive/ in the
// blobstore. The upstream docker migration turned every docker-receive
// image into a flynn artifact whose manifest and layers stayed under that
// prefix, so on a cluster that went through it, live releases need those
// files: they must not be deleted while any artifact names them.
func dockerReceiveArtifacts(artifacts []*ct.Artifact) []string {
	var ids []string
	for _, a := range artifacts {
		if a == nil {
			continue
		}
		if strings.Contains(a.URI, "docker-receive") || strings.Contains(a.LayerURLTemplate, "docker-receive") ||
			strings.Contains(string(a.RawManifest), "docker-receive") {
			ids = append(ids, a.ID)
		}
	}
	sort.Strings(ids)
	return ids
}

// firstKey is the first key of a comma-separated key list (a rotation
// value), which is what the blobstore compares a request's key against.
func firstKey(lists ...string) string {
	for _, l := range lists {
		for _, k := range strings.Split(l, ",") {
			if k = strings.TrimSpace(k); k != "" {
				return k
			}
		}
	}
	return ""
}

// deleteLegacyDockerReceiveFiles deletes every object under /docker-receive/
// from a blobstore instance, with the cluster key; it tries each address
// until one answers. The restore used to run curl in a job on the blobstore
// image, which has no curl (EDGE-110), and that put the key on a job's
// command line. The blobstore answers 200 also when there is nothing to
// delete.
func deleteLegacyDockerReceiveFiles(c *http.Client, addrs []string, key string) error {
	if len(addrs) == 0 {
		return fmt.Errorf("no blobstore instance was found")
	}
	var err error
	for _, addr := range addrs {
		if err = deleteDockerReceivePrefix(c, addr, key); err == nil {
			return nil
		}
		if _, answered := err.(blobstoreAnswer); answered {
			// an answer is final: another instance would say the same
			return err
		}
	}
	return err
}

// blobstoreAnswer is a refusal the blobstore itself sent.
type blobstoreAnswer struct{ msg string }

func (b blobstoreAnswer) Error() string { return b.msg }

func deleteDockerReceivePrefix(c *http.Client, addr, key string) error {
	req, err := http.NewRequest("DELETE", "http://"+addr+"/docker-receive", nil)
	if err != nil {
		return err
	}
	blobstoreauth.ApplyKey(req, key)
	res, err := c.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusOK {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(res.Body, 512))
	return blobstoreAnswer{fmt.Sprintf("blobstore at %s answered DELETE /docker-receive with %s: %s", addr, res.Status, strings.TrimSpace(string(body)))}
}

// errDockerReceiveInUse says which artifacts still name docker-receive
// files.
type errDockerReceiveInUse struct{ artifacts []string }

func (e errDockerReceiveInUse) Error() string {
	n := len(e.artifacts)
	shown := e.artifacts
	if n > 5 {
		shown = shown[:5]
	}
	return fmt.Sprintf("%d artifact(s) still name them (%s)", n, strings.Join(shown, ", "))
}
