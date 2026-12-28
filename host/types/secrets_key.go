package host

// SecretsKeyInfo names the master keys of the stored secrets that a host has (CORE-69). It
// has no key.
type SecretsKeyInfo struct {
	// Cluster and Generation are those of secretskey.Set, "" and 0 without a key.
	Cluster    string `json:"cluster,omitempty"`
	Generation int64  `json:"generation"`
	// KeyIDs has the key in use first.
	KeyIDs []string `json:"key_ids"`
	// Error is why the host cannot read its key file.
	Error string `json:"error,omitempty"`
}

// SecretsKeyFile is the key file for a host, with the keys. It goes only to a host.
type SecretsKeyFile struct {
	File string `json:"file"`
	// Replace names the keys that the host has now, of another cluster. With it the host takes
	// File in their place, and keeps a copy of them.
	Replace []string `json:"replace,omitempty"`
}
