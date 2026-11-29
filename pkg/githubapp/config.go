package githubapp

import (
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
)

// KeepBlankSecrets fills the secrets a PUT /github/app request left blank
// from the stored config, so a settings form can resend the config without
// them. With in.ClearCredentials set, a blank secret is removed instead
// (NEW-57). ClearCredentials is a request flag and is reset here.
func KeepBlankSecrets(in, stored *ct.GitHubAppConfig) {
	clear := in.ClearCredentials
	in.ClearCredentials = false
	if clear || stored == nil {
		return
	}
	if strings.TrimSpace(in.PrivateKey) == "" {
		in.PrivateKey = stored.PrivateKey
	}
	if strings.TrimSpace(in.WebhookSecret) == "" {
		in.WebhookSecret = stored.WebhookSecret
	}
	if strings.TrimSpace(in.ClientSecret) == "" {
		in.ClientSecret = stored.ClientSecret
	}
}
