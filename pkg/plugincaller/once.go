package plugincaller

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/randy-girard/flynn/pkg/random"
)

// A value from Sign holds for every request with the same method and URI until
// it expires. That is too much for a request whose body is a command (NEW-92):
// whoever receives one could send it again, or send another command as that
// user. SignOnce and FromRequestOnce also cover the body and take a value one
// time. The two halves belong together: FromRequest refuses a value from
// SignOnce, and FromRequestOnce one from Sign.

var (
	// ErrReplayed is returned by FromRequestOnce for a value it has already
	// accepted.
	ErrReplayed = errors.New("caller identity was already used")
	// ErrTooLarge is returned by SignOnce when the caller has grants on more
	// apps than fit in the header.
	ErrTooLarge = errors.New("caller identity is too large")
)

// UseNonce records nonce and reports whether this is the first time. It may
// forget the nonce after until. Every instance of the plugin must share the
// record: a value is good at each of them.
type UseNonce func(nonce string, until time.Time) (first bool, err error)

// grantSet is the apps on which the caller has the same permissions. Most
// callers own all their apps, and a full list for each app is long.
type grantSet struct {
	Permissions []string `json:"permissions"`
	AppIDs      []string `json:"app_ids"`
}

func groupGrants(grants []AppGrant) []grantSet {
	var sets []grantSet
	at := map[string]int{}
	for _, g := range grants {
		key := strings.Join(g.Permissions, "\n")
		i, ok := at[key]
		if !ok {
			i = len(sets)
			at[key] = i
			sets = append(sets, grantSet{Permissions: g.Permissions})
		}
		sets[i].AppIDs = append(sets[i].AppIDs, g.AppID)
	}
	return sets
}

func ungroupGrants(sets []grantSet) []AppGrant {
	var grants []AppGrant
	for _, s := range sets {
		for _, id := range s.AppIDs {
			grants = append(grants, AppGrant{AppID: id, Permissions: s.Permissions})
		}
	}
	return grants
}

// SignOnce is Sign for a request with this body that must take effect one time.
func SignOnce(key string, c Caller, method, uri string, body []byte, now time.Time) (string, error) {
	sets := groupGrants(c.AppGrants)
	c.AppGrants = nil
	v, err := sign(key, envelope{
		Caller: c, Method: method, URI: uri, Exp: now.Add(TTL).Unix(),
		GrantSets: sets, BodySHA256: bodyHash(body), Nonce: random.UUID(),
	})
	if err == nil && len(v) > maxHeaderLen {
		return "", ErrTooLarge
	}
	return v, err
}

// FromRequestOnce verifies a value from SignOnce: FromRequest's checks, the
// body, and that use has not seen the value. The caller may read r.Body again.
// A body over maxBody is an *http.MaxBytesError.
func FromRequestOnce(r *http.Request, key string, maxBody int64, use UseNonce) (*Caller, error) {
	now := time.Now()
	env, err := open(r, key, now)
	if err != nil {
		return nil, err
	}
	if env.Nonce == "" || env.BodySHA256 == "" {
		return nil, ErrInvalid
	}
	if use == nil {
		return nil, errors.New("plugincaller: no record of used values")
	}
	body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, maxBody))
	if err != nil {
		return nil, err
	}
	if bodyHash(body) != env.BodySHA256 {
		return nil, ErrInvalid
	}
	first, err := use(env.Nonce, time.Unix(env.Exp, 0).Add(clockLeeway))
	if err != nil {
		return nil, err
	}
	if !first {
		return nil, ErrReplayed
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	c := env.Caller
	c.AppGrants = ungroupGrants(env.GrantSets)
	return &c, nil
}

func bodyHash(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// Nonces is a UseNonce record in memory, for a plugin that runs one instance.
// It is empty after a restart.
type Nonces struct {
	mtx  sync.Mutex
	seen map[string]time.Time
}

// Use is a UseNonce.
func (n *Nonces) Use(nonce string, until time.Time) (bool, error) {
	n.mtx.Lock()
	defer n.mtx.Unlock()
	now := time.Now()
	for k, t := range n.seen {
		if now.After(t) {
			delete(n.seen, k)
		}
	}
	if _, ok := n.seen[nonce]; ok {
		return false, nil
	}
	if n.seen == nil {
		n.seen = map[string]time.Time{}
	}
	n.seen[nonce] = until
	return true, nil
}
