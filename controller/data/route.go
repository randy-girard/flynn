package data

import (
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/postgres"
	"github.com/randy-girard/flynn/pkg/random"
	"github.com/randy-girard/flynn/pkg/tcprouteport"
	router "github.com/randy-girard/flynn/router/types"
)

var (
	ErrRouteNotFound           = errors.New("controller: route not found")
	ErrRouteConflict           = errors.New("controller: duplicate route")
	ErrRouteReserved           = errors.New("controller: cannot bind TCP to a reserved port")
	ErrRouteUnreservedHTTP     = errors.New("controller: cannot route HTTP to a non-HTTP port")
	ErrRouteUnreservedHTTPS    = errors.New("controller: cannot route HTTPS to a non-HTTPS port")
	ErrRouteInvalid            = errors.New("controller: invalid route")
	ErrRouteServiceTaken       = errors.New("controller: the service of the route belongs to another app")
	ErrHTTPConcurrencyMismatch = errors.New("controller: max_concurrent_requests must match the app's other HTTP routes")
	ErrHTTPConcurrencyRange    = errors.New("controller: max_concurrent_requests must be between 1 and 1000000")
)

type RouteRepo struct {
	db   *postgres.DB
	mark bool
}

// MarkUnreadable is r for a reader that keeps what it has of a route that cannot be read: a
// list then has the route with Unreadable and no certificate, instead of ending with an error.
func (r *RouteRepo) MarkUnreadable() *RouteRepo { return &RouteRepo{db: r.db, mark: true} }

func NewRouteRepo(db *postgres.DB) *RouteRepo {
	return &RouteRepo{db: db}
}

// Add creates a route to any service. Only the cluster admin and the controller
// itself may do that.
func (r *RouteRepo) Add(route *router.Route) error { return r.AddOwned(route, nil) }

// AddOwned creates a route of app, whose service must not belong to another app
// (NEW-190). A nil app is Add.
func (r *RouteRepo) AddOwned(route *router.Route, app *ct.App) error {
	if route.Type != "http" && route.Type != "tcp" {
		return ErrRouteInvalid
	}
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := holdRouteApp(tx, route, app); err != nil {
		return err
	}
	switch route.Type {
	case "http":
		err = r.addHTTP(tx, route)
	case "tcp":
		err = r.addTCP(tx, route)
	}
	if postgres.IsUniquenessError(err, "") {
		err = ErrRouteConflict
	} else if postgres.IsPostgresCode(err, postgres.RaiseException) && strings.Contains(err.Error(), tcprouteport.ErrExhausted.Error()) {
		err = tcprouteport.ErrExhausted
	} else if postgres.IsPostgresCode(err, postgres.RaiseException) {
		err = ErrRouteInvalid
	}
	if err != nil {
		tx.Rollback()
		return err
	}

	if err := createRouteEvent(tx, route, ct.EventTypeRoute); err != nil {
		tx.Rollback()
		return err
	}
	// The last thing before the commit: see serviceNamesLock.
	if err := lockRouteService(tx, route, app); err != nil {
		tx.Rollback()
		return err
	}
	return routeCommitErr(tx.Commit())
}

// holdRouteApp takes the app of a route before the route, as a rename of the app does
// (moveRenamedRoutes). So it waits for one that runs, and the next one sees the route.
// The caller has read app before: a service with a name that the app had then is no
// longer its own. A nil app is as in AddOwned.
func holdRouteApp(tx *postgres.DBTx, route *router.Route, app *ct.App) error {
	id := strings.TrimPrefix(route.ParentRef, ct.RouteParentRefPrefix)
	if id == route.ParentRef || !idPattern.MatchString(id) {
		return nil
	}
	var name string
	if err := tx.QueryRow("app_hold", id).Scan(&name); err != nil && err != pgx.ErrNoRows {
		return err
	}
	if app != nil && app.Name != name && !slices.Contains(ct.ServiceOwnerNames(route.Service), name) {
		return ErrRouteServiceTaken
	}
	return nil
}

func lockRouteService(tx *postgres.DBTx, route *router.Route, app *ct.App) error {
	if app == nil {
		return nil
	}
	taken, err := lockServices(tx, app, route.Service)
	if err == nil && taken != "" {
		err = ErrRouteServiceTaken
	}
	return routeCommitErr(err) // the checks of the commit ran before the lock
}

