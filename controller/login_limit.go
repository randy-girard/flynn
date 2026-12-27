package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Password sign-in (POST /oauth/token grant_type=password and the form on
// POST /oauth/authorize) is throttled by three token buckets. Each attempt
// takes one token from every bucket that applies, before the password is
// checked; a successful sign-in gives its tokens back, so only failures
// count. An empty bucket answers 429 with Retry-After. Buckets refill at a
// steady rate, so the result is a backoff, never a lock that an attacker
// could hold against the owner.
//
//   - account+address: the owner mistyping, or one address guessing one
//     account. Small burst, quick refill.
//   - account: many addresses guessing one account. An address that signed
//     in to the account in the last trustTTL is exempt, so a distributed
//     attack does not lock the owner out from where they usually sign in.
//   - address: one address trying many accounts. Generous enough for many
//     users behind one NAT; CONTROLLER_LOGIN_IP_BURST raises it.
//
// The failures and the known addresses are in the database, for all controller
// processes together and over a restart (CORE-31-F1); only failures, and an
// address that is new, are written. Each process also keeps its own buckets in
// memory, bounded by maxEntries. They hold the attempts whose password is being
// checked, and they are all there is while the database does not answer.
type loginLimits struct {
	pairBurst    int
	pairEvery    time.Duration
	accountBurst int
	accountEvery time.Duration
	ipBurst      int
	ipEvery      time.Duration
	trustTTL     time.Duration
	maxTrustIPs  int
	maxEntries   int
}

func defaultLoginLimits() loginLimits {
	return loginLimits{
		pairBurst:    5,
		pairEvery:    time.Minute,
		accountBurst: 20,
		accountEvery: 2 * time.Minute,
		ipBurst:      30,
		ipEvery:      20 * time.Second,
		trustTTL:     24 * time.Hour,
		maxTrustIPs:  8,
		maxEntries:   100000,
	}
}

func loginLimitsFromEnv() loginLimits {
	l := defaultLoginLimits()
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("CONTROLLER_LOGIN_IP_BURST"))); err == nil && n > 0 {
		l.ipBurst = n
	}
	return l
}

type loginBucket struct {
	tokens float64
	last   time.Time
	burst  int
	every  time.Duration
}

func (b *loginBucket) refill(now time.Time) {
	if el := now.Sub(b.last); el > 0 {
		b.tokens += float64(el) / float64(b.every)
		if b.tokens > float64(b.burst) {
			b.tokens = float64(b.burst)
		}
	}
	b.last = now
}

func (b *loginBucket) wait() time.Duration {
	return time.Duration((1 - b.tokens) * float64(b.every))
}

// loginStore is data.LoginLimitRepo. A bucket is kept there as the time until
// it is full: each failure adds the time of one refill to it.
type loginStore interface {
	Remaining(keys []string) (map[string]time.Duration, error)
	Extend(keys []string, every []time.Duration) error
	Keep(key string, ttl time.Duration) error
	Sweep() error
}

type loginLimiter struct {
	store loginStore // nil: this process only

	mu        sync.Mutex
	limits    loginLimits
	now       func() time.Time
	buckets   map[string]*loginBucket
	trusted   map[string]map[string]time.Time // account -> address -> expiry
	lastSweep time.Time

	lastStoreSweep time.Time
}

func newLoginLimiter(l loginLimits) *loginLimiter {
	return &loginLimiter{
		limits:  l,
		now:     time.Now,
		buckets: make(map[string]*loginBucket),
		trusted: make(map[string]map[string]time.Time),
	}
}

// loginReservation is one attempt's tokens. Call success or failure once.
type loginReservation struct {
	l       *loginLimiter
	account string
	ip      string
	buckets []loginWant
}

// loginWant is a bucket that an attempt takes a token from.
type loginWant struct {
	key   string
	burst int
	every time.Duration
}

// loginKey is the key of a bucket, or of a known address, in the database. An
// identifier can be anything, even a password typed in the wrong field.
func loginKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func loginPairKey(account, ip string) string    { return "p\x00" + account + "\x00" + ip }
func loginAccountKey(account string) string     { return "a\x00" + account }
func loginAddressKey(ip string) string          { return "i\x00" + ip }
func loginTrustedKey(account, ip string) string { return "t\x00" + account + "\x00" + ip }

func normalizeLoginAccount(identifier string) string {
	return strings.ToLower(strings.TrimSpace(identifier))
}

