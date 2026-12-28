package types

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func rawConfig(s string) *json.RawMessage {
	raw := json.RawMessage(s)
	return &raw
}

// CORE-90: what a user of an app can ask for in a log sink.
func TestParseAppSyslogConfig(t *testing.T) {
	for in, want := range map[string]SyslogSinkConfig{
		`{"url":"syslog://logs.example.com"}`: {
			URL: "syslog://logs.example.com:514", Format: SyslogFormatRFC6587},
		`{"url":"syslog+tls://Logs.Example.com.:6514/","template":"key-1 app","use_ids":true,"insecure":true,"format":"newline"}`: {
			URL: "syslog+tls://logs.example.com:6514", Prefix: "key-1 app", UseIDs: true, Insecure: true, Format: SyslogFormatNewline},
		`{"url":"syslog://8.8.8.8:514","format":"prefixed_newline"}`: {
			URL: "syslog://8.8.8.8:514", Format: SyslogFormatPrefixedNewline},
		// The IPv4 address in another form. Without the brackets nobody can read the URL again.
		`{"url":"syslog://[::ffff:8.8.8.8]:514"}`: {
			URL: "syslog://8.8.8.8:514", Format: SyslogFormatRFC6587},
		`{"url":"syslog://[::FFFF:808:808]"}`: {
			URL: "syslog://8.8.8.8:514", Format: SyslogFormatRFC6587},
	} {
		got, err := ParseAppSyslogConfig(rawConfig(in))
		if err != nil || !reflect.DeepEqual(*got, want) {
			t.Errorf("%s: got %+v, %v, want %+v", in, got, err, want)
			continue
		}
		// A host reads what the controller stored.
		stored, _ := json.Marshal(got)
		if again, err := ParseAppSyslogConfig(rawConfig(string(stored))); err != nil || !reflect.DeepEqual(again, got) {
			t.Errorf("%s: the stored config is %+v, %v", in, again, err)
		}
	}

	const good = `"url":"syslog://logs.example.com"`
	for in, want := range map[string]string{
		`[]`:                                 "config is not",
		`{}`:                                 "scheme",
		`{"url":"::"}`:                       "not a URL",
		`{"url":"https://logs.example.com"}`: "scheme",
		`{"url":"syslog:logs.example.com"}`:  "host and a port only",
		`{"url":"syslog://user:hunter2@logs.example.com"}`:             "host and a port only",
		`{"url":"syslog://logs.example.com/hunter2"}`:                  "host and a port only",
		`{"url":"syslog://logs.example.com?key=hunter2"}`:              "host and a port only",
		`{"url":"syslog://logs.example.com?"}`:                         "host and a port only",
		`{"url":"syslog://logs.example.com#hunter2"}`:                  "host and a port only",
		`{"url":"syslog://user:hunter2@logs.example.com:port"}`:        "not a URL",
		`{"url":"syslog://"}`:                                          "no host",
		`{"url":"syslog://:514"}`:                                      "no host",
		`{"url":"syslog://logs.example.com:0"}`:                        "bad port",
		`{"url":"syslog://logs.example.com:65536"}`:                    "bad port",
		`{"url":"syslog://127.0.0.1"}`:                                 "not public",
		`{"url":"syslog://169.254.169.254:80"}`:                        "not public",
		`{"url":"syslog://100.64.1.2:5432"}`:                           "not public",
		`{"url":"syslog://[::1]:514"}`:                                 "not public",
		`{"url":"syslog://[::ffff:10.0.0.1]:514"}`:                     "not public",
		`{"url":"syslog://[2606:4700::1111]:514"}`:                     "IPv6",
		`{"url":"syslog://localhost:1113"}`:                            "not a fully qualified name",
		`{"url":"syslog://controller.discoverd:80"}`:                   "internal",
		`{"url":"syslog://` + strings.Repeat("a.", 300) + `b"}`:        "longer",
		`{` + good + `,"template":"{{ .Config.Env }}"}`:                "plain text",
		`{` + good + `,"template":"a\nb"}`:                             "control character",
		`{` + good + `,"template":"` + strings.Repeat("p", 257) + `"}`: "longer",
		`{` + good + `,"format":"json"}`:                               "must be",
		`{` + good + `,"scope":"all"}`:                                 "lines of its app only",
		`{` + good + `,"structured_data":true}`:                        "is not for",
		`{` + good + `,"addr":"10.0.0.1"}`:                             "unknown field",
	} {
		_, err := ParseAppSyslogConfig(rawConfig(in))
		if _, ok := err.(ValidationError); !ok || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want an error with %q", in, err, want)
		} else if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: the error has the secret: %v", in, err)
		}
	}
	if _, err := ParseAppSyslogConfig(nil); err == nil {
		t.Error("no config is good")
	}
}

func TestSinkWithoutSecrets(t *testing.T) {
	for in, want := range map[string]string{
		`{"url":"syslog+tls://logs.example.com:6514","template":"hunter2","format":"rfc6587"}`: `{"url":"syslog+tls://logs.example.com:6514","template":"[redacted]","format":"rfc6587"}`,
		`{"url":"syslog://u:hunter2@10.0.0.5:514/hunter2?k=hunter2#hunter2","scope":"all"}`:    `{"url":"syslog://10.0.0.5:514","scope":"all"}`,
		`{"url":"hunter2"}`: `{"url":"[redacted]"}`,
		`"hunter2"`:         ``,
		``:                  ``,
	} {
		s := &Sink{ID: "s1", Kind: SinkKindSyslog, AppID: "a1"}
		if in != "" {
			s.Config = rawConfig(in)
		}
		out := s.WithoutSecrets()
		got := ""
		if out.Config != nil {
			got = string(*out.Config)
		}
		if got != want || out.ID != "s1" || out.AppID != "a1" {
			t.Errorf("%s: got %s, want %s", in, got, want)
		}
		if in != "" && string(*s.Config) != in {
			t.Errorf("%s: the sink itself was changed to %s", in, *s.Config)
		}
	}
}

func TestSinkConfigText(t *testing.T) {
	const config = `{"url":"syslog://logs.example.com:514","template":"hunter2"}`
	for kind, want := range map[SinkKind]string{
		SinkKindSyslog:    config,
		SinkKindAppSyslog: `{"url":"syslog://logs.example.com:514","template":"[redacted]"}`,
	} {
		if got := (&Sink{Kind: kind, Config: rawConfig(config)}).ConfigText(); got != want {
			t.Errorf("%s: %s, want %s", kind, got, want)
		}
		if got := (&Sink{Kind: kind}).ConfigText(); got != "" {
			t.Errorf("%s without a config: %s", kind, got)
		}
	}
}