func (r *RouteRepo) addHTTP(tx *postgres.DBTx, route *router.Route) error {
	// TODO: support non-default HTTP ports
	if route.Port > 0 {
		return ErrRouteInvalid
	}
	if err := r.resolveCreateHTTPConcurrency(tx, route); err != nil {
		return err
	}
	if err := tx.QueryRow(
		"http_route_insert",
		route.ParentRef,
		route.Service,
		route.Port,
		route.Leader,
		route.DrainBackends,
		route.Domain,
		route.Sticky,
		route.Path,
		route.DisableKeepAlives,
		route.ManagedCertificateDomain,
		route.MaxConcurrentRequests,
	).Scan(&route.ID, &route.Path, &route.CreatedAt, &route.UpdatedAt); err != nil {
		return err
	}

	// Create or relink the managed certificate if ManagedCertificateDomain is set.
	hasManagedCert := route.ManagedCertificateDomain != nil && *route.ManagedCertificateDomain != ""
	if hasManagedCert {
		if err := r.ensureManagedCertificateByDomain(tx, route); err != nil {
			return err
		}
		// When using managed certificates, don't process manual certs - just return.
		// The managed cert has been created or relinked by ensureManagedCertificateByDomain.
		return nil
	}

	return r.addRouteCertWithTx(tx, route)
}

func (r *RouteRepo) createManagedCertificate(tx *postgres.DBTx, route *router.Route) error {
	var certID string
	var createdAt, updatedAt time.Time
	if err := tx.QueryRow(
		"managed_certificate_insert",
		*route.ManagedCertificateDomain,
		route.ID,
		ct.ManagedCertificateStatusPending,
	).Scan(&certID, &createdAt, &updatedAt); err != nil {
		return err
	}

	// Create event for the new managed certificate
	cert := &ct.ManagedCertificate{
		ID:        certID,
		Domain:    *route.ManagedCertificateDomain,
		RouteID:   route.ID,
		Status:    ct.ManagedCertificateStatusPending,
		CreatedAt: &createdAt,
		UpdatedAt: &updatedAt,
	}
	return CreateEvent(tx, &ct.Event{
		ObjectID:   certID,
		ObjectType: ct.EventTypeManagedCertificate,
		Op:         ct.EventOpCreate,
	}, cert)
}

// ensureManagedCertificate creates a managed certificate if one doesn't already exist for the route.
// If a managed certificate already exists and has a valid (non-expired) certificate, it re-links
// the certificate to the route. If the certificate is expired or failed, it resets the status
// to pending to trigger re-provisioning.
func (r *RouteRepo) ensureManagedCertificate(tx *postgres.DBTx, route *router.Route) error {
	// Check if a managed certificate already exists for this route
	existingCert, err := scanManagedCertificate(secretsOf(tx), tx.QueryRow("managed_certificate_select_by_route_id", route.ID))
	if err == pgx.ErrNoRows {
		// No certificate exists, create one
		return r.createManagedCertificate(tx, route)
	}
	if err != nil {
		return err
	}

	// Certificate record exists - check if we can re-use it
	if existingCert.Status == ct.ManagedCertificateStatusIssued &&
		existingCert.Cert != "" && existingCert.Key != "" &&
		existingCert.ExpiresAt != nil && existingCert.ExpiresAt.After(time.Now()) {
		// Certificate is valid and not expired - re-link it to the route
		return r.relinkManagedCertificate(tx, route, existingCert)
	}

	// Certificate is expired, failed, or doesn't have valid cert/key - reset to pending
	if existingCert.Status != ct.ManagedCertificateStatusPending {
		return r.resetManagedCertificateToPending(tx, existingCert)
	}

	// Already pending, nothing to do
	return nil
}