// reserve takes a token from every bucket that applies, or none if any is
// empty; then it returns how long until the emptiest one has a token. A nil
// limiter allows everything.
func (l *loginLimiter) reserve(identifier, ip string) (loginReservation, time.Duration, bool) {
	if l == nil {
		return loginReservation{}, 0, true
	}
	account := normalizeLoginAccount(identifier)
	wants := func(trusted bool) []loginWant {
		var ws []loginWant
		if account != "" {
			ws = append(ws, loginWant{loginPairKey(account, ip), l.limits.pairBurst, l.limits.pairEvery})
			if !trusted {
				ws = append(ws, loginWant{loginAccountKey(account), l.limits.accountBurst, l.limits.accountEvery})
			}
		}
		if ip != "" {
			ws = append(ws, loginWant{loginAddressKey(ip), l.limits.ipBurst, l.limits.ipEvery})
		}
		return ws
	}
	trusted, retry := l.shared(account, ip, wants)
	if retry > 0 {
		return loginReservation{}, retry, false
	}

	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sweepLocked(now)
	ws := wants(trusted || l.trustedLocked(account, ip, now))
	bs := make([]*loginBucket, len(ws))
	for i, w := range ws {
		b := l.buckets[w.key]
		if b == nil {
			b = &loginBucket{tokens: float64(w.burst), last: now, burst: w.burst, every: w.every}
		} else {
			b.refill(now)
		}
		bs[i] = b
		if b.tokens < 1 {
			if d := b.wait(); d > retry {
				retry = d
			}
		}
	}
	if retry > 0 {
		return loginReservation{}, max(retry, time.Second), false
	}
	r := loginReservation{l: l, account: account, ip: ip, buckets: ws}
	for i, w := range ws {
		bs[i].tokens--
		if l.buckets[w.key] == nil {
			l.makeRoomLocked()
			l.buckets[w.key] = bs[i]
		}
	}
	return r, 0, true
}

// shared asks the database, for all processes, whether the address is known
// for the account and how long the attempt has to wait. When the database does
// not answer, the buckets of this process decide.
func (l *loginLimiter) shared(account, ip string, wants func(trusted bool) []loginWant) (trusted bool, retry time.Duration) {
	if l.store == nil {
		return false, 0
	}
	trustedKey := loginKey(loginTrustedKey(account, ip))
	keys := []string{trustedKey}
	for _, w := range wants(false) {
		keys = append(keys, loginKey(w.key))
	}
	left, err := l.store.Remaining(keys)
	if err != nil {
		log.Printf("login limits: the failures of the other processes are not known: %v", err)
		return false, 0
	}
	trusted = account != "" && ip != "" && left[trustedKey] > 0
	for _, w := range wants(trusted) {
		// The bucket has a token while at least one refill is not missing.
		if d := left[loginKey(w.key)] - time.Duration(w.burst-1)*w.every; d > retry {
			retry = max(d, time.Second)
		}
	}
	return trusted, retry
}

// settle ends the attempt with the error of authenticatePassword.
func (r loginReservation) settle(err error) {
	switch {
	case err == nil, errors.As(err, new(loginRefusedError)):
		r.success()
	case errors.As(err, new(loginStoreError)):
		r.cancel()
	default:
		r.failure()
	}
}

// cancel gives the tokens back: nobody checked the credentials.
func (r loginReservation) cancel() {
	if r.l == nil {
		return
	}
	r.l.mu.Lock()
	defer r.l.mu.Unlock()
	r.giveBackLocked(r.l.now())
}

func (r loginReservation) giveBackLocked(now time.Time) {
	l := r.l
	for _, w := range r.buckets {
		if b := l.buckets[w.key]; b != nil {
			b.refill(now)
			b.tokens++
			if b.tokens > float64(b.burst) {
				b.tokens = float64(b.burst)
			}
		}
	}
}

