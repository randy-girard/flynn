package cli

import (
	"errors"
	"fmt"
	"io"

	"github.com/randy-girard/flynn/host/secretskey"
	"github.com/randy-girard/flynn/pkg/backup"
	"github.com/randy-girard/flynn/pkg/secretbox"
)

// hostSecretsKey is the key file of this host.
func hostSecretsKey() *secretskey.Store {
	return secretskey.NewStore(secretskey.DefaultPath, secretskey.MemoryDir)
}

// openBackup opens a backup for a restore, and finds the key that every host gets. It reads the
// whole backup and changes nothing. keyFile is the saved key, "" for that of this host.
func openBackup(file, keyFile string, local *secretskey.Store, out io.Writer) (*backup.Archive, *secretskey.Set, error) {
	own, err := local.Load()
	if err != nil {
		return nil, nil, err
	}
	var given *secretskey.Set
	if keyFile != "" {
		if given, err = secretskey.ReadFile(keyFile); err != nil {
			return nil, nil, fmt.Errorf("error reading the secrets key: %w", err)
		}
	}
	var keys secretbox.Keys
	for _, set := range []*secretskey.Set{given, own} {
		if set != nil {
			keys = append(keys, set.Keys...)
		}
	}
	fmt.Fprintln(out, "Checking the backup. Nothing is changed until all of it is read.")
	archive, err := backup.OpenArchive(file, keys)
	var missing *secretbox.MissingKeyError
	if errors.As(err, &missing) {
		// It says which key is needed, and where it can come from.
		if _, kerr := secretskey.ForBackup(missing.ID, given, own); kerr != nil {
			err = kerr
		}
	}
	if err != nil {
		return nil, nil, err
	}
	err = archive.Check()
	var set *secretskey.Set
	if err == nil {
		set, err = secretskey.ForBackup(archive.MasterKeyID, given, own)
	}
	if err != nil {
		archive.Close()
		return nil, nil, err
	}
	return archive, set, nil
}

// checkBackup is what openBackup does before a restore, without the restore.
func checkBackup(file, keyFile string, local *secretskey.Store, out io.Writer) error {
	archive, _, err := openBackup(file, keyFile, local, out)
	if err != nil {
		return err
	}
	defer archive.Close()
	for _, name := range archive.Files {
		fmt.Fprintln(out, name)
	}
	if archive.MasterKeyID == "" {
		fmt.Fprintln(out, "The backup is good. It needs no secrets key.")
	} else {
		fmt.Fprintf(out, "The backup is good. A restore needs the secrets key %s.\n", archive.MasterKeyID)
	}
	return nil
}

// printSaveSecretsKey says what to do with the key of a new cluster.
func printSaveSecretsKey(out io.Writer, store *secretskey.Store) error {
	set, err := store.Load()
	if err != nil || set == nil {
		return err
	}
	_, err = fmt.Fprint(out, "\nIMPORTANT: "+secretskey.SaveText(set.KeyIDs()[0], secretskey.KeySavedCommand))
	return err
}
