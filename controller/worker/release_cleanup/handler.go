package release_cleanup

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"time"

	"github.com/flynn/que-go"
	"github.com/inconshreveable/log15"
	"github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/blobstoreauth"
	"github.com/randy-girard/flynn/pkg/postgres"
)

type context struct {
	db     *postgres.DB
	client controller.Client
	logger log15.Logger
	que    *que.Client
}

func JobHandler(db *postgres.DB, client controller.Client, logger log15.Logger) func(*que.Job) error {
	return (&context{db, client, logger, que.NewClient(db.ConnPool)}).HandleReleaseCleanup
}

// LayerJobHandler is for the second look at layers. It is a job type of its own because the
// release cleanup of an older worker deletes a layer without a look at who uses it.
func LayerJobHandler(db *postgres.DB, client controller.Client, logger log15.Logger) func(*que.Job) error {
	return (&context{db, client, logger, que.NewClient(db.ConnPool)}).HandleLayerCleanup
}

func (c *context) HandleReleaseCleanup(job *que.Job) (err error) {
	log := c.logger.New("fn", "HandleReleaseCleanup")
	log.Info("handling release cleanup", "job_id", job.ID, "error_count", job.ErrorCount)

	var data cleanup
	if err := json.Unmarshal(job.Args, &data); err != nil {
		log.Error("error unmarshaling job", "err", err)
		return err
	}
	log = log.New("release_id", data.ReleaseID)

	r := ct.ReleaseDeletion{AppID: data.AppID, ReleaseID: data.ReleaseID}
	defer func() { c.createEvent(&r, err) }()

	r.DeletedFiles, r.KeptFiles, err = c.deleteFiles(data, log)
	return err
}

// HandleLayerCleanup looks again at the layers that a release cleanup kept because they were
// stored a short time before. The deletion of the release is reported already, so it creates no
// event.
func (c *context) HandleLayerCleanup(job *que.Job) error {
	log := c.logger.New("fn", "HandleLayerCleanup", "job_id", job.ID, "error_count", job.ErrorCount)
	var data cleanup
	if err := json.Unmarshal(job.Args, &data); err != nil {
		log.Error("error unmarshaling job", "err", err)
		return err
	}
	_, _, err := c.deleteFiles(data, log.New("release_id", data.ReleaseID))
	return err
}

// cleanup is the arguments of both jobs.
type cleanup struct {
	AppID     string
	ReleaseID string
	FileURIs  []string
}

// deleteFiles deletes the files and returns which. It keeps a layer that an artifact names by now,
// and puts off one that was stored or reused less than layerMinAge ago: kept counts its files.
func (c *context) deleteFiles(data cleanup, log log15.Logger) (deleted []string, kept int, err error) {
	var later []string
	for _, uri := range data.FileURIs {
		used, err := c.layerUsed(uri)
		if err != nil {
			log.Error("error looking for artifacts with the layer", "uri", uri, "err", err)
			return deleted, len(later), err
		}
		if used {
			log.Info("keeping a layer that another artifact uses", "uri", uri)
			continue
		}
		log.Info("deleting file", "uri", uri)
		if err := deleteFile(uri); err == errLayerInUse {
			later = append(later, uri)
			continue
		} else if err != nil {
			log.Error("error deleting file", "err", err)
			return deleted, len(later), err
		}
		deleted = append(deleted, uri)
	}
	log.Info(fmt.Sprintf("deleted %d files", len(deleted)))
	if len(later) == 0 {
		return deleted, 0, nil
	}

	log.Info("layers were stored a short time ago, looking again later", "count", len(later), "in", layerMinAge)
	args, err := json.Marshal(cleanup{AppID: data.AppID, ReleaseID: data.ReleaseID, FileURIs: later})
	if err != nil {
		return deleted, len(later), err
	}
	return deleted, len(later), c.que.Enqueue(&que.Job{Type: "release_layer_cleanup", Args: args, RunAt: time.Now().Add(layerMinAge)})
}

// layerMinAge is how long nobody must have stored or reused a layer before it is deleted. A push
// does that before it registers the artifact that names the layer, so a younger layer can be part
// of a push that is still running (EDGE-90).
const layerMinAge = time.Hour

var errLayerInUse = errors.New("the layer was stored a short time ago")

// layerPattern matches the squashfs and the config of a tarreceive layer. The parts are the
// directory and the id.
var layerPattern = regexp.MustCompile(`^(http://blobstore\.discoverd/tarreceive/(?:apps/[^/]+/)?layers/)([^/]+)\.(?:squashfs|json)$`)

// layerUsed reports whether uri is of a layer that a live artifact names.
func (c *context) layerUsed(uri string) (bool, error) {
	m := layerPattern.FindStringSubmatch(uri)
	if m == nil {
		return false, nil
	}
	id, err := json.Marshal(m[2])
	if err != nil {
		return false, err
	}
	var count int64
	err = c.db.QueryRow("artifact_layer_count", id, m[1]+"{id}.squashfs").Scan(&count)
	return count > 0, err
}

// blobClient sends the blobstore DELETEs. The timeout fails an attempt on a
// stalled blobstore (que retries it) instead of holding the worker forever.
var blobClient = &http.Client{Timeout: 30 * time.Second}

func deleteFile(uri string) error {
	req, err := http.NewRequest("DELETE", uri, nil)
	if err != nil {
		return err
	}
	if layerPattern.MatchString(uri) {
		req.Header.Set("Blobstore-Min-Age", layerMinAge.String())
	}
	blobstoreauth.ApplyIfBlobstore(req)
	res, err := blobClient.Do(req)
	if err != nil {
		return err
	}
	res.Body.Close()
	if res.StatusCode == http.StatusConflict && layerPattern.MatchString(uri) {
		return errLayerInUse
	}
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusAccepted && res.StatusCode != http.StatusNotFound {
		return fmt.Errorf("unexpected status %d", res.StatusCode)
	}
	return nil
}

func (c *context) createEvent(r *ct.ReleaseDeletion, err error) error {
	e := ct.ReleaseDeletionEvent{ReleaseDeletion: r}
	if err != nil {
		e.Error = err.Error()
	}
	return c.db.Exec("event_insert", r.AppID, r.ReleaseID, string(ct.EventTypeReleaseDeletion), e)
}
