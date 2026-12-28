package main

import (
	"bytes"
	"strings"

	. "github.com/flynn/go-check"
)

func (s *S) TestEventRetentionAPI(c *C) {
	var logBuf bytes.Buffer
	srv := s.auditedServer(c, &logBuf)
	defer srv.Close()
	defer clusterKeyDo(c, srv, "PUT", "/cluster/event-retention", `{"days":90}`)

	is := func(want string) {
		code, body := clusterKeyDo(c, srv, "GET", "/cluster/event-retention", "")
		c.Assert(code, Equals, 200, Commentf(body))
		c.Assert(strings.TrimSpace(body), Equals, want)
	}
	is(`{"days":90}`)
	start := s.maxAuditID(c)
	for _, days := range []string{"30", "0"} {
		code, body := clusterKeyDo(c, srv, "PUT", "/cluster/event-retention", `{"days":`+days+`}`)
		c.Assert(code, Equals, 200, Commentf(body))
		is(`{"days":` + days + `}`)
	}
	c.Assert(s.auditRowsAfter(c, start)["events.retention"], HasLen, 2)

	clusterKeyDo(c, srv, "PUT", "/cluster/event-retention", `{"days":30}`)
	for _, body := range []string{`{}`, `{"days":null}`, `{"days":-1}`, `{"days":36501}`, `{"days":"7"}`, `{"mode":"x"}`} {
		code, got := clusterKeyDo(c, srv, "PUT", "/cluster/event-retention", body)
		c.Assert(code, Equals, 400, Commentf("%s: %s", body, got))
		is(`{"days":30}`)
	}
}
