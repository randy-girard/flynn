package cli

import (
	"os"

	"github.com/cheggaaa/pb"
	"github.com/flynn/go-docopt"
	"github.com/randy-girard/flynn/pkg/backup"
	"github.com/randy-girard/flynn/pkg/cluster"
	"github.com/randy-girard/flynn/pkg/term"
)

func init() {
	Register("backup", runBackup, `
usage: flynn-host backup [--file <file>]
       flynn-host backup --check --file <file> [--secrets-key-file=<key-file>]

Take a backup of the cluster.

The backup may be restored while creating a new cluster with
'flynn-host bootstrap --from-backup'.

When the stored secrets are encrypted, the whole file is too. It can be restored
only with the secrets key of the cluster: see flynn-host help secrets:export-key.

With --check it reads a backup that exists, prints the files in it, and says if
it can be restored with the saved key. It changes nothing. Run it before you need
the backup.

Options:
	--file=<backup-file>           file to write backup to (defaults to stdout)
	--check                        read the file, and do not write it
	--secrets-key-file=<key-file>  the saved secrets key. Without it the key of
	                               this host is used
`)
}

func runBackup(args *docopt.Args, _ *cluster.Client) error {
	if args.Bool["--check"] {
		return checkBackup(args.String["--file"], args.String["--secrets-key-file"], hostSecretsKey(), os.Stdout)
	}
	client, err := controllerClient()
	if err != nil {
		return err
	}

	var bar *pb.ProgressBar
	var progress backup.ProgressBar
	if term.IsTerminal(os.Stderr.Fd()) {
		bar = pb.New(0)
		bar.SetUnits(pb.U_BYTES)
		bar.ShowBar = false
		bar.ShowSpeed = true
		bar.Output = os.Stderr
		bar.Start()
		progress = bar
	}

	if err := backup.WriteFile(client, args.String["--file"], os.Stderr, progress); err != nil {
		return err
	}
	if bar != nil {
		bar.Finish()
	}
	return nil
}
