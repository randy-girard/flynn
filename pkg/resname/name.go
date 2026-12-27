// Package resname builds database resource app names.
//
// Postgres, Redis, MySQL, MongoDB, ClickHouse and Kafka instances use
// <engine>-<word>-<5 digits>, for example postgresql-concave-48291,
// redis-harbor-48291, mongodb-harbor-48291 and kafka-inlet-48291. Older
// <prefix>-<word>-<6 letters> names (mongodb-harbor-kxmnpq) are still
// recognized.
// Callers retry when the name is already taken so two resources never share it.
package resname

import (
	"crypto/rand"
	"slices"
	"sort"
	"strings"
)

// words are short readable names. The six-letter suffix is what makes the
// full name unique.
var words = []string{
	"alder", "alpine", "amber", "arroyo", "aspen", "atoll", "basin", "bayou",
	"bluff", "boulder", "brook", "canyon", "cape", "cay", "cedar", "chaparral",
	"cliff", "comet", "concave", "cove", "creek", "delta", "dune", "ember",
	"estuary", "fen", "fjord", "glacier", "glen", "gorge", "granite", "grove",
	"harbor", "heath", "highland", "horizon", "inlet", "island", "juniper",
	"kelp", "knoll", "lagoon", "lake", "ledge", "marsh", "meadow", "mesa",
	"mist", "moraine", "north", "orchid", "oxbow", "peak", "pebble", "pine",
	"plateau", "pond", "prairie", "quartz", "range", "reef", "ridge", "river",
	"rock", "savanna", "shore", "sierra", "spruce", "summit", "swamp", "tide",
	"timber", "tundra", "upland", "valley", "vista", "willow", "woodland",
	"yarrow",
}

const alphabet = "abcdefghijklmnopqrstuvwxyz"

const digitAlphabet = "0123456789"

const postgresAttachPrefix = "FLYNN_POSTGRESQL_"

const redisAttachPrefix = "FLYNN_REDIS_"

const mysqlAttachPrefix = "FLYNN_MYSQL_"

const mongodbAttachPrefix = "FLYNN_MONGODB_"

const clickhouseAttachPrefix = "FLYNN_CLICKHOUSE_"

const kafkaAttachPrefix = "FLYNN_KAFKA_"

var attachmentColors = []string{
	"AMBER", "BLACK", "BLUE", "BROWN", "CYAN", "GOLD", "GRAY", "GREEN",
	"INDIGO", "LIME", "MAGENTA", "NAVY", "ORANGE", "PINK", "PURPLE", "RED",
	"TEAL", "VIOLET", "WHITE", "YELLOW",
}

// Name returns prefix-word-xxxxxx (older letter form; new engines use digits). taken reports names already in use.
// A nil taken accepts the first name.
func Name(prefix string, taken func(string) bool) string {
	prefix = strings.ToLower(strings.Trim(strings.TrimSpace(prefix), "-"))
	if prefix == "" {
		prefix = "db"
	}
	for i := 0; i < 32; i++ {
		name := prefix + "-" + words[index(len(words))] + "-" + letters(6)
		if taken == nil || !taken(name) {
			return name
		}
	}
	return prefix + "-" + words[index(len(words))] + "-" + letters(8)
}

// EndsInUUID tells whether name is <something>-<UUID>, for example
// redis-550e8400-e29b-41d4-a716-446655440000. Until 2026-09-26 the plugins for
// Redis, Kafka and ClickHouse gave their instance apps such names.
func EndsInUUID(name string) bool {
	i := len(name) - 37
	if i < 1 || name[i] != '-' {
		return false
	}
	for j, c := range []byte(name[i+1:]) {
		switch j {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !strings.ContainsRune("0123456789abcdefABCDEF", rune(c)) {
				return false
			}
		}
	}
	return true
}

// IsolatedService is a provisioned datastore app (postgresql-concave-48291,
// redis-harbor-48291, mysql-inlet-48291, or the older pg-harbor-kxmnpq /
// redis-harbor-abcdef / mysql-harbor-kxmnpq forms). User jobs resolve
// leader.<name>.discoverd for these; other discoverd names stay internal.
func IsolatedService(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	if postgresInstanceName(name) || redisInstanceName(name) || mysqlInstanceName(name) ||
		digitInstanceName("mongodb-", name) || digitInstanceName("clickhouse-", name) ||
		digitInstanceName("kafka-", name) {
		return true
	}
	i := strings.IndexByte(name, '-')
	if i <= 0 || i == len(name)-1 {
		return false
	}
	switch name[:i] {
	case "pg", "mysql", "redis", "mongodb", "mongo", "kafka", "clickhouse":
	default:
		return false
	}
	j := strings.LastIndexByte(name, '-')
	if j <= i {
		return false
	}
	suffix := name[j+1:]
	if n := len(suffix); n < 6 || n > 8 {
		return false
	}
	for _, c := range suffix {
		if c < 'a' || c > 'z' {
			return false
		}
	}
	word := name[i+1 : j]
	if word == "" {
		return false
	}
	for _, c := range word {
		if c < 'a' || c > 'z' {
			return false
		}
	}
	return true
}

