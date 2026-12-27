package tenantbackup

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/randy-girard/flynn/pkg/pluginkit/pluginapi"
)

// View is the answer of a plugin to GET .../:id/backups.
type View struct {
	Destination Destination `json:"destination"`
	Miss        bool        `json:"miss"`
	Status      Status      `json:"status"`
	Backups     []Dump      `json:"backups"`
}

// ReadView reads the backups of a resource, the newest first, and the last
// attempt.
func ReadView(status StatusStore, resourceID string, dest Destination, now time.Time) (View, error) {
	st, err := status.Get(resourceID)
	if errors.Is(err, ErrStatusMissing) {
		st = Status{ResourceID: resourceID}
	} else if err != nil {
		return View{}, err
	}
	dumps, err := status.ListDumps(resourceID)
	if err != nil {
		return View{}, err
	}
	if dumps == nil {
		dumps = []Dump{}
	}
	return View{Destination: dest, Miss: Miss(st.LastSuccessAt, now.UTC()), Status: st, Backups: dumps}, nil
}

// Newest is the timestamp of the newest backup of a resource.
func Newest(status StatusStore, resourceID string) (string, error) {
	dumps, err := status.ListDumps(resourceID)
	if err != nil {
		return "", err
	}
	if len(dumps) == 0 {
		return "", ErrNotListed
	}
	return dumps[0].Timestamp, nil
}

// Task is the client of the backup commands of a plugin (<plugin>:dump,
// :backups, :restore): it calls the plugin's API and prints the answer.
type Task struct {
	Base      string // API and collection, such as http://.../clusters
	Resource  string
	Databases bool // List prints the databases of each backup too
	Out, Err  io.Writer
	Client    *http.Client // nil for the default one
}

// Run is the plugin's task dump|backups|restore <resource> [...]: args is its
// argv from that verb on. restore turns what follows the resource into the
// request; nil takes a timestamp only (RestoreTimestamp).
func (t Task) Run(args []string, restore func(args []string) (map[string]any, error)) error {
	const usage = "usage: task dump|backups|restore <resource> [<timestamp>]"
	if len(args) < 2 || strings.TrimSpace(args[1]) == "" {
		return errors.New(usage)
	}
	for _, a := range args {
		switch name, _, _ := strings.Cut(a, "="); name {
		case "-f", "--file", "-q", "--quiet":
			return fmt.Errorf("%s is not an option of a tenant backup: dumps are stored in the blobstore", a)
		}
	}
	t.Resource = strings.TrimSpace(args[1])
	switch {
	case args[0] == "dump" && len(args) == 2:
		return t.Create()
	case args[0] == "backups" && len(args) == 2:
		return t.List()
	case args[0] == "restore" && restore != nil:
		body, err := restore(args[2:])
		if err != nil {
			return err
		}
		return t.Restore(body)
	case args[0] == "restore":
		timestamp, err := RestoreTimestamp(t.Resource, args[2:])
		if err != nil {
			return err
		}
		body := map[string]any{}
		if timestamp != "" {
			body["timestamp"] = timestamp
		}
		return t.Restore(body)
	}
	return errors.New(usage)
}

// Create takes a backup and prints its timestamp. What the plugin says of it goes to
// Err, so that Out has the timestamp only.
func (t Task) Create() error {
	var got struct {
		Timestamp string   `json:"timestamp"`
		Skipped   []string `json:"skipped"`
		Notes     []string `json:"notes"`
	}
	if err := t.call(http.MethodPost, "/backups", struct{}{}, &got); err != nil {
		return fmt.Errorf("backup: %w", err)
	}
	fmt.Fprintln(t.Out, got.Timestamp)
	if len(got.Skipped) > 0 {
		fmt.Fprintf(t.Err, "not backed up, because of the name (use letters, digits and underscores, and no digit first): %s\n", strings.Join(got.Skipped, ", "))
	}
	for _, note := range got.Notes {
		fmt.Fprintln(t.Err, note)
	}
	return nil
}

// Notes are those of the backups, the newest first. Backups of one resource mostly have the
// same ones, so each is there once, with the newest backup that has it.
func (v View) Notes() []string {
	var notes []string
	newest, older := map[string]string{}, map[string]int{}
	for _, d := range v.Backups {
		for _, note := range d.Notes {
			if _, ok := newest[note]; ok {
				older[note]++
				continue
			}
			newest[note] = d.Timestamp
			notes = append(notes, note)
		}
	}
	for i, note := range notes {
		notes[i] = newest[note] + ": " + note
		switch n := older[note]; {
		case n == 1:
			notes[i] += " (1 older backup too)"
		case n > 1:
			notes[i] += fmt.Sprintf(" (%d older backups too)", n)
		}
	}
	return notes
}

// List prints the timestamps of the backups, the newest first. What they do not have and
// why the last attempt failed goes to Err, so that Out has the backups only.
func (t Task) List() error {
	var view View
	if err := t.call(http.MethodGet, "/backups", nil, &view); err != nil {
		return fmt.Errorf("backups: %w", err)
	}
	if len(view.Backups) == 0 {
		fmt.Fprintln(t.Out, "no backups")
	}
	for _, d := range view.Backups {
		if t.Databases {
			fmt.Fprintf(t.Out, "%s\t%s\n", d.Timestamp, strings.Join(d.Databases, " "))
		} else {
			fmt.Fprintln(t.Out, d.Timestamp)
		}
	}
	for _, note := range view.Notes() {
		fmt.Fprintln(t.Err, note)
	}
	if view.Status.AttemptState == "failed" {
		fmt.Fprintf(t.Err, "last attempt failed at %s: %s\n", view.Status.AttemptFinishedAt.UTC().Format(time.RFC3339), view.Status.AttemptError)
	}
	return nil
}

// Restore loads the backup that body names with "timestamp", or the newest one.
func (t Task) Restore(body map[string]any) error {
	if body == nil {
		body = map[string]any{}
	}
	var got struct {
		Notes []string `json:"notes"`
	}
	if err := t.call(http.MethodPost, "/backups/restore", body, &got); err != nil {
		return fmt.Errorf("restore: %w", err)
	}
	from := "the newest backup"
	if ts, _ := body["timestamp"].(string); ts != "" {
		from = ts
	}
	fmt.Fprintf(t.Out, "restored %s from %s\n", t.Resource, from)
	for _, note := range got.Notes {
		fmt.Fprintln(t.Out, note)
	}
	return nil
}

func (t Task) call(method, path string, in, out any) error {
	var body io.Reader
	contentType := ""
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body, contentType = strings.NewReader(string(raw)), "application/json"
	}
	resp, err := pluginapi.Do(t.Client, method, strings.TrimRight(t.Base, "/")+"/"+t.Resource+path, contentType, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		var e struct{ Error, Message string }
		_ = json.Unmarshal(raw, &e)
		for _, msg := range []string{e.Error, e.Message, strings.TrimSpace(string(raw))} {
			if msg != "" {
				return errors.New(msg)
			}
		}
		return errors.New(resp.Status)
	}
	return json.Unmarshal(raw, out)
}
