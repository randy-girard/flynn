package types

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/randy-girard/flynn/pkg/publicaddr"
)

const (
	maxAppSinkURL    = 512
	maxAppSinkPrefix = 256
	// hiddenSinkValue takes the place of a value of a sink that is not shown.
	hiddenSinkValue = "[redacted]"
)

// ParseAppSyslogConfig reads and checks the config of a SinkKindAppSyslog. The controller does
// it for the one who makes the sink, and each host again. Whether the name of the target points
// to a public address is checked by the host at each connection.
func ParseAppSyslogConfig(raw *json.RawMessage) (*SyslogSinkConfig, error) {
	invalid := func(field, format string, args ...interface{}) (*SyslogSinkConfig, error) {
		return nil, ValidationError{Field: "config." + field, Message: fmt.Sprintf(format, args...)}
	}
	if raw == nil {
		return nil, ValidationError{Field: "config", Message: "is missing"}
	}
	cfg := &SyslogSinkConfig{}
	dec := json.NewDecoder(bytes.NewReader(*raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(cfg); err != nil {
		return nil, ValidationError{Field: "config", Message: "is not the config of a syslog sink: " + err.Error()}
	}

	if len(cfg.URL) > maxAppSinkURL {
		return invalid("url", "is longer than %d characters", maxAppSinkURL)
	}
	// The error of url.Parse has the URL in it, and there can be a password in that.
	u, err := url.Parse(cfg.URL)
	if err != nil {
		return invalid("url", "is not a URL")
	}
	if u.Scheme != "syslog" && u.Scheme != "syslog+tls" {
		return invalid("url", "needs the scheme syslog or syslog+tls")
	}
	if u.User != nil || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return invalid("url", "can have a host and a port only: syslog has no login and no path")
	}
	host, ip, err := publicaddr.Host(u.Hostname())
	if err != nil {
		return invalid("url", "is no target for a log sink of an app: %s", err)
	}
	if ip.Is6() {
		return invalid("url", "has an IPv6 address: a log sink of an app connects with IPv4")
	}
	if ip.IsValid() {
		host = ip.String() // not ::ffff:192.0.2.1, which would need brackets
	}
	port := u.Port()
	if port == "" {
		port = "514"
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return invalid("url", "has a bad port")
	}
	cfg.URL = u.Scheme + "://" + host + ":" + port

	if len(cfg.Prefix) > maxAppSinkPrefix {
		return invalid("template", "(the prefix) is longer than %d bytes", maxAppSinkPrefix)
	}
	if strings.Contains(cfg.Prefix, "{{") {
		return invalid("template", "(the prefix) is plain text in a log sink of an app: only a cluster admin can use a template")
	}
	if strings.ContainsFunc(cfg.Prefix, unicode.IsControl) {
		return invalid("template", "(the prefix) has a control character")
	}
	switch cfg.Format {
	case "":
		cfg.Format = SyslogFormatRFC6587
	case SyslogFormatRFC6587, SyslogFormatNewline, SyslogFormatPrefixedNewline:
	default:
		return invalid("format", "must be rfc6587, newline or prefixed_newline")
	}
	if cfg.Scope != "" {
		return invalid("scope", "is not for a log sink of an app: it gets the lines of its app only")
	}
	if cfg.StructuredData {
		return invalid("structured_data", "is not for a log sink of an app")
	}
	return cfg, nil
}

// WithoutSecrets is a copy of the sink as the users of its app see it. The prefix is often the
// key of the log service, and a cluster admin can have written a login into the URL.
func (s *Sink) WithoutSecrets() *Sink {
	out := *s
	if s.Config == nil {
		return &out
	}
	out.Config = nil
	var cfg SyslogSinkConfig
	if err := json.Unmarshal(*s.Config, &cfg); err != nil {
		return &out
	}
	if u, err := url.Parse(cfg.URL); err == nil && u.Host != "" {
		cfg.URL = u.Scheme + "://" + u.Host
	} else if cfg.URL != "" {
		cfg.URL = hiddenSinkValue
	}
	if cfg.Prefix != "" {
		cfg.Prefix = hiddenSinkValue
	}
	if data, err := json.Marshal(cfg); err == nil {
		raw := json.RawMessage(data)
		out.Config = &raw
	}
	return &out
}

// ConfigText is the config as the operator's commands print it. The secret of a sink that a user
// made is that user's.
func (s *Sink) ConfigText() string {
	if s.Kind == SinkKindAppSyslog {
		s = s.WithoutSecrets()
	}
	if s.Config == nil {
		return ""
	}
	return string(*s.Config)
}
