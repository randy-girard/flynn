package githubapp

import (
	"encoding/base64"
	"encoding/json"
	"errors"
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
	return c.installationToken(installationID, string(body))
}

// StripCredentials removes the user and password from an http(s) clone URL and
// the password from any other URL. A plain ssh user (git@host:path, or
// ssh://git@host/path) stays, because the address does not work without it.
func StripCredentials(raw string) string {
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

// GitAuthEnv is the environment that makes git send token to repoURL and to no
// other URL. The token is then not in the clone URL, so it does not end up in
// job args, in .git/config, in release meta or in git's messages. Git reads
// these variables itself (2.31 and later).
func GitAuthEnv(repoURL, token string) map[string]string {
	if token == "" {
		return nil
	}
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	return map[string]string{
		"GIT_CONFIG_COUNT":   "1",
		"GIT_CONFIG_KEY_0":   "http." + repoURL + ".extraHeader",
		"GIT_CONFIG_VALUE_0": "Authorization: Basic " + basic,
	}
}
