package githubapp

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// RepoToken mints an installation token that can only read the contents of one
// repository. Use it for anything that leaves this process, such as a build
// job: a plain InstallationToken covers every repository of the installation.
func (c *Client) RepoToken(installationID int64, repo string) (*Token, error) {
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return nil, errors.New("GitHub repository is required")
	}
	body, err := json.Marshal(map[string]interface{}{
		"repositories": []string{repo},
		"permissions":  map[string]string{"contents": "read"},
	})
	if err != nil {
		return nil, err
	}
	tok, err := c.installationToken(installationID, string(body))
	var status *tokenError
	if errors.As(err, &status) && status.code == http.StatusUnprocessableEntity {
		return nil, fmt.Errorf("GitHub gives the App no token for repository %q: the installation does not have it, or the App lacks the Contents permission; if it was renamed or moved, connect the app to it again (%w)", repo, err)
	}
	return tok, err
}

// StripCredentials removes the user and password from an http(s) clone URL and
// the password from any other URL. A plain ssh user (git@host:path, or
// ssh://git@host/path) stays, because the address does not work without it.
func StripCredentials(raw string) string {
	raw = strings.TrimSpace(raw)
	scheme, rest, ok := strings.Cut(raw, "://")
	if !ok {
		return raw
	}
	authority, path := rest, ""
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		authority, path = rest[:i], rest[i:]
	}
	at := strings.LastIndex(authority, "@")
	if at < 0 {
		return raw
	}
	user, host := authority[:at], authority[at+1:]
	switch strings.ToLower(scheme) {
	case "http", "https":
		user = ""
	default:
		user, _, _ = strings.Cut(user, ":")
	}
	if user != "" {
		host = user + "@" + host
	}
	return scheme + "://" + host + path
}

// TokenEnv has the token of GitAuthEnv. The controller hides variables with
// TOKEN in their name in its logs.
const TokenEnv = "FLYNN_GIT_CLONE_TOKEN"

// GitAuthEnv is the environment that makes git log in to repoURL, and to no
// other URL, with token. The token is then not in the clone URL, so it does not
// end up in job args, in .git/config, in release meta or in git's messages. Git
// reads the GIT_CONFIG_* variables itself (2.31 and later).
//
// It is a credential helper and not an http.<url>.extraHeader, because git
// keeps sending an extra header after a redirect to another host.
func GitAuthEnv(repoURL, token string) map[string]string {
	if token == "" {
		return nil
	}
	return map[string]string{
		TokenEnv:             token,
		"GIT_CONFIG_COUNT":   "1",
		"GIT_CONFIG_KEY_0":   "credential." + repoURL + ".helper",
		"GIT_CONFIG_VALUE_0": `!f() { test "$1" != get || printf 'username=x-access-token\npassword=%s\n' "$` + TokenEnv + `"; }; f`,
	}
}
