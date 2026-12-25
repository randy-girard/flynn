package cli

import (
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/randy-girard/flynn/pkg/blobstoreauth"
)

// legacyDockerReceiveManualCommand is what the restore tells the operator
// to run when it could not delete the legacy docker-receive registry files.
// No Flynn image that can reach the blobstore ships curl (EDGE-110), so it
// is run on a cluster host, which reaches a blobstore job by its address.
const legacyDockerReceiveManualCommand = `on a cluster host: curl -u ":$KEY" -X DELETE http://ADDR/docker-receive, with KEY from 'flynn -a blobstore env get AUTH_KEY' and ADDR the address (ip:port) of a running blobstore web job`

// deleteLegacyDockerReceiveFiles deletes every object under /docker-receive/
// from the blobstore instance at addr, with the cluster key. The restore
// used to run curl in a job on the blobstore image, which has no curl
// (EDGE-110), and that put the key on a job's command line.
func deleteLegacyDockerReceiveFiles(c *http.Client, addr, key string) error {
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
	// 404: there are no such files
	if res.StatusCode == http.StatusOK || res.StatusCode == http.StatusNotFound {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(res.Body, 512))
	return fmt.Errorf("blobstore answered DELETE /docker-receive with %s: %s", res.Status, strings.TrimSpace(string(body)))
}
