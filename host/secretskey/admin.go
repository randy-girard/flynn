package secretskey

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/docker/go-units"
	ct "github.com/randy-girard/flynn/controller/types"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/secretbox"
)

// Controller is the API of the stored secrets, a part of controller.Client.
type Controller interface {
	GetSecrets() (*ct.SecretsStatus, error)
	CountSecrets() (*ct.SecretsStatus, error)
	EnableSecrets(keyID string) (*ct.SecretsStatus, error)
	DisableSecrets() (*ct.SecretsStatus, error)
	RotateSecrets(keyID string, data bool) (*ct.SecretsStatus, error)
	SecretsKeySaved(keyID string) (*ct.SecretsStatus, error)
}

// Admin is the work of the flynn-host secrets:* commands. Each one can be run again after a
// stop at any point. No text of it has a key.
type Admin struct {
	// Store is the keys of the host that runs the command, and HostID its id.
	Store      *Store
	HostID     string
	Hosts      func() ([]Host, error)
	Controller Controller
	Out        io.Writer
	// Poll is the pause between two looks at the state, and Wait how long nothing may change.
	Poll, Wait time.Duration
}

// KeySavedCommand confirms that the key in use is saved.
const KeySavedCommand = "flynn-host secrets:key-saved"

// SaveText is what to do with a new key. confirm is the command that comes after it.
func SaveText(keyID, confirm string) string {
	return fmt.Sprintf(`The secrets of this cluster need the secrets key %s. Save it now, away from the cluster:

    flynn-host secrets:export-key --file=FILE    then move FILE to a safe place
    %-44s confirms that you did

Without the key nobody can restore a backup of this cluster. When every host is lost and there
is no copy of it, the env of the apps, certificates and provider keys are lost too.
`, keyID, confirm)
}

// sizeText is what somebody has to know before the values are encrypted: Postgres compresses the
// long ones, and an encrypted one cannot be compressed.
func sizeText(tables []*ct.SecretsTable) string {
	var all, events int64
	for _, t := range tables {
		all += t.Bytes
		if t.Table == "events" {
			events = t.Bytes
		}
	}
	size := func(n int64) string { return units.BytesSize(float64(n)) }
	return fmt.Sprintf(`The tables with secrets hold %s, and events has %s of that. Encrypted values cannot be
compressed: the tables can become about three times as large, %s, and events grows most.
Look first if the volume of the platform's Postgres has that room. Events are deleted after 90
days, or after the time that is set with flynn-host event-retention.

`, size(all), size(events), size(3*all))
}

var errOldController = errors.New("the controller runs an older version of Flynn, which cannot encrypt the stored secrets: run flynn-host update first")

func (a *Admin) status() (*ct.SecretsStatus, error) { return knownStatus(a.Controller.GetSecrets()) }

func knownStatus(st *ct.SecretsStatus, err error) (*ct.SecretsStatus, error) {
	if errors.Is(err, ct.ErrNotFound) {
		return nil, errOldController
	}
	return st, err
}

// wait looks at the state until look says that it is done. A busy or restarting controller may
// not answer for a while, so that ends the wait only when nothing came for as long as a.Wait.
// news starts that time again.
func (a *Admin) wait(look func(st *ct.SecretsStatus) (done, news bool, err error), late func() error) error {
	for end := time.Now().Add(a.Wait); ; time.Sleep(a.Poll) {
		st, err := a.status()
		if err == errOldController {
			return err
		}
		if err == nil {
			done, news, err := look(st)
			if done || err != nil {
				return err
			}
			if news {
				end = time.Now().Add(a.Wait)
			}
		}
		if time.Now().After(end) {
			if err != nil {
				return err
			}
			return late()
		}
	}
}

// change asks the controller for a change. The answer can come too late or get lost: then the
// state says if the change was made.
func (a *Admin) change(ask func() (*ct.SecretsStatus, error), made func(*ct.SecretsStatus) bool) error {
	_, err := ask()
	if err == nil {
		return nil
	}
	if st, serr := a.status(); serr == nil && made(st) {
		return nil
	}
	return err
}

