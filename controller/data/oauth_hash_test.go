package data

import (
	"strings"
	"time"

	"github.com/randy-girard/flynn/pkg/postgres"
	"github.com/randy-girard/flynn/pkg/random"

	. "github.com/flynn/go-check"
)

// oauthSecretTables are the tables that hold an OAuth secret, with the
// column that identifies the row.
var oauthSecretTables = map[string]string{
	"oauth_codes":          "code_hash",
	"oauth_refresh_tokens": "token_hash",
	"oauth_sessions":       "token_hash",
}

// rowsContaining counts the rows of table that hold needle in any column.
func rowsContaining(c *C, db *postgres.DB, table, needle string) int {
	var n int
	c.Assert(db.QueryRow(`SELECT COUNT(*) FROM `+table+` t WHERE t::text LIKE '%' || $1 || '%'`, needle).Scan(&n), IsNil)
	return n
}

// TestOAuthSecretsAreStoredHashed: a refresh token, an authorization code and
// an /oauth/authorize session are bearer secrets, so the database (and every
// cluster backup) must hold only their SHA-256, as it does for personal
// access tokens (CORE-31-F2). The secret itself still finds its row, and the
// stored hash is not accepted in its place.
func (MigrateSuite) TestOAuthSecretsAreStoredHashed(c *C) {
	db := setupTestDB(c, "controllertest_oauth_hash")
	c.Assert(migrations.Migrate(db), IsNil)
	repo := NewTenancyRepo(db)
	userID := random.UUID()
	c.Assert(db.Exec(`INSERT INTO users (id, handle, email, password_hash) VALUES ($1, 'core31f2', 'core31f2@flynn.test', 'x')`, userID), IsNil)
	future := time.Now().Add(time.Hour)

	refresh := "flynn_rt_" + random.Hex(32)
	code := random.Hex(32)
	session := random.Hex(32)

	rt, err := repo.CreateRefreshToken(userID, refresh, "flynn-cli", future)
	c.Assert(err, IsNil)
	c.Assert(rt.Token, Equals, refresh)
	c.Assert(repo.SaveOAuthCode(&OAuthCode{
		Code: code, ClientID: "flynn-cli", RedirectURI: "urn:ietf:wg:oauth:2.0:oob",
		CodeChallenge: "challenge", UserID: userID, ExpiresAt: future, CreatedAt: time.Now(),
		Nonce: "nonce", Scopes: "user",
	}), IsNil)
	c.Assert(repo.CreateOAuthSession(userID, session, future), IsNil)

	stored := map[string]string{}
	for table, col := range oauthSecretTables {
		for _, secret := range []string{refresh, strings.TrimPrefix(refresh, "flynn_rt_"), code, session} {
			c.Assert(rowsContaining(c, db, table, secret), Equals, 0, Commentf("%s holds a secret in clear text", table))
		}
		var n int
		c.Assert(db.QueryRow(`SELECT COUNT(*) FROM `+table).Scan(&n), IsNil)
		c.Assert(n, Equals, 1, Commentf("%s", table))
		var h string
		c.Assert(db.QueryRow(`SELECT `+col+` FROM `+table).Scan(&h), IsNil)
		c.Assert(h, Matches, `[0-9a-f]{64}`, Commentf("%s.%s", table, col))
		stored[table] = h
	}
	c.Assert(stored["oauth_refresh_tokens"], Equals, OAuthSecretHash(refresh))
	c.Assert(stored["oauth_codes"], Equals, OAuthSecretHash(code))
	c.Assert(stored["oauth_sessions"], Equals, OAuthSecretHash(session))

	// someone who read the table cannot present what they read
	_, err = repo.GetRefreshToken(stored["oauth_refresh_tokens"])
	c.Assert(err, Equals, ErrNotFound)
	_, err = repo.GetOAuthCode(stored["oauth_codes"])
	c.Assert(err, Equals, ErrNotFound)
	_, err = repo.ConsumeOAuthCode(stored["oauth_codes"])
	c.Assert(err, Equals, ErrNotFound)
	_, err = repo.GetOAuthSession(stored["oauth_sessions"], time.Now())
	c.Assert(err, Equals, ErrNotFound)

	// the secret finds its row, and callers get the secret back, not the hash
	gotRT, err := repo.GetRefreshToken(refresh)
	c.Assert(err, IsNil)
	c.Assert(gotRT.Token, Equals, refresh)
	c.Assert(gotRT.UserID, Equals, userID)
	c.Assert(gotRT.ClientID, Equals, "flynn-cli")
	gotCode, err := repo.GetOAuthCode(code)
	c.Assert(err, IsNil)
	c.Assert(gotCode.Code, Equals, code)
	c.Assert(gotCode.CodeChallenge, Equals, "challenge")
	c.Assert(gotCode.Nonce, Equals, "nonce")
	gotSess, err := repo.GetOAuthSession(session, time.Now())
	c.Assert(err, IsNil)
	c.Assert(gotSess.Token, Equals, session)
	c.Assert(gotSess.UserID, Equals, userID)

	// deleting by the stored hash removes nothing; by the secret it does
	c.Assert(repo.DeleteRefreshToken(stored["oauth_refresh_tokens"]), IsNil)
	c.Assert(repo.DeleteOAuthCode(stored["oauth_codes"]), IsNil)
	_, err = repo.GetRefreshToken(refresh)
	c.Assert(err, IsNil)
	usedCode, err := repo.ConsumeOAuthCode(code)
	c.Assert(err, IsNil)
	c.Assert(usedCode.Code, Equals, code)
	c.Assert(usedCode.UserID, Equals, userID)
	_, err = repo.ConsumeOAuthCode(code)
	c.Assert(err, Equals, ErrNotFound)
	next := "flynn_rt_" + random.Hex(32)
	c.Assert(repo.RotateRefreshToken(refresh, next, "flynn-dashboard", future), IsNil)
	c.Assert(repo.RotateRefreshToken(refresh, "flynn_rt_"+random.Hex(32), "flynn-cli", future), Equals, ErrNotFound)
	_, err = repo.GetRefreshToken(refresh)
	c.Assert(err, Equals, ErrNotFound)
	nextRT, err := repo.GetRefreshToken(next)
	c.Assert(err, IsNil)
	c.Assert(nextRT.UserID, Equals, userID)
	c.Assert(nextRT.ClientID, Equals, "flynn-dashboard")

	// the two delete helpers work by secret
	_, err = repo.CreateRefreshToken(userID, refresh, "flynn-cli", future)
	c.Assert(err, IsNil)
	c.Assert(repo.DeleteRefreshToken(refresh), IsNil)
	_, err = repo.GetRefreshToken(refresh)
	c.Assert(err, Equals, ErrNotFound)
	c.Assert(repo.SaveOAuthCode(&OAuthCode{Code: code, RedirectURI: "urn:ietf:wg:oauth:2.0:oob", UserID: userID, ExpiresAt: future, CreatedAt: time.Now()}), IsNil)
	c.Assert(repo.DeleteOAuthCode(code), IsNil)
	_, err = repo.GetOAuthCode(code)
	c.Assert(err, Equals, ErrNotFound)
}