// Canonical turns the argument of `pg:psql <name>` into the resource app name.
// A bare word-xxxxxx is prefixed with the plugin command. A name that already
// starts with that prefix is kept, including older redis-<uuid> apps.
func Canonical(command, name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	prefix := strings.ToLower(strings.TrimSpace(command))
	if name == "" || prefix == "" {
		return name
	}
	if name == prefix || strings.HasPrefix(name, prefix+"-") {
		return name
	}
	if prefix == "pg" && strings.HasPrefix(name, "postgresql-") {
		return name
	}
	return prefix + "-" + name
}

func postgresInstanceName(name string) bool {
	return digitInstanceName("postgresql-", name)
}

func redisInstanceName(name string) bool {
	return digitInstanceName("redis-", name)
}

func mysqlInstanceName(name string) bool {
	return digitInstanceName("mysql-", name)
}

// digitInstanceName matches <p><owner>-<5 to 8 digits>.
func digitInstanceName(p, name string) bool {
	if !strings.HasPrefix(name, p) {
		return false
	}
	rest := name[len(p):]
	j := strings.LastIndexByte(rest, '-')
	if j <= 0 || j == len(rest)-1 {
		return false
	}
	suffix := rest[j+1:]
	if n := len(suffix); n < 5 || n > 8 {
		return false
	}
	for _, c := range suffix {
		if c < '0' || c > '9' {
			return false
		}
	}
	owner := rest[:j]
	if owner == "" {
		return false
	}
	for _, c := range owner {
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' {
			continue
		}
		return false
	}
	return owner[0] != '-' && owner[len(owner)-1] != '-'
}

func letters(n int) string {
	return fromAlphabet(alphabet, n)
}

func digits(n int) string {
	return fromAlphabet(digitAlphabet, n)
}

func fromAlphabet(set string, n int) string {
	buf := make([]byte, n)
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		panic(err)
	}
	for i := range buf {
		buf[i] = set[int(raw[i])%len(set)]
	}
	return string(buf)
}

func index(n int) int {
	if n <= 1 {
		return 0
	}
	var b [1]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return int(b[0]) % n
}

// identityEnv is the resource app name on a provision response, the URL
// variable that engine uses for the first attachment on an app, and the color
// attachment prefix (FLYNN_<RESOURCE>_<COLOR>_URL) that engine uses for every
// provision and attach.
var identityEnv = []struct{ name, url, attach string }{
	{"FLYNN_REDIS", "REDIS_URL", redisAttachPrefix},
	{"FLYNN_KAFKA", "KAFKA_URL", kafkaAttachPrefix},
	{"FLYNN_CLICKHOUSE", "CLICKHOUSE_URL", clickhouseAttachPrefix},
	{"FLYNN_MYSQL", "DATABASE_URL", mysqlAttachPrefix},
	{"FLYNN_MONGO", "DATABASE_URL", mongodbAttachPrefix},
	{"FLYNN_MONGODB", "DATABASE_URL", mongodbAttachPrefix},
	{"FLYNN_POSTGRES", "DATABASE_URL", postgresAttachPrefix},
}

// attachPrefix is the color attachment prefix (FLYNN_<RESOURCE>_) for the
// engine identified in a provision env, or "" when the engine is unknown.
func attachPrefix(incoming map[string]string) string {
	if incoming == nil {
		return ""
	}
	for _, id := range identityEnv {
		if strings.TrimSpace(incoming[id.name]) != "" {
			return id.attach
		}
	}
	return ""
}

func conventionalURL(k string) bool {
	switch k {
	case "DATABASE_URL", "REDIS_URL", "KAFKA_URL", "CLICKHOUSE_URL":
		return true
	}
	return false
}

// MergeAttachment copies a provision response onto an app.
// Every provision and attach sets FLYNN_<RESOURCE>_<COLOR>_URL (Postgres,
// Redis, MySQL, MongoDB, ClickHouse and Kafka) unless --as names the
// attachment (NAME_URL, or FLYNN_<RESOURCE>_<COLOR>_URL when --as is a color).
// A new provision also sets the engine's conventional URL when that key is
// free (DATABASE_URL for Postgres/MySQL/MongoDB, REDIS_URL, CLICKHOUSE_URL, or
// KAFKA_URL). Attaching an existing resource never sets the conventional URL.
// Incoming color URLs are reused so the resource record and app release share
// one color key. An engine with no known color prefix falls back to
// PREFIX_WORD_SUFFIX_DATABASE_URL plus the engine's usual URL when unused, and
// --as NAME_URL. Host, user, password, and FLYNN_* identity keys stay on the
// resource record, not the app. Kafka is the exception: the CLIENT listener
// requires the tenant certificate and SCRAM password, so those keys are copied
// with the URL.
func MergeAttachment(existing, incoming map[string]string, as string, newProvision bool) map[string]string {
	out := map[string]string{}
	if len(incoming) == 0 {
		return out
	}
	name, conv := Identity(incoming)
	url := connectionURL(incoming, conv)
	if url == "" || name == "" {
		return out
	}
	taken := func(k string) bool {
		return strings.TrimSpace(existing[k]) != "" || out[k] != ""
	}
	prefix := attachPrefix(incoming)
	if prefix == "" {
		if key := ExtraDatabaseURL(name, taken); key != "" {
			out[key] = url
		}
		if key := AsURLKey(as); key != "" && !taken(key) {
			out[key] = url
		}
		if conv != "" && !taken(conv) {
			out[conv] = url
		}
		copyKafkaClientEnv(out, incoming)
		return out
	}
	mergeURL(out, existing, incoming, Engine{Prefix: prefix, URL: conv}, url, as, newProvision)
	copyKafkaClientEnv(out, incoming)
	return out
}

