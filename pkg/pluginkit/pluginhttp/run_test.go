package pluginhttp_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/randy-girard/flynn/pkg/pluginkit/pluginhttp"
	"github.com/randy-girard/flynn/pkg/pluginkit/pluginhttp/pluginhttptest"
)

func TestRunEndsOnSIGTERM(t *testing.T) {
	pluginhttptest.MainEnds(t, func() {
		pluginhttp.Run(":"+os.Getenv("PORT"), http.NotFoundHandler())
	})
}

func TestRunReportsABadAddress(t *testing.T) {
	pluginhttptest.MainRefuses(t, func() {
		pluginhttp.Run("nowhere", http.NotFoundHandler())
	}, "nowhere")
}

func TestLimitBody(t *testing.T) {
	pluginhttptest.BodyIsLimited(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pluginhttp.LimitBody(w, r)
		if n, err := io.Copy(io.Discard, r.Body); err == nil || n != 1<<20 {
			t.Errorf("%d bytes, %v", n, err)
		}
	}), httptest.NewRequest(http.MethodPost, "/", nil))
}
