package appliancehttp

import (
	"net/http"
	"os"
	"strings"

	"github.com/randy-girard/flynn/pkg/random"
)

// ApplianceKeyEnv is the per-database key an isolated datastore instance
// (the redis, mysql, mongodb, kafka and clickhouse plugins) takes on its admin
// HTTP. Isolated instances do not receive the cluster controller key.
const ApplianceKeyEnv = "APPLIANCE_KEY"

// InstanceKey is the key an isolated instance accepts and sends to its peers:
// APPLIANCE_KEY only. There is no CONTROLLER_KEY or AUTH_KEY fallback, so an
// instance release that still carries the cluster key does not accept it; an
// instance without APPLIANCE_KEY fails closed (Authorized with "" is false).
func InstanceKey() string {
	return strings.TrimSpace(os.Getenv(ApplianceKeyEnv))
}

// isolatedSecrets are the cluster-admin secrets a datastore instance must
// never hold.
var isolatedSecrets = []string{
	"CONTROLLER_KEY", "AUTH_KEY",
	"ACCESS_TOKEN_KEY", "ACCESS_TOKEN_SIGNING_KEY", "ACCESS_TOKEN_PRIVATE_KEY",
}

// IsolateInstanceEnv removes cluster-admin secrets from a new isolated
// instance's release env and sets APPLIANCE_KEY. peerKey is the leader's
// appliance key when this instance joins that database (followers share one
// key); it is never the cluster controller key. An empty peerKey keeps an
// existing APPLIANCE_KEY or mints a new random one.
func IsolateInstanceEnv(env map[string]string, peerKey string) {
	if env == nil {
		return
	}
	for _, k := range isolatedSecrets {
		delete(env, k)
	}
	if v := strings.TrimSpace(peerKey); v != "" {
		env[ApplianceKeyEnv] = v
		return
	}
	if strings.TrimSpace(env[ApplianceKeyEnv]) == "" {
		env[ApplianceKeyEnv] = random.Hex(32)
	}
}

// AuthTransport adds Key as HTTP basic auth (SetAuth) to every request, on a
// copy so the caller's request is not modified. Base nil is
// http.DefaultTransport. Instances use it for peer calls (sirenia /status,
// /backup) with InstanceKey.
type AuthTransport struct {
	Base http.RoundTripper
	Key  string
}

func (t AuthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	SetAuth(cloned, t.Key)
	base := t.Base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(cloned)
}