// mergeURL adds the URL variables of one attachment to out.
func mergeURL(out, existing, incoming map[string]string, e Engine, url, as string, newProvision bool) {
	taken := func(k string) bool {
		return strings.TrimSpace(existing[k]) != "" || out[k] != ""
	}
	if strings.TrimSpace(as) != "" {
		if key := attachmentURLKey(e.Prefix, as, taken); key != "" {
			out[key] = url
		}
	} else if !e.colorAlreadySet(existing, url) {
		key := e.reuseIncomingColor(incoming, taken)
		if key == "" {
			key = colorURL(e.Prefix, taken)
		}
		out[key] = url
	}
	if newProvision && e.URL != "" && !taken(e.URL) {
		out[e.URL] = url
	}
}

// kafkaClientEnvKeys are required to open the CLIENT listener. Mutual TLS
// and SCRAM cannot be reconstructed from KAFKA_URL, and discoverd does not
// give user jobs the broker certificate. They are copied onto the app release
// with the attachment URL.
// attachmentEnvKeys are Flynn-defined attachment variables. They are stored
// as FLYNN_<RESOURCE>_* and copied onto the app with the URL. legacy is the
// name plugins used before that prefix; a provision that still sends it is
// copied under the prefixed name. Server private keys are not in this list.
var attachmentEnvKeys = []struct{ key, legacy string }{
	{"FLYNN_KAFKA_TLS_ENABLED", "KAFKA_TLS_ENABLED"},
	{"FLYNN_KAFKA_TRUSTED_CERT", "KAFKA_TRUSTED_CERT"},
	{"FLYNN_KAFKA_CLIENT_CERT", "KAFKA_CLIENT_CERT"},
	{"FLYNN_KAFKA_CLIENT_CERT_KEY", "KAFKA_CLIENT_CERT_KEY"},
	{"FLYNN_KAFKA_SASL_MECHANISM", "KAFKA_SASL_MECHANISM"},
	{"FLYNN_KAFKA_SASL_USERNAME", "KAFKA_SASL_USERNAME"},
	{"FLYNN_KAFKA_SASL_PASSWORD", "KAFKA_SASL_PASSWORD"},
	{"FLYNN_KAFKA_TOPIC_PREFIX", "KAFKA_TOPIC_PREFIX"},
	{"FLYNN_KAFKA_BOOTSTRAP_SERVERS", "KAFKA_BOOTSTRAP_SERVERS"},
	{"FLYNN_MONGODB_TRUSTED_CERT", "MONGO_TRUSTED_CERT"},
	{"FLYNN_MONGODB_TLS_ENABLED", "MONGO_TLS_ENABLED"},
	{"FLYNN_CLICKHOUSE_TRUSTED_CERT", "CLICKHOUSE_TRUSTED_CERT"},
	{"FLYNN_CLICKHOUSE_TLS_ENABLED", "CLICKHOUSE_TLS_ENABLED"},
	{"FLYNN_REDIS_TRUSTED_CERT", "REDIS_TRUSTED_CERT"},
	{"FLYNN_REDIS_TLS_ENABLED", "REDIS_TLS_ENABLED"},
	{"FLYNN_MYSQL_TRUSTED_CERT", "MYSQL_TRUSTED_CERT"},
	{"FLYNN_MYSQL_TLS_ENABLED", "MYSQL_TLS_ENABLED"},
	{"FLYNN_POSTGRES_ROLE", "POSTGRES_ROLE"},
	{"FLYNN_POSTGRES_LEADER", "POSTGRES_LEADER"},
	{"FLYNN_POSTGRES_PRIMARY_URL", "POSTGRES_PRIMARY_URL"},
	{"FLYNN_POSTGRES_REPLICA_PENDING", "REPLICA_PENDING"},
	{"FLYNN_POSTGRES_AUTO_FAILOVER", "AUTO_FAILOVER"},
	{"FLYNN_REDIS_ROLE", "REDIS_ROLE"},
	{"FLYNN_REDIS_LEADER", "REDIS_LEADER"},
	{"FLYNN_REDIS_REPLICA_PENDING", "REPLICA_PENDING"},
	{"FLYNN_REDIS_AUTO_FAILOVER", "AUTO_FAILOVER"},
	{"FLYNN_MYSQL_ROLE", "MYSQL_ROLE"},
	{"FLYNN_MYSQL_LEADER", "MYSQL_LEADER"},
	{"FLYNN_MYSQL_PRIMARY_HOST", "MYSQL_PRIMARY_HOST"},
	{"FLYNN_MYSQL_REPLICA_PENDING", "REPLICA_PENDING"},
	{"FLYNN_MYSQL_AUTO_FAILOVER", "AUTO_FAILOVER"},
}

func copyKafkaClientEnv(out, incoming map[string]string) {
	if len(out) == 0 || incoming == nil {
		return
	}
	engine := attachmentEnginePrefix(incoming)
	for _, item := range attachmentEnvKeys {
		if engine != "" && !strings.HasPrefix(item.key, engine) {
			continue
		}
		if engine == "" && strings.TrimSpace(incoming[item.key]) == "" {
			continue
		}
		v := strings.TrimSpace(incoming[item.key])
		if v == "" && item.legacy != "" {
			v = strings.TrimSpace(incoming[item.legacy])
		}
		if v != "" {
			out[item.key] = v
		}
	}
}

