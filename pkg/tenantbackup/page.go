package tenantbackup

import (
	"errors"
	"fmt"
	"html"
	"net/http"
	"strings"

	"github.com/randy-girard/flynn/pkg/pluginui"
)

// Page is the page "Backup" of a plugin whose backups are in the object storage. Its forms
// send to api/backups and api/backups/restore, where pluginui.FromPage is true and this page
// is the answer. It has no script, because the dashboard drops those.
type Page struct {
	View View
	// Note is HTML: what a backup has, and what a restore changes.
	Note string
	// Fields is HTML: more fields of the restore, next to "timestamp".
	Fields string
	// Question is asked before a restore.
	Question string
	// Done is what a form of the page did, and Err why it did not.
	Done string
	Err  error
}

// BackedUp says how the form of a backup went.
func (p *Page) BackedUp(res Result, err error) {
	if p.Err = err; err != nil {
		return
	}
	p.Done = "The backup " + res.Timestamp + " is complete."
	if len(res.Skipped) > 0 {
		p.Done += " Left out: " + strings.Join(res.Skipped, ", ") + "."
	}
}

// Restore restores the backup that the form in r names, and says how it went.
func (p *Page) Restore(r *http.Request, restore func(timestamp string) error) {
	stamp := strings.TrimSpace(r.PostFormValue("timestamp"))
	if stamp == "" {
		p.Err = errors.New("choose a backup to restore")
		return
	}
	if p.Err = restore(stamp); p.Err == nil {
		p.Done = "The backup " + stamp + " is restored."
	}
}

func (p Page) HTML() string {
	var b strings.Builder
	b.WriteString(pluginui.Notice(p.Done, p.Err))
	if p.View.Destination.Allowed && p.View.Miss {
		b.WriteString(`<div class="alert-bar" role="status"><span class="alert-bar-label">No current backup</span><span class="alert-bar-detail">The last success is missing or older than 25 hours.</span></div>`)
	}
	now := ""
	if p.View.Destination.Allowed {
		now = pluginui.Button{Label: "Back up now", Form: "backup-form"}.HTML()
	}
	b.WriteString(`<div class="card">` + pluginui.Toolbar(`<h2>Backups</h2>`, now) + `<form id="backup-form" method="post" action="api/backups"></form>
<p class="muted">` + p.Note + `</p>
`)
	if text := p.View.Destination.text(); text != "" {
		b.WriteString(`<p class="muted">` + html.EscapeString(text) + `</p>`)
	}
	switch {
	case !p.View.Destination.Allowed:
		b.WriteString(`</div>`)
		return b.String()
	case len(p.View.Backups) == 0:
		b.WriteString(`<p>No backups yet.</p></div>`)
		return b.String()
	}
	if notes := p.View.Notes(); len(notes) > 0 {
		b.WriteString(`<ul class="muted">`)
		for _, note := range notes {
			b.WriteString(`<li>` + html.EscapeString(note) + `</li>`)
		}
		b.WriteString(`</ul>`)
	}
	b.WriteString(`<form id="restore-form" class="form-stack" method="post" action="api/backups/restore" ` + pluginui.Confirm(p.Question) + `>
<label for="timestamp">Backup</label>
<select id="timestamp" name="timestamp">`)
	for _, d := range p.View.Backups {
		text := d.Timestamp
		if len(d.Databases) > 0 {
			text += " · " + strings.Join(d.Databases, ", ")
		}
		fmt.Fprintf(&b, `<option value="%s">%s</option>`, html.EscapeString(d.Timestamp), html.EscapeString(text))
	}
	b.WriteString(`</select>
` + p.Fields + `<div class="row">` + pluginui.Button{Label: "Restore selected"}.HTML() + `</div>
</form></div>`)
	return b.String()
}

// text is "" when the plugin could not tell.
func (d Destination) text() string {
	if d.Backend == "" {
		return ""
	}
	if !d.Allowed {
		msg := ErrBackend.Error()
		return strings.ToUpper(msg[:1]) + msg[1:] + "."
	}
	var where []string
	for _, part := range []string{d.Backend, d.Bucket, d.Container, d.Region, d.Endpoint} {
		if part != "" {
			where = append(where, part)
		}
	}
	return "Stored in " + strings.Join(where, " · ")
}
