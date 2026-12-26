package pluginkit

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	controller "github.com/randy-girard/flynn/controller/client"
	"github.com/randy-girard/flynn/pkg/httphelper"
)

// ControllerTimeout is how long one request of a plugin API to the controller may take,
// with its body. A failover watch that waits longer does nothing for any primary. The
// controller client runs event streams and provisions without it.
var ControllerTimeout = 30 * time.Second

// NewControllerClient is controller.NewClient with ControllerTimeout.
func NewControllerClient(uri, key string) (controller.Client, error) {
	return controller.NewClientWithHTTP(uri, key, controllerHTTP())
}

func controllerHTTP() *http.Client {
	return &http.Client{Transport: httphelper.RetryClient.Transport, Timeout: ControllerTimeout}
}

// ControllerGET reads path into out, unless that is nil, for a route that the
// controller client does not have. CONTROLLER_URL and CONTROLLER_KEY say where and how.
func ControllerGET(path string, out any) error {
	base := strings.TrimRight(strings.TrimSpace(os.Getenv("CONTROLLER_URL")), "/")
	if base == "" {
		base = "http://controller.discoverd"
	}
	req, err := http.NewRequest(http.MethodGet, base+path, nil)
	if err != nil {
		return err
	}
	req.SetBasicAuth("", strings.TrimSpace(os.Getenv("CONTROLLER_KEY")))
	res, err := controllerHTTP().Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("GET %s: %w", path, err)
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: status %d", path, res.StatusCode)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}
