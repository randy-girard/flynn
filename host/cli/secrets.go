package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/docker/go-units"
	"github.com/flynn/go-docopt"
	"github.com/inconshreveable/log15"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/host/secretskey"
	"github.com/randy-girard/flynn/pkg/cluster"
	"github.com/randy-girard/flynn/pkg/term"
)

func init() {
	Register("secrets", func(_ *docopt.Args) error {
		fmt.Print(FormatHelp("secrets"))
		return nil
	}, `
usage: flynn-host secrets

List the commands for the encryption of the stored secrets.
`)
	Register("secrets:enable", runSecretsEnable, `
usage: flynn-host secrets:enable [--key-saved]

Encrypt the secrets in the database of the cluster: the env of the apps,
certificates, provider keys and what is made from them. A new cluster does this
from the start.

The first run makes a key and gives it to every host, and encrypts nothing yet.
Save the key, then run the command again with --key-saved. The apps are not
restarted, and nothing is off while the stored values are rewritten.

An encrypted value cannot be compressed, so the tables with secrets can become
about three times as large. Before it starts the command says how much they hold:
the volume of the platform's Postgres needs the room.

Every host must run this version of Flynn. An older one cannot use the database
after it: see flynn-host help secrets:disable.

Options:
	--key-saved  the key is saved in a safe place away from the cluster

Examples:

    $ flynn-host secrets:enable
    $ flynn-host secrets:export-key --file=/root/flynn-secrets-key
    $ flynn-host secrets:enable --key-saved
`)
	Register("secrets:disable", runSecretsDisable, `
usage: flynn-host secrets:disable

Write the stored secrets in clear text again. This is needed before Flynn is set
back to a version that cannot encrypt them. The key stays on the hosts, because
the backups that you have need it. A new backup is not encrypted.
`)
	Register("secrets:status", runSecretsStatus, `
usage: flynn-host secrets:status [--count] [--json]

Show if the stored secrets are encrypted, with which key, if that key is saved,
and which hosts and controllers have it. It prints the ID of a key and never the
key.

Before the state becomes "on" or "off", the controller has looked at every stored
value. --count looks at each of them again.

Options:
	--count  count the values of each table: all, in clear text, and not yet in the
	         wanted form. The controller reads all of them, which can take minutes
	--json   print the status as JSON
`)
	Register("secrets:rotate", runSecretsRotate, `
usage: flynn-host secrets:rotate [--data] [--key-saved]

Change the secrets key. Every host gets the new key, the controller changes to
it, and the old one is deleted from the hosts. Save the new key after it, and keep
the old one as long as you have a backup from before: it needs the old key.

The stored values are encrypted with a data key, and the secrets key encrypts
that one. --data makes a new data key too and rewrites every value. Use it when
somebody may have had a copy of the database and of the key.

No key is deleted before somebody has saved it. When that is not confirmed yet, the
command names the key and stops. After a restore of an older backup the hosts can
have two keys: that of the backup and their newer one.

When the command is stopped, run it again: it goes on with the same key.

Options:
	--data       also make a new data key and rewrite every stored value
	--key-saved  every key of the hosts is saved in a safe place away from the cluster
`)
	Register("secrets:export-key", runSecretsExportKey, `
usage: flynn-host secrets:export-key [--file=FILE]

Write the secrets key to a new file that only you can read, or to the standard
output when that is not a terminal. Who has the file can read every backup of the
cluster. Without it nobody can.

Options:
	--file=FILE  the new file

Examples:

    $ flynn-host secrets:export-key --file=/root/flynn-secrets-key
    $ (umask 077; ssh root@host1 flynn-host secrets:export-key > flynn-secrets-key)
`)
	Register("secrets:key-saved", runSecretsKeySaved, `
usage: flynn-host secrets:key-saved [--file=FILE]

Confirm that the secrets key is saved in a safe place away from the cluster. Until
then flynn-host production:check, secrets:status and backup warn.

Options:
	--file=FILE  look first if the key in use is in this file
`)
}

// newSecretsAdmin is replaced in tests.
var newSecretsAdmin = func(client *cluster.Client) (*secretskey.Admin, error) {
	c, err := controllerClient()
	if err != nil {
		return nil, err
	}
	quiet := log15.New()
	quiet.SetHandler(log15.DiscardHandler())
	id, _ := getDaemonID(getLocalIPs(), quiet)
	if id == "" {
		return nil, errors.New("the flynn-host daemon of this machine does not answer: run the command on a host of the cluster")
	}
	return &secretskey.Admin{
		Store:  hostSecretsKey(),
		HostID: id,
		Hosts: func() ([]secretskey.Host, error) {
			list, err := client.Hosts()
			hosts := make([]secretskey.Host, len(list))
			for i, h := range list {
				hosts[i] = h
			}
			return hosts, err
		},
		Controller: c,
		Out:        os.Stdout,
		Poll:       time.Second,
		Wait:       2 * time.Minute,
	}, nil
}

func runSecretsEnable(args *docopt.Args, client *cluster.Client) error {
	a, err := newSecretsAdmin(client)
	if err != nil {
		return err
	}
	return enableSecrets(a, args.Bool["--key-saved"])
}