// success gives the tokens back and trusts the address for the account.
func (r loginReservation) success() {
	l := r.l
	if l == nil {
		return
	}
	if l.store != nil && r.account != "" && r.ip != "" {
		if err := l.store.Keep(loginKey(loginTrustedKey(r.account, r.ip)), l.limits.trustTTL); err != nil {
			log.Printf("login limits: a known address is not recorded: %v", err)
		}
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	r.giveBackLocked(now)
	if r.account == "" || r.ip == "" {
		return
	}
	ips := l.trusted[r.account]
	if ips == nil {
		if len(l.trusted) >= l.limits.maxEntries {
			for k := range l.trusted {
				delete(l.trusted, k)
				break
			}
		}
		ips = make(map[string]time.Time)
		l.trusted[r.account] = ips
	}
	if _, ok := ips[r.ip]; !ok && len(ips) >= l.limits.maxTrustIPs {
		oldest, at := "", time.Time{}
		for ip, exp := range ips {
			if oldest == "" || exp.Before(at) {
				oldest, at = ip, exp
			}
		}
		delete(ips, oldest)
	}
	ips[r.ip] = now.Add(l.limits.trustTTL)
}

// failure keeps the tokens taken by reserve, and takes them for every process.
func (r loginReservation) failure() {
	l := r.l
	if l == nil || l.store == nil || len(r.buckets) == 0 {
		return
	}
	var keys []string
	var every []time.Duration
	for _, w := range r.buckets {
		keys = append(keys, loginKey(w.key))
		every = append(every, w.every)
	}
	if err := l.store.Extend(keys, every); err != nil {
		log.Printf("login limits: a failure is not recorded: %v", err)
		return
	}
	now := l.now()
	l.mu.Lock()
	sweep := now.Sub(l.lastStoreSweep) >= time.Minute
	if sweep {
		l.lastStoreSweep = now
	}
	l.mu.Unlock()
	if sweep {
		if err := l.store.Sweep(); err != nil {
			log.Printf("login limits: old rows are not deleted: %v", err)
		}
	}
}

func (l *loginLimiter) trustedLocked(account, ip string, now time.Time) bool {
	if ip == "" {
		return false
	}
	exp, ok := l.trusted[account][ip]
	return ok && now.Before(exp)
}

// makeRoomLocked keeps the bucket table at maxEntries. Full buckets carry no
// state and go first (sweep); past that an arbitrary bucket is dropped,
// which only ever forgives failures, never blocks anyone.
func (l *loginLimiter) makeRoomLocked() {
	if len(l.buckets) < l.limits.maxEntries {
		return
	}
	l.sweepAllLocked(l.now())
	for k := range l.buckets {
		if len(l.buckets) < l.limits.maxEntries {
			return
		}
		delete(l.buckets, k)
	}
}

func (l *loginLimiter) sweepLocked(now time.Time) {
	if !l.lastSweep.IsZero() && now.Sub(l.lastSweep) < time.Minute {
		return
	}
	l.sweepAllLocked(now)
}

func (l *loginLimiter) sweepAllLocked(now time.Time) {
	l.lastSweep = now
	for k, b := range l.buckets {
		b.refill(now)
		if b.tokens >= float64(b.burst) {
			delete(l.buckets, k)
		}
	}
	for acct, ips := range l.trusted {
		for ip, exp := range ips {
			if !now.Before(exp) {
				delete(ips, ip)
			}
		}
		if len(ips) == 0 {
			delete(l.trusted, acct)
		}
	}
}

// loginClientIP is the address a sign-in is counted against. The router
// appends its peer to X-Forwarded-For, so only the last entry is used (the
// same rule as the request log). A caller that presents the cluster key (the
// dashboard signing a browser user in) may forward the user's address the
// same way; when it does not, the result is "" and only the account buckets
// apply, so one service address never throttles every user behind it.
func loginClientIP(r *http.Request, serviceCaller bool) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		last := xff
		if i := strings.LastIndexByte(xff, ','); i >= 0 {
			last = xff[i+1:]
		}
		if ip := net.ParseIP(strings.TrimSpace(last)); ip != nil {
			return ip.String()
		}
	}
	if serviceCaller {
		return ""
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(strings.TrimSpace(host)); ip != nil {
		return ip.String()
	}
	return strings.TrimSpace(host)
}

// loginServiceCaller reports whether the sign-in request carries the cluster
// key (HTTP Basic password), as the dashboard's password grant does.
func (c *controllerAPI) loginServiceCaller(r *http.Request) bool {
	if c == nil || c.authorizer == nil {
		return false
	}
	_, pw, ok := r.BasicAuth()
	if !ok || pw == "" {
		return false
	}
	tok, err := c.authorizer.AuthorizeKey(pw)
	return err == nil && tok != nil && tok.ClusterKey
}

// reserveLogin applies the sign-in limiter to req for identifier.
func (c *controllerAPI) reserveLogin(req *http.Request, identifier string) (loginReservation, time.Duration, bool) {
	return c.loginLimiter.reserve(identifier, loginClientIP(req, c.loginServiceCaller(req)))
}

// credentialRevokeSkew lets a login token signed up to this long before a
// password change through, for a token minted on another host (the
// dashboard) whose clock is slightly behind.
var credentialRevokeSkew = time.Second