// Prepare makes the key of a cluster that has none, and gives it to every host. Nothing is
// encrypted yet, so that the key can be saved first: ready is true when saved is and the hosts
// had this key before, or when the controller encrypts with it already.
func (a *Admin) Prepare(saved bool) (keyID string, ready bool, err error) {
	st, err := a.status()
	if err != nil {
		return "", false, err
	}
	before, err := a.Store.Load()
	if err != nil {
		return "", false, err
	}
	set, err := a.OwnSet()
	if err != nil {
		return "", false, err
	}
	keyID = set.KeyIDs()[0]
	if st.MasterKeyID != "" && st.MasterKeyID != keyID {
		if !set.Has(st.MasterKeyID) {
			return "", false, fmt.Errorf("the secrets are encrypted with the key %s, and this host does not have it: run the command on a host that has it (flynn-host secrets:status)", st.MasterKeyID)
		}
		keyID = st.MasterKeyID // it is being rotated
	}
	set, replace, err := a.settle(st, set)
	if err != nil {
		return "", false, err
	}
	if st.State == ct.SecretsOff {
		fmt.Fprint(a.Out, sizeText(st.Tables))
	}
	ready = st.MasterKeyID != "" || saved && before != nil && len(replace) == 0
	return keyID, ready, a.deliver(set, replace)
}

// OwnSet is the set of this host, and a new one when no host has a key.
func (a *Admin) OwnSet() (*Set, error) {
	set, err := a.Store.Load()
	if set != nil || err != nil {
		return set, err
	}
	hosts, err := a.Hosts()
	if err != nil {
		return nil, err
	}
	if err := nobodyIsAhead(hosts, nil); err != nil {
		return nil, err
	}
	key, err := secretbox.NewMasterKey()
	if err != nil {
		return nil, err
	}
	return NewSet(key), nil
}

// nobodyIsAhead: a new key is made on a host that knows the newest ones. Two keys at the same
// time would shut out a part of the hosts.
func nobodyIsAhead(hosts []Host, set *Set) error {
	own := set.Info()
	for _, h := range hosts {
		info, err := h.GetSecretsKey()
		if err != nil {
			return hostError(h, err)
		}
		if info.Error != "" {
			return fmt.Errorf("host %s cannot read its secrets key: %s", h.ID(), info.Error)
		}
		if info.Generation > own.Generation && (set == nil || info.Cluster == own.Cluster) {
			return isAhead(h)
		}
	}
	return nil
}

// deliver is send, and makes sure that no other command has changed a host meanwhile.
func (a *Admin) deliver(set *Set, replace map[string][]string) error {
	if err := a.send(set, replace); err != nil {
		return err
	}
	return a.agree(set)
}

// Send gives set to every host, to this one first: a run that is stopped goes on from here.
func (a *Admin) Send(set *Set) error { return a.send(set, nil) }

func (a *Admin) send(set *Set, replace map[string][]string) error {
	hosts, err := a.Hosts()
	if err != nil {
		return err
	}
	own := slices.IndexFunc(hosts, func(h Host) bool { return h.ID() == a.HostID })
	if own < 0 {
		return errors.New("this machine is not a host of the cluster: run the command on one")
	}
	err = Send(hosts[own:own+1], set, replace)
	if err == nil {
		err = Send(slices.Delete(slices.Clone(hosts), own, own+1), set, replace)
	}
	if err != nil {
		return fmt.Errorf("not every host has the secrets key now, so the controller was not asked to use it. Run the command again when this is solved. When another secrets command ran at the same time, run it again on one host:\n%w", err)
	}
	return nil
}

// Enable is Start, and waits until every stored secret is encrypted.
func (a *Admin) Enable(keyID string, saved bool) error {
	if err := a.Start(keyID, saved); err != nil {
		return err
	}
	return a.waitFor(ct.SecretsOn)
}

// Start encrypts the stored secrets with a key that every host has. New ones are encrypted
// from now on, and the controller goes on with the others. saved is true when somebody has
// saved the key.
func (a *Admin) Start(keyID string, saved bool) error {
	if err := a.controllersHave(keyID); err != nil {
		return err
	}
	if err := a.change(func() (*ct.SecretsStatus, error) { return a.Controller.EnableSecrets(keyID) },
		func(st *ct.SecretsStatus) bool { return st.MasterKeyID == keyID }); err != nil {
		return err
	}
	if !saved {
		return nil
	}
	_, err := a.Controller.SecretsKeySaved(keyID)
	return err
}