// ensureManagedCertificateByDomain creates a managed certificate for the route's
// domain if none exists, or re-points an existing managed certificate (created for
// a previously-deleted route) at the new route. Reusing a previously-issued
// certificate avoids re-requesting one from ACME when a route is deleted and a
// new route is added for the same domain.
func (r *RouteRepo) ensureManagedCertificateByDomain(tx *postgres.DBTx, route *router.Route) error {
	existingCert, err := scanManagedCertificate(secretsOf(tx), tx.QueryRow("managed_certificate_select_by_domain", *route.ManagedCertificateDomain))
	if err == pgx.ErrNoRows {
		// No certificate exists for this domain, create one.
		return r.createManagedCertificate(tx, route)
	}
	if err != nil {
		return err
	}

	// Re-point the managed certificate at the new route.
	if existingCert.RouteID != route.ID {
		if err := tx.QueryRow("managed_certificate_update_route_id", existingCert.ID, route.ID).Scan(&existingCert.UpdatedAt); err != nil {
			return err
		}
		existingCert.RouteID = route.ID
	}

	// Certificate record exists - check if we can re-use it
	if existingCert.Status == ct.ManagedCertificateStatusIssued &&
		existingCert.Cert != "" && existingCert.Key != "" &&
		existingCert.ExpiresAt != nil && existingCert.ExpiresAt.After(time.Now()) {
		// Certificate is valid and not expired - re-link it to the new route.
		return r.relinkManagedCertificate(tx, route, existingCert)
	}

	// Certificate is expired, failed, or doesn't have valid cert/key - reset to pending.
	if existingCert.Status != ct.ManagedCertificateStatusPending {
		return r.resetManagedCertificateToPending(tx, existingCert)
	}

	// Already pending; emit an event so ACME picks up the relinked route.
	return CreateEvent(tx, &ct.Event{
		ObjectID:   existingCert.ID,
		ObjectType: ct.EventTypeManagedCertificate,
		Op:         ct.EventOpUpdate,
	}, existingCert)
}

// relinkManagedCertificate re-links an existing valid managed certificate to its route
// and populates the route's Certificate field so that the route event contains the certificate data
func (r *RouteRepo) relinkManagedCertificate(tx *postgres.DBTx, route *router.Route, cert *ct.ManagedCertificate) error {
	// Validate the certificate
	if _, err := tls.X509KeyPair([]byte(cert.Cert), []byte(cert.Key)); err != nil {
		return err
	}

	// Insert the certificate into the certificates table
	certID, createdAt, updatedAt, err := insertCertificate(tx, cert.Cert, cert.Key)
	if err != nil {
		return err
	}

	deleteQ := "route_certificate_delete_by_route_id"
	insertQ := "route_certificate_insert"
	if route.Type == "tcp" {
		deleteQ = "tcp_route_certificate_delete_by_route_id"
		insertQ = "tcp_route_certificate_insert"
	}
	if err := tx.Exec(deleteQ, route.ID); err != nil {
		return err
	}
	if err := tx.Exec(insertQ, route.ID, certID); err != nil {
		return err
	}

	// Populate the route's Certificate field so the event contains the certificate data
	route.Certificate = &router.Certificate{
		ID:        certID,
		Cert:      cert.Cert,
		Key:       cert.Key,
		CreatedAt: createdAt,
		UpdatedAt: updatedAt,
	}

	return nil
}

// resetManagedCertificateToPending resets a managed certificate to pending status
func (r *RouteRepo) resetManagedCertificateToPending(tx *postgres.DBTx, cert *ct.ManagedCertificate) error {
	// Reset status to pending
	cert.Status = ct.ManagedCertificateStatusPending
	cert.LastError = nil
	cert.LastErrorAt = nil

	key, err := sealManagedKey(tx, cert)
	if err != nil {
		return err
	}
	if err := tx.QueryRow("managed_certificate_update",
		cert.ID, cert.Status, cert.Cert, key, nil, // keep existing cert/key for reference
		cert.ExpiresAt, cert.LastError, cert.LastErrorAt,
	).Scan(&cert.UpdatedAt); err != nil {
		return err
	}

	// Create event to notify ACME service
	return CreateEvent(tx, &ct.Event{
		ObjectID:   cert.ID,
		ObjectType: ct.EventTypeManagedCertificate,
		Op:         ct.EventOpUpdate,
	}, cert)
}

func (r *RouteRepo) addTCP(tx *postgres.DBTx, route *router.Route) error {
	if err := tcprouteport.Check(int(route.Port)); err != nil {
		return err
	}
	mode := router.NormalizeTLSMode(route.TLSMode)
	if !router.ValidTLSMode(mode) {
		return ErrRouteInvalid
	}
	route.TLSMode = mode
	if route.Domain == "" && route.ManagedCertificateDomain != nil {
		route.Domain = *route.ManagedCertificateDomain
	}
	if err := tx.QueryRow(
		"tcp_route_insert",
		route.ParentRef,
		route.Service,
		route.Port,
		route.Leader,
		route.DrainBackends,
		route.Domain,
		route.TLSMode,
		route.ManagedCertificateDomain,
	).Scan(&route.ID, &route.Port, &route.CreatedAt, &route.UpdatedAt); err != nil {
		return err
	}

	hasManagedCert := route.ManagedCertificateDomain != nil && *route.ManagedCertificateDomain != ""
	if hasManagedCert {
		return r.ensureManagedCertificateByDomain(tx, route)
	}
	return r.addRouteCertWithTx(tx, route)
}