func enableSecrets(a *secretskey.Admin, saved bool) error {
	id, ready, err := a.Prepare(saved)
	if err != nil {
		return err
	}
	if !ready {
		fmt.Fprint(a.Out, secretskey.SaveText(id, "flynn-host secrets:enable --key-saved"))
		return errors.New("nothing is encrypted yet: save the key first")
	}
	if err := a.Enable(id, saved); err != nil {
		return err
	}
	fmt.Fprintf(a.Out, "The stored secrets are encrypted with the key %s.\n", id)
	return nil
}

func runSecretsDisable(_ *docopt.Args, client *cluster.Client) error {
	a, err := newSecretsAdmin(client)
	if err != nil {
		return err
	}
	if err := a.Disable(); err != nil {
		return err
	}
	fmt.Fprintln(a.Out, "The stored secrets are in clear text. Keep the saved key: the backups that you have need it.")
	return nil
}

func runSecretsRotate(args *docopt.Args, client *cluster.Client) error {
	a, err := newSecretsAdmin(client)
	if err != nil {
		return err
	}
	id, err := a.Rotate(args.Bool["--data"], args.Bool["--key-saved"])
	if err != nil {
		return err
	}
	fmt.Fprintf(a.Out, "The secrets key is changed. Keep the file of the old one as long as you have a backup from before.\n\n%s", secretskey.SaveText(id, secretskey.KeySavedCommand))
	return nil
}

func runSecretsStatus(args *docopt.Args, client *cluster.Client) error {
	a, err := newSecretsAdmin(client)
	if err != nil {
		return err
	}
	st, hosts, err := a.Status(args.Bool["--count"])
	if err != nil {
		return err
	}
	if args.Bool["--json"] {
		enc := json.NewEncoder(a.Out)
		enc.SetIndent("", "  ")
		return enc.Encode(struct {
			*ct.SecretsStatus
			Hosts []secretskey.HostInfo `json:"hosts"`
		}{st, hosts})
	}
	return writeSecretsStatus(a.Out, st, hosts)
}

func writeSecretsStatus(out io.Writer, st *ct.SecretsStatus, hosts []secretskey.HostInfo) error {
	w := tabwriter.NewWriter(out, 1, 2, 2, ' ', 0)
	fmt.Fprintf(w, "state:\t%s\n", st.State)
	if st.MasterKeyID != "" {
		saved := "yes"
		if !st.KeySaved {
			saved = "NO: run flynn-host secrets:export-key, then flynn-host secrets:key-saved"
		}
		fmt.Fprintf(w, "secrets key:\t%s\nkey saved:\t%s\n", st.MasterKeyID, saved)
	}
	if st.Checking {
		fmt.Fprint(w, "\t(the controller looks at every value once more)\n")
	}
	fmt.Fprint(w, "\nTABLE\tSIZE\tDONE\tVALUES\tCLEAR\tLEFT\tFAILED\tERROR\n")
	for _, t := range st.Tables {
		counts := "-\t-\t-"
		if t.Count != nil {
			counts = fmt.Sprintf("%d\t%d\t%d", t.Count.Values, t.Count.Clear, t.Count.Remaining)
		}
		fmt.Fprintf(w, "%s\t%s\t%d%%\t%s\t%d\t%s\n", t.Table, units.BytesSize(float64(t.Bytes)), int(100*t.Progress), counts, t.Failed, orDash(t.Error))
	}
	fmt.Fprint(w, "\nCONTROLLER\tKEYS\tERROR\n")
	for _, c := range st.Controllers {
		fmt.Fprintf(w, "%s\t%s\t%s\n", c.Name, orDash(strings.Join(c.MasterKeyIDs, ", ")), orDash(c.Error))
	}
	if st.OldControllers > 0 {
		fmt.Fprintf(w, "%d of an older version\t-\tcannot read an encrypted secret\n", st.OldControllers)
	}
	fmt.Fprint(w, "\nHOST\tKEYS\tERROR\n")
	for _, h := range hosts {
		fmt.Fprintf(w, "%s\t%s\t%s\n", h.ID, orDash(strings.Join(h.KeyIDs, ", ")), orDash(h.Error))
	}
	return w.Flush()
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func runSecretsExportKey(args *docopt.Args) error {
	return exportSecretsKey(hostSecretsKey(), args.String["--file"], os.Stdout, term.IsTerminal(os.Stdout.Fd()))
}

func exportSecretsKey(store *secretskey.Store, file string, out io.Writer, terminal bool) error {
	set, err := store.Load()
	if err != nil {
		return err
	}
	if set == nil {
		return errors.New("this host has no secrets key")
	}
	if file == "" {
		if terminal {
			return errors.New("the key is not shown on a terminal: write it to a file with --file=FILE")
		}
		_, err := out.Write(set.Encode())
		return err
	}
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(set.Encode())
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(file)
		return err
	}
	fmt.Fprintf(out, "%s has the secrets key %s. Move it away from the cluster, and delete it here.\n", file, strings.Join(set.KeyIDs(), ", "))
	return nil
}

func runSecretsKeySaved(args *docopt.Args, client *cluster.Client) error {
	a, err := newSecretsAdmin(client)
	if err != nil {
		return err
	}
	id, err := a.KeySaved(args.String["--file"])
	if err != nil {
		return err
	}
	fmt.Fprintf(a.Out, "The secrets key %s is confirmed as saved.\n", id)
	return nil
}
