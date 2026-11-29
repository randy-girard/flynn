package githubapp

import (
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
)

func TestKeepBlankSecrets(t *testing.T) {
	stored := &ct.GitHubAppConfig{PrivateKey: "pem", WebhookSecret: "hook", ClientSecret: "client"}

	in := &ct.GitHubAppConfig{AppID: 1, WebhookSecret: "new"}
	KeepBlankSecrets(in, stored)
	if in.PrivateKey != "pem" || in.WebhookSecret != "new" || in.ClientSecret != "client" {
		t.Fatalf("blank fields must keep the stored secrets: %+v", in)
	}

	in = &ct.GitHubAppConfig{ClearCredentials: true, ClientSecret: "fresh"}
	KeepBlankSecrets(in, stored)
	if in.PrivateKey != "" || in.WebhookSecret != "" || in.ClientSecret != "fresh" || in.ClearCredentials {
		t.Fatalf("clear_credentials must drop blank secrets and is not stored: %+v", in)
	}
}