// insertCertificate stores a certificate with its key, or finds the one that is there.
func insertCertificate(tx *postgres.DBTx, cert, key string) (id string, createdAt, updatedAt time.Time, err error) {
	w, err := newSealer(tx)
	if err != nil {
		return "", createdAt, updatedAt, err
	}
	id = random.UUID() // the key is sealed for this row
	if key, err = w.text(secretCertificateKey, id, key); err != nil {
		return "", createdAt, updatedAt, err
	}
	sum := sha256.Sum256([]byte(cert))
	err = tx.QueryRow("certificate_insert", id, cert, key, sum[:]).Scan(&id, &createdAt, &updatedAt)
	return id, createdAt, updatedAt, err
}

func (r *RouteRepo) addCertWithTx(tx *postgres.DBTx, cert *router.Certificate, routeType string) error {
	cert.Cert = strings.Trim(cert.Cert, " \n")
	cert.Key = strings.Trim(cert.Key, " \n")

	if _, err := tls.X509KeyPair([]byte(cert.Cert), []byte(cert.Key)); err != nil {
		return httphelper.JSONError{
			Code:    httphelper.ValidationErrorCode,
			Message: "Certificate invalid: " + err.Error(),
		}
	}

	var err error
	if cert.ID, cert.CreatedAt, cert.UpdatedAt, err = insertCertificate(tx, cert.Cert, cert.Key); err != nil {
		return err
	}
	for _, rid := range cert.Routes {
		deleteQ := "route_certificate_delete_by_route_id"
		insertQ := "route_certificate_insert"
		if routeType == "tcp" {
			deleteQ = "tcp_route_certificate_delete_by_route_id"
			insertQ = "tcp_route_certificate_insert"
		}
		if err := tx.Exec(deleteQ, rid); err != nil {
			return err
		}
		if err := tx.Exec(insertQ, rid, cert.ID); err != nil {
			return err
		}
	}
	return nil
}

func (r *RouteRepo) addRouteCertWithTx(tx *postgres.DBTx, route *router.Route) error {
	var cert *router.Certificate
	if route.LegacyTLSCert != "" || route.LegacyTLSKey != "" {
		cert = &router.Certificate{
			Cert: route.LegacyTLSCert,
			Key:  route.LegacyTLSKey,
		}
	} else {
		cert = route.Certificate
	}
	if cert == nil || (len(cert.Cert) == 0 && len(cert.Key) == 0) {
		return nil
	}
	cert.Routes = []string{route.ID}
	if err := r.addCertWithTx(tx, cert, route.Type); err != nil {
		return err
	}
	route.Certificate = &router.Certificate{
		ID:        cert.ID,
		Cert:      cert.Cert,
		Key:       cert.Key,
		CreatedAt: cert.CreatedAt,
		UpdatedAt: cert.UpdatedAt,
	}
	return nil
}

func (r *RouteRepo) Get(typ, id string) (*router.Route, error) {
	if id == "" {
		return nil, ErrRouteNotFound
	}
	var (
		route *router.Route
		err   error
	)
	switch typ {
	case "http":
		route, err = r.getHTTP(id)
	case "tcp":
		route, err = r.getTCP(id)
	default:
		err = ErrRouteNotFound
	}
	if err == pgx.ErrNoRows {
		err = ErrRouteNotFound
	}
	return route, err
}

func (r *RouteRepo) getHTTP(id string) (*router.Route, error) {
	return scanHTTPRoute(secretsOf(r.db), r.db.QueryRow("http_route_select", id))
}

func scanHTTPRoute(secrets secretReader, s postgres.Scanner) (*router.Route, error) {
	var (
		route                    router.Route
		managedCertificateDomain *string
		certID                   *string
		certCert                 *string
		certKey                  *string
		certCreatedAt            *time.Time
		certUpdatedAt            *time.Time
	)
	if err := s.Scan(
		&route.ID,
		&route.ParentRef,
		&route.Service,
		&route.Port,
		&route.Leader,
		&route.DrainBackends,
		&route.Domain,
		&route.Sticky,
		&route.Path,
		&route.DisableKeepAlives,
		&route.MaxConcurrentRequests,
		&managedCertificateDomain,
		&route.CreatedAt,
		&route.UpdatedAt,
		&certID,
		&certCert,
		&certKey,
		&certCreatedAt,
		&certUpdatedAt,
	); err != nil {
		return nil, err
	}
	route.ManagedCertificateDomain = managedCertificateDomain
	route.Type = "http"
	if certID != nil {
		key, err := secrets.openText(secretCertificateKey, *certID, *certKey)
		if err != nil {
			return nil, err
		}
		route.Certificate = &router.Certificate{
			ID:        *certID,
			Cert:      *certCert,
			Key:       key,
			CreatedAt: *certCreatedAt,
			UpdatedAt: *certUpdatedAt,
		}
		if route.Unreadable = secrets.unreadable(); route.Unreadable != "" {
			route.Certificate = nil
		}
	}
	return &route, nil
}