// attachmentEnginePrefix is the FLYNN_<RESOURCE>_ stem for a provision env.
func attachmentEnginePrefix(incoming map[string]string) string {
	switch {
	case strings.TrimSpace(incoming["FLYNN_POSTGRES"]) != "":
		return "FLYNN_POSTGRES_"
	case strings.TrimSpace(incoming["FLYNN_REDIS"]) != "":
		return "FLYNN_REDIS_"
	case strings.TrimSpace(incoming["FLYNN_MYSQL"]) != "":
		return "FLYNN_MYSQL_"
	case strings.TrimSpace(incoming["FLYNN_MONGODB"]) != "" || strings.TrimSpace(incoming["FLYNN_MONGO"]) != "":
		return "FLYNN_MONGODB_"
	case strings.TrimSpace(incoming["FLYNN_KAFKA"]) != "":
		return "FLYNN_KAFKA_"
	case strings.TrimSpace(incoming["FLYNN_CLICKHOUSE"]) != "":
		return "FLYNN_CLICKHOUSE_"
	default:
		return ""
	}
}

// attachmentURL is whether key is FLYNN_<RESOURCE>_<COLOR>_URL. A client name
// that ends with _URL looks the same.
func (e Engine) attachmentURL(key string) bool {
	return colorURLKey(e.Prefix, key) && !slices.Contains(e.Client, key)
}

// ownColor is whether key can name the attachment of a provision response or a
// record. The word of a built-in engine can be any. Another plugin may answer
// more URLs than its manifest names (FLYNN_RABBITMQ_ADMIN_URL), so there it must
// be a color.
func (e Engine) ownColor(key string) bool {
	return e.attachmentURL(key) && (BuiltIn(e.Prefix) || paletteURL(e.Prefix, key))
}

func (e Engine) colorAlreadySet(existing map[string]string, url string) bool {
	for k, v := range existing {
		if v == url && e.attachmentURL(k) {
			return true
		}
	}
	return false
}

func (e Engine) reuseIncomingColor(incoming map[string]string, taken func(string) bool) string {
	var keys []string
	for k := range incoming {
		if e.ownColor(k) && (taken == nil || !taken(k)) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		return ""
	}
	return keys[0]
}

// EnvPrefix is the env stem for a resource app name (pg-willow-acmaos →
// PG_WILLOW_ACMAOS).
func EnvPrefix(resourceApp string) string {
	prefix, word, suffix, ok := splitAppName(resourceApp)
	if !ok {
		name := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(resourceApp), "-", "_"))
		return strings.Trim(name, "_")
	}
	return strings.ToUpper(prefix + "_" + word + "_" + suffix)
}

// UnsetAttachment is the env:unset map for removing a resource from an app.
// Keys still matching the resource record, any *_URL with the same connection
// string, and PREFIX_* keys for this resource name are cleared.
func UnsetAttachment(release, resource map[string]string) map[string]*string {
	env := map[string]*string{}
	if release == nil || resource == nil {
		return env
	}
	// MergeAttachment copies trimmed values (a PEM loses its final newline),
	// so a trimmed match counts (DATA-67).
	for k, v := range resource {
		if rv, ok := release[k]; ok && (rv == v || rv == strings.TrimSpace(v)) {
			env[k] = nil
		}
	}
	for k, v := range release {
		if !strings.HasSuffix(k, "_URL") || !strings.Contains(v, "://") {
			continue
		}
		for _, rv := range resource {
			if v == rv || v == strings.TrimSpace(rv) {
				env[k] = nil
				break
			}
		}
	}
	name, _ := Identity(resource)
	// An attachment key copied from another resource (a follower's
	// FLYNN_REDIS_LEADER) can still name this one after a failover rewrote
	// that resource's env. Left behind, it keeps the delete guard refusing
	// this resource's app.
	if name != "" {
		for k, v := range release {
			if isAttachmentEnvKey(k) && strings.EqualFold(strings.TrimSpace(v), name) {
				env[k] = nil
			}
		}
	}
	if prefix := EnvPrefix(name); prefix != "" {
		p := prefix + "_"
		for k := range release {
			if strings.HasPrefix(k, p) {
				env[k] = nil
			}
		}
	}
	return env
}

// attachmentEnvPrefixes are the FLYNN_<RESOURCE>_ stems copied onto an app.
// FLYNN_POSTGRES_ does not match FLYNN_POSTGRESQL_, and FLYNN_MONGO_ does not
// match FLYNN_MONGODB_.
var attachmentEnvPrefixes = []string{
	"FLYNN_POSTGRESQL_",
	"FLYNN_POSTGRES_",
	"FLYNN_REDIS_",
	"FLYNN_MYSQL_",
	"FLYNN_MONGODB_",
	"FLYNN_MONGO_",
	"FLYNN_KAFKA_",
	"FLYNN_CLICKHOUSE_",
}