// controllersHave waits until each running controller has the key.
func (a *Admin) controllersHave(keyID string) error {
	var without []string
	return a.wait(func(st *ct.SecretsStatus) (done, news bool, err error) {
		without = nil
		for _, c := range st.Controllers {
			if !slices.Contains(c.MasterKeyIDs, keyID) {
				without = append(without, c.Name)
			}
		}
		return without == nil, false, nil
	}, func() error {
		return fmt.Errorf("a controller (%s) does not have the secrets key %s: was it started by an older flynn-host? Run flynn-host update, and then this command again", strings.Join(without, ", "), keyID)
	})
}

// waitFor shows the progress until the stored secrets have the wanted form.
func (a *Admin) waitFor(state string) error {
	last, said, percent := -1.0, "", 0
	return a.wait(func(st *ct.SecretsStatus) (done, news bool, err error) {
		if st.State == state {
			return true, false, nil
		}
		for _, t := range st.Tables {
			if t.Failed > 0 {
				return false, false, fmt.Errorf("%d values of the table %s could not be read, and stay as they are: %s", t.Failed, t.Table, t.Error)
			}
		}
		progress := st.Progress()
		news = progress != last || st.Checking
		last, percent = progress, int(100*progress)
		say := fmt.Sprintf("%s: %d%% done", st.State, percent)
		if st.Checking {
			say = st.State + ": looking at every value once more"
		}
		if say != said {
			fmt.Fprintln(a.Out, say)
			said = say
		}
		return false, news, nil
	}, func() error {
		return fmt.Errorf("the controller works on it no more, and %d%% is done: see flynn-host secrets:status and the log of the controller", percent)
	})
}

// Disable writes the stored secrets in clear text again. The key stays on the hosts: older
// backups need it.
func (a *Admin) Disable() error {
	if _, err := a.status(); err != nil {
		return err
	}
	if err := a.change(a.Controller.DisableSecrets, func(st *ct.SecretsStatus) bool { return st.MasterKeyID == "" }); err != nil {
		return err
	}
	return a.waitFor(ct.SecretsOff)
}

// Rotate gives the cluster a new key, and returns its id. Every host gets the new key beside
// the old one, then the controller changes to it, and then the old one is deleted. With data the
// controller also makes a new data key and encrypts every value again. When an earlier run was
// stopped, this one ends it, and makes no other key.
//
// A backup needs the key that it was made with, so no key leaves the hosts before somebody has
// saved it. saved is true when somebody has saved all keys of this host.
func (a *Admin) Rotate(data, saved bool) (keyID string, err error) {
	st, err := a.status()
	if err != nil {
		return "", err
	}
	inUse := st.MasterKeyID
	if inUse == "" {
		return "", errors.New("the stored secrets are not encrypted: there is no key to rotate")
	}
	set, err := a.Store.Load()
	if err != nil {
		return "", err
	}
	if set == nil || !set.Has(inUse) {
		return "", fmt.Errorf("this host does not have the secrets key %s: run the command on a host that has it (flynn-host secrets:status)", inUse)
	}
	keyID = set.KeyIDs()[0]
	others := set.KeyIDs()[1:]
	// A rotation leaves the new key first, and one that was saved before. With another key
	// there it was no rotation: after a restore the hosts keep their newer keys too.
	atEnd := keyID == inUse && len(others) > 0 && !slices.ContainsFunc(others, func(id string) bool { return id != st.SavedKeyID })
	gone := others
	if keyID == inUse && !atEnd {
		gone = set.KeyIDs()
	}
	if err := a.mayGo(gone, st, data, saved); err != nil {
		return "", err
	}
	set, replace, err := a.settle(st, set)
	if err != nil {
		return "", err
	}
	switch {
	case keyID != inUse:
		fmt.Fprintf(a.Out, "An earlier rotation to the key %s was stopped: going on with it.\n", keyID)
	case atEnd:
		fmt.Fprintf(a.Out, "An earlier rotation to the key %s was stopped at its end: ending it. For another key run the command again.\n", keyID)
		if !data {
			return keyID, a.dropOldKey(set, replace)
		}
	default:
		hosts, err := a.Hosts()
		if err != nil {
			return "", err
		}
		if err := nobodyIsAhead(hosts, set); err != nil {
			return "", err
		}
		key, err := secretbox.NewMasterKey()
		if err != nil {
			return "", err
		}
		set = set.Next(key, set.Keys[0])
		keyID = key.ID()
	}
	if err := a.deliver(set, replace); err != nil {
		return "", err
	}
	if err := a.controllersHave(keyID); err != nil {
		return "", err
	}
	if !atEnd || st.State != ct.SecretsRotating { // else the values are being rewritten already
		if err := a.change(func() (*ct.SecretsStatus, error) { return a.Controller.RotateSecrets(keyID, data) },
			func(now *ct.SecretsStatus) bool {
				return now.MasterKeyID == keyID && (!data || now.DataKeyID != st.DataKeyID)
			}); err != nil {
			return "", err
		}
	}
	if err := a.dropOldKey(set, nil); err != nil {
		return "", err
	}
	if data {
		return keyID, a.waitFor(ct.SecretsOn)
	}
	return keyID, nil
}