func (r *RouteRepo) getTCP(id string) (*router.Route, error) {
	return scanTCPRoute(secretsOf(r.db), r.db.QueryRow("tcp_route_select", id))
}

func scanTCPRoute(secrets secretReader, s postgres.Scanner) (*router.Route, error) {
	var (
		route                    router.Route
		managedCertificateDomain *string
		certID                   *string
		certCert                 *string
		certKey                  *string
		certCreatedAt            *time.Time
		certUpdatedAt            *time.Time
	)
	if err := s.Scan(
		&route.ID,
		&route.ParentRef,
		&route.Service,
		&route.Port,
		&route.Leader,
		&route.DrainBackends,
		&route.Domain,
		&route.TLSMode,
		&managedCertificateDomain,
		&route.CreatedAt,
		&route.UpdatedAt,
		&certID,
		&certCert,
		&certKey,
		&certCreatedAt,
		&certUpdatedAt,
	); err != nil {
		return nil, err
	}
	route.Type = "tcp"
	route.ManagedCertificateDomain = managedCertificateDomain
	if certID != nil {
		key, err := secrets.openText(secretCertificateKey, *certID, *certKey)
		if err != nil {
			return nil, err
		}
		route.Certificate = &router.Certificate{
			ID:        *certID,
			Cert:      *certCert,
			Key:       key,
			CreatedAt: *certCreatedAt,
			UpdatedAt: *certUpdatedAt,
		}
		if route.Unreadable = secrets.unreadable(); route.Unreadable != "" {
			route.Certificate = nil
		}
	}
	return &route, nil
}

// RouteListScope is the caller filter for a route page. UserScope false
// returns every route, including system apps. That is what the router and
// the host firewall need. A user token sets UserScope and only sees apps
// they own or collaborate on, with catalog-internal apps hidden. AnyOwner
// keeps UserScope's catalog filter and drops the owner and grant filter
// (the acme:issue service token).
type RouteListScope struct {
	UserScope     bool
	AnyOwner      bool
	Owner         string
	GrantKeys     []string
	PlatformNames []string
}

func (r *RouteRepo) ListPage(scope RouteListScope, before *time.Time, beforeID, beforeType string, count int) ([]*router.Route, error) {
	if count < 1 {
		return []*router.Route{}, nil
	}
	return r.listScope(scope, before, beforeID, beforeType, &count)
}

// ListScope is every route of scope, newest first.
func (r *RouteRepo) ListScope(scope RouteListScope) ([]*router.Route, error) {
	return r.listScope(scope, nil, "", "", nil)
}