func isAttachmentEnvKey(key string) bool {
	for _, prefix := range attachmentEnvPrefixes {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

// FreeToUnset is whether the locked key is a FLYNN_<RESOURCE>_* name of an
// engine of which the app has no add-on, and no add-on gives its value. It came with a copy of another app's
// env, as in a preview app, so nothing else takes it away.
func FreeToUnset(key, value string, resourceEnvs ...map[string]string) bool {
	if !isAttachmentEnvKey(key) {
		return false
	}
	engine := strings.Join(strings.SplitN(key, "_", 3)[:2], "_")
	engine = strings.TrimSuffix(strings.TrimSuffix(engine, "QL"), "DB")
	for _, env := range resourceEnvs {
		for k, v := range env {
			if v != "" && (strings.HasPrefix(k, engine) || v == value) {
				return false
			}
		}
	}
	return true
}

// LockedKeys are release env vars currently owned by a resource attachment.
// FLYNN_<RESOURCE>_* keys are always locked. Legacy names (POSTGRES_ROLE, …)
// are locked while a resource still defines that name or its prefixed form.
// Any *_URL whose value still matches a resource connection string is locked
// (FLYNN_POSTGRESQL_AMBER_URL, ANALYTICS_URL, …).
func LockedKeys(release map[string]string, resourceEnvs ...map[string]string) map[string]string {
	locked := map[string]string{}
	if release == nil {
		return locked
	}
	urls := map[string]bool{}
	same := map[string]string{}
	legacyOwned := map[string]bool{}
	for _, re := range resourceEnvs {
		if re == nil {
			continue
		}
		if u := connectionURL(re, ""); u != "" {
			urls[u] = true
		}
		for k, v := range re {
			if strings.HasSuffix(k, "_URL") && v != "" {
				urls[v] = true
				same[k] = v
			}
		}
		for _, item := range attachmentEnvKeys {
			if strings.TrimSpace(re[item.key]) == "" && strings.TrimSpace(re[item.legacy]) == "" {
				continue
			}
			legacyOwned[item.key] = true
			if item.legacy != "" {
				legacyOwned[item.legacy] = true
			}
		}
	}
	for k, v := range release {
		if v == "" {
			continue
		}
		if isAttachmentEnvKey(k) || legacyOwned[k] {
			locked[k] = v
			continue
		}
		if !strings.HasSuffix(k, "_URL") {
			continue
		}
		if urls[v] || same[k] == v {
			locked[k] = v
		}
	}
	return locked
}

// ResourceEnv is the env stored on the controller resource record.
// MergeAttachment is what the app release gets (the attachment color or --as
// URL, plus DATABASE_URL / REDIS_URL on a new provision when that key is
// free). The resource itself keeps instance identity (FLYNN_POSTGRES /
// FLYNN_REDIS, role) so the dashboard and plugin CLI can find it. Extra
// incoming *_URL keys that the app did not receive are dropped so the
// resource page and env page show the same attachment. Split PGHOST/PGUSER
// keys stay off the resource.
func ResourceEnv(existing, incoming map[string]string, as string) map[string]string {
	return Engines(nil).ResourceEnv(existing, incoming, as)
}

// resourceEnv is incoming as the resource record has it, for an app that got
// merged.
func resourceEnv(merged, incoming map[string]string) map[string]string {
	if len(incoming) == 0 {
		return merged
	}
	out := map[string]string{}
	for k, v := range merged {
		out[k] = v
	}
	for k, v := range incoming {
		if strings.TrimSpace(v) == "" || conventionalURL(k) || splitCredentialKey(k) || k == "POSTGRES_URL" {
			continue
		}
		if strings.HasSuffix(k, "_URL") {
			if _, ok := merged[k]; !ok {
				continue
			}
		}
		out[k] = v
	}
	return out
}

// splitCredentialKey is a libpq/POSTGRES_* or Redis client piece that belongs
// on the isolated instance, not the tenant resource. Connection info stays in
// *_URL values. MYSQL_*, MONGO_*, CLICKHOUSE_* and KAFKA_* host/user keys are
// deliberately NOT listed: the console commands and plugin dashboards read them
// from the resource record, so ResourceEnv keeps copying them there.
func splitCredentialKey(k string) bool {
	switch k {
	case "PGHOST", "PGPORT", "PGUSER", "PGPASSWORD", "PGDATABASE", "PGSSLMODE",
		"POSTGRES_USER", "POSTGRES_PASSWORD", "POSTGRES_DB", "POSTGRES_HOST", "POSTGRES_PORT",
		"REDIS_HOST", "REDIS_PORT", "FLYNN_REDIS_TLS_ENABLED", "FLYNN_REDIS_TRUSTED_CERT",
		"REDIS_MASTER_HOST", "REDIS_MASTER_PORT", "REDIS_MASTER_PASSWORD", "REDIS_MASTER_CA":
		return true
	}
	return false
}

func connectionURL(incoming map[string]string, conv string) string {
	if conv != "" && strings.TrimSpace(incoming[conv]) != "" {
		return incoming[conv]
	}
	if v := strings.TrimSpace(incoming["POSTGRES_URL"]); v != "" {
		return v
	}
	return Engine{Prefix: attachPrefix(incoming), Client: attachmentClientURLs}.recordURL(incoming)
}

// attachmentClientURLs are the attachmentEnvKeys that lead to another instance.
var attachmentClientURLs = []string{"FLYNN_POSTGRES_PRIMARY_URL", "POSTGRES_PRIMARY_URL"}

// recordURL is the URL of the add-on in a resource record without the
// conventional URL: the one with a color, or else the --as name.
func (e Engine) recordURL(env map[string]string) string {
	var color, other []string
	for k, v := range env {
		switch {
		case !strings.HasSuffix(k, "_URL") || !strings.Contains(v, "://") || slices.Contains(e.Client, k):
		case e.Prefix != "" && e.ownColor(k):
			color = append(color, k)
		default:
			other = append(other, k)
		}
	}
	slices.Sort(color)
	slices.Sort(other)
	keys := append(color, other...)
	if len(keys) == 0 {
		return ""
	}
	return strings.TrimSpace(env[keys[0]])
}

// Identity is the resource app name and conventional URL key from a provision
// env (FLYNN_POSTGRES, FLYNN_MYSQL, FLYNN_REDIS, FLYNN_KAFKA, FLYNN_CLICKHOUSE,
// FLYNN_MONGO, FLYNN_MONGODB). The name is what operators grep, for example
// pg-harbor-kxmnpq.
func Identity(env map[string]string) (name, urlKey string) {
	if env == nil {
		return "", ""
	}
	for _, id := range identityEnv {
		if v := strings.TrimSpace(env[id.name]); v != "" {
			return v, id.url
		}
	}
	return "", ""
}

// ExtraDatabaseURL is PREFIX_WORD_SUFFIX_DATABASE_URL so the key matches the
// resource name (pg-harbor-kxmnpq → PG_HARBOR_KXMNPQ_DATABASE_URL). If that
// key is taken, an extra marker keeps the second resource distinct.
func ExtraDatabaseURL(resourceApp string, taken func(string) bool) string {
	prefix := EnvPrefix(resourceApp)
	if prefix == "" {
		return ""
	}
	key := prefix + "_DATABASE_URL"
	if taken != nil && taken(key) {
		return prefix + "_X_DATABASE_URL"
	}
	return key
}

// AsURLKey is the env var for --as NAME: NAME_URL. A trailing _URL on NAME
// is not doubled.
func AsURLKey(as string) string {
	as = strings.ToUpper(strings.TrimSpace(as))
	as = strings.TrimSuffix(as, "_URL")
	as = strings.Trim(as, "_")
	if as == "" {
		return ""
	}
	return as + "_URL"
}

// colorURL is FLYNN_<RESOURCE>_<COLOR>_URL for the given engine prefix and a
// color that taken does not already report.
func colorURL(prefix string, taken func(string) bool) string {
	if len(attachmentColors) == 0 {
		return prefix + "AMBER_URL"
	}
	start := index(len(attachmentColors))
	for i := 0; i < len(attachmentColors); i++ {
		color := attachmentColors[(start+i)%len(attachmentColors)]
		key := prefix + color + "_URL"
		if taken == nil || !taken(key) {
			return key
		}
	}
	return prefix + attachmentColors[start] + "_X_URL"
}

// attachmentURLKey is the env var for one --as attach onto an app. --as uses
// the same short name and appends _URL. A color (AMBER) or FLYNN_<RESOURCE>_AMBER
// becomes FLYNN_<RESOURCE>_AMBER_URL. Other names become NAME_URL. With no
// --as, a free color is chosen.
func attachmentURLKey(prefix, as string, taken func(string) bool) string {
	as = strings.ToUpper(strings.TrimSpace(as))
	as = strings.TrimSuffix(as, "_URL")
	as = strings.Trim(as, "_")
	if as == "" {
		return colorURL(prefix, taken)
	}
	if strings.HasPrefix(as, prefix) {
		return as + "_URL"
	}
	if isAttachmentColor(as) {
		return prefix + as + "_URL"
	}
	return as + "_URL"
}

// colorURLKey is FLYNN_<RESOURCE>_<COLOR>_URL (and the _X_ fallback) for the
// given engine prefix.
func colorURLKey(prefix, k string) bool {
	k = strings.TrimSpace(k)
	if !strings.HasPrefix(k, prefix) || !strings.HasSuffix(k, "_URL") {
		return false
	}
	mid := strings.TrimSuffix(strings.TrimPrefix(k, prefix), "_URL")
	if mid == "" {
		return false
	}
	for _, c := range mid {
		if c >= 'A' && c <= 'Z' || c == '_' {
			continue
		}
		return false
	}
	return true
}

// ColorDatabaseURL is FLYNN_POSTGRESQL_<COLOR>_URL for a color that taken
// does not already report.
func ColorDatabaseURL(taken func(string) bool) string {
	return colorURL(postgresAttachPrefix, taken)
}

// ColorRedisURL is FLYNN_REDIS_<COLOR>_URL for a color that taken does not
// already report.
func ColorRedisURL(taken func(string) bool) string {
	return colorURL(redisAttachPrefix, taken)
}

// ColorMySQLURL is FLYNN_MYSQL_<COLOR>_URL for a color that taken does not
// already report.
func ColorMySQLURL(taken func(string) bool) string {
	return colorURL(mysqlAttachPrefix, taken)
}

// ColorMongoDBURL is FLYNN_MONGODB_<COLOR>_URL for a color that taken does not
// already report.
func ColorMongoDBURL(taken func(string) bool) string {
	return colorURL(mongodbAttachPrefix, taken)
}

// ColorClickHouseURL is FLYNN_CLICKHOUSE_<COLOR>_URL for a color that taken
// does not already report.
func ColorClickHouseURL(taken func(string) bool) string {
	return colorURL(clickhouseAttachPrefix, taken)
}

// ColorKafkaURL is FLYNN_KAFKA_<COLOR>_URL for a color that taken does not
// already report.
func ColorKafkaURL(taken func(string) bool) string {
	return colorURL(kafkaAttachPrefix, taken)
}

// PostgresAppURLKey is the attachment env var for one postgres attach onto an
// app. With no --as, that is FLYNN_POSTGRESQL_<COLOR>_URL (reusing an incoming
// color when unused). --as NAME is NAME_URL (a color short name becomes
// FLYNN_POSTGRESQL_<COLOR>_URL). DATABASE_URL is added separately by
// MergeAttachment on a new provision when that key is free.
func PostgresAppURLKey(as string, incoming map[string]string, taken func(string) bool) string {
	as = strings.TrimSpace(as)
	if as != "" {
		return PostgresAttachmentURLKey(as, taken)
	}
	if key := (Engine{Prefix: postgresAttachPrefix}).reuseIncomingColor(incoming, taken); key != "" {
		return key
	}
	return ColorDatabaseURL(taken)
}

// PostgresAttachmentURLKey is the env var for one postgres --as attach. --as
// uses the same short name and appends _URL. A color (AMBER) or
// FLYNN_POSTGRESQL_AMBER becomes FLYNN_POSTGRESQL_AMBER_URL. Other names
// become NAME_URL. With no --as, a free color is chosen.
func PostgresAttachmentURLKey(as string, taken func(string) bool) string {
	return attachmentURLKey(postgresAttachPrefix, as, taken)
}

// PostgresColorURLKey is FLYNN_POSTGRESQL_<COLOR>_URL (and the _X_ fallback).
func PostgresColorURLKey(k string) bool {
	return colorURLKey(postgresAttachPrefix, k)
}

// RedisAttachmentURLKey is the env var for one redis --as attach. --as uses
// the same short name and appends _URL. A color (AMBER) or FLYNN_REDIS_AMBER
// becomes FLYNN_REDIS_AMBER_URL. Other names become NAME_URL. With no --as,
// a free color is chosen.
func RedisAttachmentURLKey(as string, taken func(string) bool) string {
	return attachmentURLKey(redisAttachPrefix, as, taken)
}

// RedisColorURLKey is FLYNN_REDIS_<COLOR>_URL (and the _X_ fallback).
func RedisColorURLKey(k string) bool {
	return colorURLKey(redisAttachPrefix, k)
}

// MySQLColorURLKey is FLYNN_MYSQL_<COLOR>_URL (and the _X_ fallback).
func MySQLColorURLKey(k string) bool {
	return colorURLKey(mysqlAttachPrefix, k)
}

// MongoDBColorURLKey is FLYNN_MONGODB_<COLOR>_URL (and the _X_ fallback).
func MongoDBColorURLKey(k string) bool {
	return colorURLKey(mongodbAttachPrefix, k)
}

// ClickHouseColorURLKey is FLYNN_CLICKHOUSE_<COLOR>_URL (and the _X_ fallback).
func ClickHouseColorURLKey(k string) bool {
	return colorURLKey(clickhouseAttachPrefix, k)
}

// KafkaColorURLKey is FLYNN_KAFKA_<COLOR>_URL (and the _X_ fallback).
func KafkaColorURLKey(k string) bool {
	return colorURLKey(kafkaAttachPrefix, k)
}

func isAttachmentColor(name string) bool {
	name = strings.ToUpper(strings.TrimSpace(name))
	for _, c := range attachmentColors {
		if c == name {
			return true
		}
	}
	return false
}

// paletteURL is whether key is a URL that colorURL gives for prefix.
func paletteURL(prefix, key string) bool {
	word, ok := strings.CutPrefix(key, prefix)
	if !ok || !strings.HasSuffix(word, "_URL") {
		return false
	}
	return isAttachmentColor(strings.TrimSuffix(strings.TrimSuffix(word, "_URL"), "_X"))
}

// PostgresInstanceName is postgresql-<word>-<5 digits>, for example
// postgresql-concave-48291. taken reports names already in use.
func PostgresInstanceName(taken func(string) bool) string {
	const head = "postgresql-"
	if len(words) == 0 {
		return head + "app-" + digits(5)
	}
	for i := 0; i < 32; i++ {
		name := head + words[index(len(words))] + "-" + digits(5)
		if taken == nil || !taken(name) {
			return name
		}
	}
	return head + words[index(len(words))] + "-" + digits(8)
}

// RedisInstanceName is redis-<word>-<5 digits>, for example redis-harbor-48291.
// taken reports names already in use.
func RedisInstanceName(taken func(string) bool) string {
	const head = "redis-"
	if len(words) == 0 {
		return head + "app-" + digits(5)
	}
	for i := 0; i < 32; i++ {
		name := head + words[index(len(words))] + "-" + digits(5)
		if taken == nil || !taken(name) {
			return name
		}
	}
	return head + words[index(len(words))] + "-" + digits(8)
}

func splitAppName(resourceApp string) (prefix, word, suffix string, ok bool) {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(resourceApp)), "-")
	if len(parts) < 3 {
		return "", "", "", false
	}
	prefix, word, suffix = parts[0], parts[1], parts[len(parts)-1]
	if prefix == "" || word == "" || len(suffix) < 6 {
		return "", "", "", false
	}
	return prefix, word, suffix, true
}