// mayGo fails when nobody has confirmed that the keys are saved. The controller notes a yes for
// the key in use, so that a run after a stop does not ask again.
func (a *Admin) mayGo(keys []string, st *ct.SecretsStatus, data, saved bool) error {
	var unsaved []string
	for _, id := range keys {
		if id != st.SavedKeyID {
			unsaved = append(unsaved, id)
		}
	}
	if len(unsaved) == 0 {
		return nil
	}
	if !saved {
		again := "flynn-host secrets:rotate"
		if data {
			again += " --data"
		}
		return fmt.Errorf(`the rotation deletes the secrets key %s from the hosts, and nobody has confirmed that it is saved. A backup that was made with it needs it. Nothing is changed. Save it first, away from the cluster:

    flynn-host secrets:export-key --file=FILE    writes every key of this host
    %s --key-saved    confirms that you have saved it, and rotates`, strings.Join(unsaved, " and "), again)
	}
	if slices.Contains(unsaved, st.MasterKeyID) {
		_, err := a.Controller.SecretsKeySaved(st.MasterKeyID)
		return err
	}
	return nil
}

// dropOldKey leaves only the first key of set. A host that does not answer now loses the old
// key later: the other hosts send it the new set.
func (a *Admin) dropOldKey(set *Set, replace map[string][]string) error {
	next := set.Next(set.Keys[0])
	err := a.send(next, replace)
	if err == nil {
		return nil
	}
	if own, lerr := a.Store.Load(); lerr == nil && own.equal(next) {
		fmt.Fprintf(a.Out, "The key is changed. Some hosts have the old one too, until they answer again:\n%s\n", errors.Unwrap(err))
		return nil
	}
	return err
}

// KeySaved confirms that the key in use is saved. With a file it looks if the key is in it.
func (a *Admin) KeySaved(file string) (keyID string, err error) {
	st, err := a.status()
	if err != nil {
		return "", err
	}
	if st.MasterKeyID == "" {
		return "", errors.New("the stored secrets are not encrypted: there is no key to save")
	}
	if file != "" {
		saved, err := ReadFile(file)
		if err != nil {
			return "", err
		}
		if !saved.Has(st.MasterKeyID) {
			return "", fmt.Errorf("%s has the key %s, and the cluster uses %s", file, strings.Join(saved.KeyIDs(), ", "), st.MasterKeyID)
		}
	}
	_, err = a.Controller.SecretsKeySaved(st.MasterKeyID)
	return st.MasterKeyID, err
}

// HostInfo is what one host says about its keys.
type HostInfo struct {
	ID string `json:"id"`
	*host.SecretsKeyInfo
}

// Status is the state of the controller and of each host. With count the controller reads every
// value, which can take minutes.
func (a *Admin) Status(count bool) (*ct.SecretsStatus, []HostInfo, error) {
	ask := a.Controller.GetSecrets
	if count {
		ask = a.Controller.CountSecrets
	}
	st, err := knownStatus(ask())
	if err != nil {
		return nil, nil, err
	}
	hosts, err := a.Hosts()
	if err != nil {
		return nil, nil, err
	}
	var infos []HostInfo
	for _, h := range hosts {
		info, err := h.GetSecretsKey()
		if err != nil {
			info = &host.SecretsKeyInfo{Error: hostError(h, err).Error()}
		}
		infos = append(infos, HostInfo{h.ID(), info})
	}
	return st, infos, nil
}