func (r *RouteRepo) listScope(scope RouteListScope, before *time.Time, beforeID, beforeType string, limit *int) ([]*router.Route, error) {
	names := scope.PlatformNames
	if names == nil {
		names = []string{}
	}
	var ts interface{}
	if before != nil {
		ts = *before
	}
	query, args := "route_list_page", []interface{}{ts, beforeID, beforeType, limit, scope.UserScope, names}
	if scope.UserScope && !scope.AnyOwner {
		// Only the exact form of an id names an app, as in authz.GrantFor.
		appIDs := []string{}
		for _, key := range scope.GrantKeys {
			if len(key) == 36 && idPattern.MatchString(key) {
				appIDs = append(appIDs, key)
			}
		}
		query, args = "route_list_page_user", append(args, scope.Owner, appIDs)
	}
	rows, err := r.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	var keys []routePageKey
	for rows.Next() {
		var key routePageKey
		if err := rows.Scan(&key.routeType, &key.id); err != nil {
			rows.Close()
			return nil, err
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(keys) == 0 {
		return []*router.Route{}, nil
	}
	var httpIDs, tcpIDs []string
	for _, key := range keys {
		switch key.routeType {
		case "http":
			httpIDs = append(httpIDs, key.id)
		case "tcp":
			tcpIDs = append(tcpIDs, key.id)
		}
	}
	httpByID, err := r.listHTTPByIDs(httpIDs)
	if err != nil {
		return nil, err
	}
	tcpByID, err := r.listTCPByIDs(tcpIDs)
	if err != nil {
		return nil, err
	}
	out := make([]*router.Route, 0, len(keys))
	for _, key := range keys {
		var route *router.Route
		switch key.routeType {
		case "http":
			route = httpByID[key.id]
		case "tcp":
			route = tcpByID[key.id]
		}
		if route == nil {
			// Deleted since its key was read. A page may not be short: that
			// is the end of the list.
			if limit == nil {
				continue
			}
			return nil, errors.New("controller: route page row missing")
		}
		out = append(out, route)
	}
	return out, nil
}

type routePageKey struct {
	routeType string
	id        string
}

func (r *RouteRepo) listHTTPByIDs(ids []string) (map[string]*router.Route, error) {
	out := map[string]*router.Route{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := r.db.Query("http_route_list_by_ids", ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	secrets := newSecretReader(r.db, r.mark)
	for rows.Next() {
		route, err := scanHTTPRoute(secrets, rows)
		if err != nil {
			return nil, err
		}
		keepRoute(out, route)
	}
	return out, rows.Err()
}

func (r *RouteRepo) listTCPByIDs(ids []string) (map[string]*router.Route, error) {
	out := map[string]*router.Route{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := r.db.Query("tcp_route_list_by_ids", ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	secrets := newSecretReader(r.db, r.mark)
	for rows.Next() {
		route, err := scanTCPRoute(secrets, rows)
		if err != nil {
			return nil, err
		}
		keepRoute(out, route)
	}
	return out, rows.Err()
}

func keepRoute(dst map[string]*router.Route, route *router.Route) {
	if route == nil || route.ID == "" {
		return
	}
	prev, ok := dst[route.ID]
	if !ok || (prev.Certificate == nil && route.Certificate != nil) {
		dst[route.ID] = route
	}
}

func (r *RouteRepo) List(parentRef string) ([]*router.Route, error) {
	httpRoutes, err := r.listHTTP(parentRef)
	if err != nil {
		return nil, err
	}
	tcpRoutes, err := r.listTCP(parentRef)
	if err != nil {
		return nil, err
	}
	return append(httpRoutes, tcpRoutes...), nil
}

func (r *RouteRepo) listHTTP(parentRef string) ([]*router.Route, error) {
	var (
		rows *pgx.Rows
		err  error
	)
	if parentRef != "" {
		rows, err = r.db.Query("http_route_list_by_parent_ref", parentRef)
	} else {
		rows, err = r.db.Query("http_route_list")
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var routes []*router.Route
	secrets := newSecretReader(r.db, r.mark)
	for rows.Next() {
		route, err := scanHTTPRoute(secrets, rows)
		if err != nil {
			return nil, err
		}
		routes = append(routes, route)
	}
	return routes, rows.Err()
}

func (r *RouteRepo) listTCP(parentRef string) ([]*router.Route, error) {
	var (
		rows *pgx.Rows
		err  error
	)
	if parentRef != "" {
		rows, err = r.db.Query("tcp_route_list_by_parent_ref", parentRef)
	} else {
		rows, err = r.db.Query("tcp_route_list")
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var routes []*router.Route
	secrets := newSecretReader(r.db, r.mark)
	for rows.Next() {
		route, err := scanTCPRoute(secrets, rows)
		if err != nil {
			return nil, err
		}
		routes = append(routes, route)
	}
	return routes, rows.Err()
}

// Update changes a route, to any service as Add.
func (r *RouteRepo) Update(route *router.Route) error { return r.UpdateOwned(route, nil) }

// UpdateOwned is Update with the rule of AddOwned.
func (r *RouteRepo) UpdateOwned(route *router.Route, app *ct.App) error {
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	if err := holdRouteApp(tx, route, app); err != nil {
		tx.Rollback()
		return err
	}
	switch route.Type {
	case "http":
		err = r.updateHTTP(tx, route)
	case "tcp":
		err = r.updateTCP(tx, route)
	default:
		err = ErrRouteNotFound
	}
	if err == pgx.ErrNoRows {
		err = ErrRouteNotFound
	}
	if err != nil {
		tx.Rollback()
		return err
	}

	if err := createRouteEvent(tx, route, ct.EventTypeRoute); err != nil {
		tx.Rollback()
		return err
	}
	// The last thing before the commit: see serviceNamesLock.
	if err := lockRouteService(tx, route, app); err != nil {
		tx.Rollback()
		return err
	}
	return routeCommitErr(tx.Commit())
}

func (r *RouteRepo) updateHTTP(tx *postgres.DBTx, route *router.Route) error {
	current, err := scanHTTPRoute(secretsOf(tx), tx.QueryRow("http_route_select", route.ID))
	if err != nil {
		return err
	}
	limit, err := keptHTTPConcurrency(route.MaxConcurrentRequests, current.MaxConcurrentRequests)
	if err != nil {
		return err
	}
	route.MaxConcurrentRequests = limit
	if current.ParentRef != "" && limit != current.MaxConcurrentRequests {
		if err := r.syncHTTPConcurrency(tx, current.ParentRef, limit, route.ID); err != nil {
			return err
		}
	}
	if err := tx.QueryRow(
		"http_route_update",
		route.ParentRef,
		route.Service,
		route.Port,
		route.Leader,
		route.Sticky,
		route.Path,
		route.DisableKeepAlives,
		route.ManagedCertificateDomain,
		route.MaxConcurrentRequests,
		route.ID,
		route.Domain,
	).Scan(
		&route.ID,
		&route.ParentRef,
		&route.Service,
		&route.Port,
		&route.Leader,
		&route.DrainBackends,
		&route.Domain,
		&route.Sticky,
		&route.Path,
		&route.DisableKeepAlives,
		&route.MaxConcurrentRequests,
		&route.ManagedCertificateDomain,
		&route.CreatedAt,
		&route.UpdatedAt,
	); err != nil {
		return err
	}

	// Create managed certificate if ManagedCertificateDomain is set and doesn't already exist
	hasManagedCert := route.ManagedCertificateDomain != nil && *route.ManagedCertificateDomain != ""
	if hasManagedCert {
		if err := r.ensureManagedCertificate(tx, route); err != nil {
			return err
		}
		// When using managed certificates, don't process manual certs - just return
		// The managed cert has been linked by ensureManagedCertificate
		return nil
	}

	// Check if we need to remove the certificate (when Certificate is nil and no legacy cert)
	hasCert := route.Certificate != nil && (route.Certificate.Cert != "" || route.Certificate.Key != "")
	hasLegacyCert := route.LegacyTLSCert != "" || route.LegacyTLSKey != ""
	if !hasCert && !hasLegacyCert {
		// Remove any existing route-certificate mapping
		if err := tx.Exec("route_certificate_delete_by_route_id", route.ID); err != nil {
			return err
		}
		return nil
	}

	return r.addRouteCertWithTx(tx, route)
}

func (r *RouteRepo) updateTCP(tx *postgres.DBTx, route *router.Route) error {
	current, err := scanTCPRoute(secretsOf(tx), tx.QueryRow("tcp_route_select", route.ID))
	if err != nil {
		return err
	}
	// A pre-bind port (3000–3500) may stay. Changing it must land in the window.
	if route.Port != current.Port && !tcprouteport.Allowed(int(route.Port)) {
		return tcprouteport.ErrWindow
	}
	mode := router.NormalizeTLSMode(route.TLSMode)
	if !router.ValidTLSMode(mode) {
		return ErrRouteInvalid
	}
	route.TLSMode = mode
	if err := tx.QueryRow(
		"tcp_route_update",
		route.ParentRef,
		route.Service,
		route.Port,
		route.Leader,
		route.Domain,
		route.TLSMode,
		route.ManagedCertificateDomain,
		route.ID,
	).Scan(
		&route.ID,
		&route.ParentRef,
		&route.Service,
		&route.Port,
		&route.Leader,
		&route.DrainBackends,
		&route.Domain,
		&route.TLSMode,
		&route.ManagedCertificateDomain,
		&route.CreatedAt,
		&route.UpdatedAt,
	); err != nil {
		return err
	}

	hasManagedCert := route.ManagedCertificateDomain != nil && *route.ManagedCertificateDomain != ""
	if hasManagedCert {
		return r.ensureManagedCertificate(tx, route)
	}

	hasCert := route.Certificate != nil && (route.Certificate.Cert != "" || route.Certificate.Key != "")
	hasLegacyCert := route.LegacyTLSCert != "" || route.LegacyTLSKey != ""
	if !hasCert && !hasLegacyCert {
		if err := tx.Exec("tcp_route_certificate_delete_by_route_id", route.ID); err != nil {
			return err
		}
		return nil
	}
	return r.addRouteCertWithTx(tx, route)
}

// resolveCreateHTTPConcurrency stores one cap for every live HTTP route of a
// parent. An omitted or zero value copies a sibling, or 512 when this is the
// first route. An explicit value that differs from a sibling is rejected.
// Create does not retune the other routes.
func (r *RouteRepo) resolveCreateHTTPConcurrency(tx *postgres.DBTx, route *router.Route) error {
	if route.MaxConcurrentRequests < 0 || route.MaxConcurrentRequests > router.MaxMaxConcurrentRequests {
		return ErrHTTPConcurrencyRange
	}
	if route.ParentRef == "" {
		if route.MaxConcurrentRequests == 0 {
			route.MaxConcurrentRequests = router.DefaultMaxConcurrentRequests
		}
		return nil
	}
	var sibling int
	err := tx.QueryRow("http_route_concurrency_for_parent", route.ParentRef).Scan(&sibling)
	if err == pgx.ErrNoRows {
		if route.MaxConcurrentRequests == 0 {
			route.MaxConcurrentRequests = router.DefaultMaxConcurrentRequests
		}
		return nil
	}
	if err != nil {
		return err
	}
	if route.MaxConcurrentRequests == 0 {
		route.MaxConcurrentRequests = sibling
		return nil
	}
	if route.MaxConcurrentRequests != sibling {
		return ErrHTTPConcurrencyMismatch
	}
	return nil
}

// keptHTTPConcurrency keeps the stored cap when an update omits the field.
// Zero is omitted JSON, not unlimited.
func keptHTTPConcurrency(incoming, current int) (int, error) {
	if incoming < 0 || incoming > router.MaxMaxConcurrentRequests {
		return 0, ErrHTTPConcurrencyRange
	}
	if incoming == 0 {
		if current <= 0 {
			return router.DefaultMaxConcurrentRequests, nil
		}
		return current, nil
	}
	return incoming, nil
}

// syncHTTPConcurrency writes limit onto every other live HTTP route of parent
// and emits a route event for each one. The route being updated is skipped
// because Update emits its event after the row write.
func (r *RouteRepo) syncHTTPConcurrency(tx *postgres.DBTx, parent string, limit int, skipID string) error {
	if err := tx.Exec("http_route_set_concurrency", parent, limit); err != nil {
		return err
	}
	rows, err := tx.Query("http_route_list_by_parent_ref", parent)
	if err != nil {
		return err
	}
	seen := map[string]struct{}{}
	var changed []*router.Route
	for rows.Next() {
		route, err := scanHTTPRoute(secretsOf(r.db), rows)
		if err != nil {
			rows.Close()
			return err
		}
		if route.ID == skipID {
			continue
		}
		if _, ok := seen[route.ID]; ok {
			continue
		}
		seen[route.ID] = struct{}{}
		changed = append(changed, route)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	// Events use the same connection. Write them after the list is closed.
	for _, route := range changed {
		if err := createRouteEvent(tx, route, ct.EventTypeRoute); err != nil {
			return err
		}
	}
	return nil
}

func routeCommitErr(err error) error {
	if err == nil {
		return nil
	}
	if postgres.IsPostgresCode(err, postgres.RaiseException) && strings.Contains(err.Error(), "max_concurrent_requests") {
		return ErrHTTPConcurrencyMismatch
	}
	return err
}

func (r *RouteRepo) Delete(route *router.Route) error {
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	if err := holdRouteApp(tx, route, nil); err != nil {
		tx.Rollback()
		return err
	}
	switch route.Type {
	case "http":
		err = tx.Exec("http_route_delete", route.ID)
	case "tcp":
		err = tx.Exec("tcp_route_delete", route.ID)
	default:
		err = ErrRouteNotFound
	}
	if postgres.IsPostgresCode(err, postgres.RaiseException) {
		err = ErrRouteInvalid
	}
	if err != nil {
		tx.Rollback()
		return err
	}
	if err := createRouteEvent(tx, route, ct.EventTypeRouteDeletion); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func createRouteEvent(tx *postgres.DBTx, route *router.Route, typ ct.EventType) error {
	var appID string
	if strings.HasPrefix(route.ParentRef, ct.RouteParentRefPrefix) {
		appID = strings.TrimPrefix(route.ParentRef, ct.RouteParentRefPrefix)
	}
	return createEventOfRoute(tx, route, appID, typ)
}

// createEventOfRoute is for a route that can name an app that never was.
func createEventOfRoute(tx *postgres.DBTx, route *router.Route, appID string, typ ct.EventType) error {
	return CreateEvent(tx, &ct.Event{
		AppID:      appID,
		ObjectID:   route.ID,
		ObjectType: typ,
	}, route)
}