// AttachmentURLKeys are the *_URL names of release that lead to resource, in
// order, with alias (DATABASE_URL, REDIS_URL) last: the first one is the name
// of the attachment.
func AttachmentURLKeys(release, resource map[string]string, alias string) []string {
	var keys []string
	env := UnsetAttachment(release, resource)
	for k := range env {
		if strings.HasSuffix(k, "_URL") && k != alias {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	if _, ok := env[alias]; ok {
		keys = append(keys, alias)
	}
	return keys
}

// UnsetAttachmentKeeping is UnsetAttachment for an app that keeps other
// resources (remaining, their resource env). A shared attachment key that is
// not the URL of the add-on (FLYNN_MYSQL_TLS_ENABLED, FLYNN_MYSQL_ROLE,
// FLYNN_REDIS_LEADER, FLYNN_POSTGRES_PRIMARY_URL) stays when a remaining
// resource provides the value the app has, and is set to a remaining resource's
// value when one provides the key with another value (a primary's ROLE after its
// follower goes). Otherwise it is unset.
//
// A promote moves the old primary's resource to the promoted instance, which
// has a resource of its own. While a remaining resource names the same
// instance, that instance still serves the app, so nothing else is unset. The
// last of them also takes every *_URL that has the instance as its host: it
// may have the login of the one that went before (NEW-65).
func UnsetAttachmentKeeping(release, resource map[string]string, remaining []map[string]string) map[string]*string {
	return Engines(nil).UnsetAttachmentKeeping(release, resource, remaining)
}

// UnsetAttachmentDetaching is UnsetAttachmentKeeping for an app that gives up
// its access to resource while the resource lives on. Its login goes from the
// env, also when a remaining resource names the same instance; what that one
// provides stays (NEW-65).
func UnsetAttachmentDetaching(release, resource map[string]string, remaining []map[string]string) map[string]*string {
	return Engines(nil).UnsetAttachmentDetaching(release, resource, remaining)
}

func (es Engines) unsetAttachment(release, resource map[string]string, remaining []map[string]string, detach bool) map[string]*string {
	env := es.UnsetAttachment(release, resource)
	shared := slices.ContainsFunc(remaining, func(r map[string]string) bool { return es.SameInstance(r, resource) })
	// ofInstance is whether v leads to the instance that the app gives up.
	ofInstance := func(string) bool { return false }
	if name, _ := es.Identity(resource); name != "" && !shared {
		ofInstance = func(v string) bool { return URLOfInstance(v, name) }
	}
	for k, v := range release {
		if strings.HasSuffix(k, "_URL") && ofInstance(v) {
			env[k] = nil
		}
	}
	for k := range env {
		cur := strings.TrimSpace(release[k])
		if es.sharedKey(k) {
			replacement, kept := "", shared && !detach
			for _, r := range remaining {
				rv := strings.TrimSpace(r[k])
				if rv == "" || strings.HasSuffix(k, "_URL") && ofInstance(rv) {
					continue
				}
				if rv == cur {
					kept, replacement = true, ""
					break
				}
				if replacement == "" {
					replacement = rv
				}
			}
			if replacement != "" {
				env[k] = &replacement
			} else if kept {
				delete(env, k)
			}
			continue
		}
		if !shared {
			continue
		}
		// A color key is of one resource; two can have the same login.
		_, own := resource[k]
		own = own && es.attachmentKey(k)
		if !detach || !hasValue(resource, cur) || slices.ContainsFunc(remaining, func(r map[string]string) bool {
			return strings.TrimSpace(r[k]) == cur || !own && hasValue(r, cur)
		}) {
			delete(env, k)
		}
	}
	// A promote can leave another value than the resource has, for example the
	// ROLE of a follower that is gone. Without a resource of the engine these
	// describe nothing (NEW-145).
	for _, prefix := range attachmentEnvPrefixes {
		if !describes(resource, prefix) || slices.ContainsFunc(remaining, func(r map[string]string) bool { return describes(r, prefix) }) {
			continue
		}
		for k := range release {
			if strings.HasPrefix(k, prefix) && es.sharedKey(k) {
				env[k] = nil
			}
		}
	}
	// The same for an engine of a plugin, by the names it gave the app.
	if e, _ := es.of(resource); e != nil && !slices.ContainsFunc(remaining, func(r map[string]string) bool { other, _ := es.of(r); return other == e }) {
		for _, k := range e.Client {
			if _, ok := release[k]; ok && strings.TrimSpace(resource[k]) != "" {
				env[k] = nil
			}
		}
	}
	return env
}

// describes is whether env has FLYNN_<ENGINE> or FLYNN_<ENGINE>_*.
func describes(env map[string]string, prefix string) bool {
	for k := range env {
		if strings.HasPrefix(k+"_", prefix) {
			return true
		}
	}
	return false
}

func hasValue(env map[string]string, value string) bool {
	for _, v := range env {
		if strings.TrimSpace(v) == value {
			return true
		}
	}
	return false
}

// URLOfInstance is whether a host of the connection URL is the instance:
// leader.<name>.discoverd, or another discoverd name of it.
func URLOfInstance(raw, name string) bool {
	_, rest, ok := strings.Cut(raw, "://")
	if !ok {
		return false
	}
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		rest = rest[:i]
	}
	for _, host := range strings.Split(rest[strings.LastIndex(rest, "@")+1:], ",") {
		host, _, _ = strings.Cut(host, ":")
		if strings.HasSuffix("."+strings.ToLower(host), "."+strings.ToLower(name)+".discoverd") {
			return true
		}
	}
	return false
}

// SameInstance is whether two resources' env name the same instance.
func SameInstance(a, b map[string]string) bool {
	return Engines(nil).SameInstance(a, b)
}
