package pluginui

import (
	"html"
	"net/http"
	"net/url"
	"strings"
)

// fromPage is in the address of a form with a file. Its type multipart/form-data does not
// tell it from an upload by the scripts of the dashboard, which want JSON.
const fromPage = "from_page"

// FromPage reports whether a form of a plugin page sent r. Answer it with the page and what
// was done, and others with JSON. It is not for /replication, /api/topics/delete and
// /api/groups/delete: the dashboard's own pages send those as a form too.
func FromPage(r *http.Request) bool {
	kind, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
	return strings.EqualFold(strings.TrimSpace(kind), "application/x-www-form-urlencoded") || r.URL.Query().Has(fromPage)
}

// Notice says what a form did, above the page that answers it. It is "" without a text and
// without an error.
func Notice(done string, err error) string {
	switch {
	case err != nil:
		return `<div class="banner banner-error" role="alert">` + html.EscapeString(err.Error()) + `</div>`
	case done != "":
		return `<div class="banner banner-ok" role="status">` + html.EscapeString(done) + `</div>`
	}
	return ""
}

// DumpForms are the forms of an engine whose dump is a file: one downloads it from
// api/dump, the other sends one to api/restore after the question. ReadDumpUpload reads
// it there, and FromPage is true. instance is the parameter "instance" of both, "" when
// the app has one only. file is the name of the file field, such as "Restore RDB".
func DumpForms(instance, file, question string) string {
	q, dump := url.Values{fromPage: {"1"}}, "api/dump"
	if instance != "" {
		q.Set("instance", instance)
		dump += "?" + url.Values{"instance": {instance}}.Encode()
	}
	return `<form method="post" action="` + html.EscapeString(dump) + `">` + Button{Label: "Download dump"}.HTML() + `</form>
<form class="form-stack" method="post" enctype="multipart/form-data" action="` + html.EscapeString("api/restore?"+q.Encode()) + `" ` + Confirm(question) + `>
<label>` + html.EscapeString(file) + ` <input type="file" name="dump" required></label>
<div class="row">` + Button{Label: "Restore dump"}.HTML() + `</div>
</form>`
}