// TestMigrateDropsClearTextOAuthSecrets checks migration 104: rows written
// before it hold the secrets themselves, so they are deleted (every user
// signs in once more) and the columns are renamed to say what they now hold.
func (MigrateSuite) TestMigrateDropsClearTextOAuthSecrets(c *C) {
	db := setupTestDB(c, "controllertest_oauth_hash_migrate")
	var before, rest postgres.Migrations
	for _, m := range *migrations {
		if m.ID < 104 {
			before = append(before, m)
		} else {
			rest = append(rest, m)
		}
	}
	c.Assert(len(rest) > 0, Equals, true)
	c.Assert(before.Migrate(db), IsNil)
	userID := random.UUID()
	c.Assert(db.Exec(`INSERT INTO users (id, handle, email, password_hash) VALUES ($1, 'core31f2-mig', 'core31f2-mig@flynn.test', 'x')`, userID), IsNil)
	future := time.Now().Add(time.Hour)
	c.Assert(db.Exec(`INSERT INTO oauth_refresh_tokens (token, user_id, client_id, expires_at) VALUES ('flynn_rt_core31f2clear', $1, 'flynn-cli', $2)`, userID, future), IsNil)
	c.Assert(db.Exec(`INSERT INTO oauth_codes (code, redirect_uri, user_id, expires_at) VALUES ('core31f2clearcode', 'urn:ietf:wg:oauth:2.0:oob', $1, $2)`, userID, future), IsNil)
	c.Assert(db.Exec(`INSERT INTO oauth_sessions (token, user_id, expires_at) VALUES ('core31f2clearsession', $1, $2)`, userID, future), IsNil)
	c.Assert(rest.Migrate(db), IsNil)

	for table, col := range oauthSecretTables {
		var n int
		c.Assert(db.QueryRow(`SELECT COUNT(*) FROM `+table).Scan(&n), IsNil)
		c.Assert(n, Equals, 0, Commentf("%s still has rows written before the migration", table))
		c.Assert(db.QueryRow(`SELECT COUNT(*) FROM information_schema.columns WHERE table_name = $1 AND column_name = $2`, table, col).Scan(&n), IsNil)
		c.Assert(n, Equals, 1, Commentf("%s.%s", table, col))
		c.Assert(db.QueryRow(`SELECT COUNT(*) FROM information_schema.columns WHERE table_name = $1 AND column_name IN ('token', 'code')`, table).Scan(&n), IsNil)
		c.Assert(n, Equals, 0, Commentf("%s keeps a clear-text column", table))
	}
	// the user is untouched
	var n int
	c.Assert(db.QueryRow(`SELECT COUNT(*) FROM users WHERE id = $1`, userID).Scan(&n), IsNil)
	c.Assert(n, Equals, 1)
}

// TestMigrationIDsAreUniqueAndAscending: Migrate skips an ID that is already
// recorded, so two migrations that were given the same number on different
// branches would both merge cleanly and the second would never run.
func (MigrateSuite) TestMigrationIDsAreUniqueAndAscending(c *C) {
	last := 0
	for _, m := range *migrations {
		c.Assert(m.ID > last, Equals, true, Commentf("migration %d follows %d: IDs must be unique and ascending", m.ID, last))
		last = m.ID
	}
}
