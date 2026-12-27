// Package escrow holds the restore key rules over the operator's escrow set (ADR-0204 Decisions 4, 5): the secrets
// key and the master secret a generation names, matched by content fingerprint, and the credentials a new master
// changes. funcd never writes the escrow set.
package escrow

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/backup"
	"github.com/pyvvo/funcd/internal/backup/envelope"
	"github.com/pyvvo/funcd/internal/blob/s3gateway"
	"github.com/pyvvo/funcd/internal/secrets/aesgcm"
	"github.com/pyvvo/funcd/internal/store"
)

// The escrow set's key directories (Decision 4).
const SecretsDir, MasterDir = "secrets", "master"

// The credentials a new master secret changes (Decision 5).
const (
	s3Keypair = "s3-keypair"
	lakeToken = "lake-token"
)

// Find returns the file under dir/sub whose envelope.Fingerprint is fp; none ⇒ fault.NotFound naming fp, the
// fingerprints found and every symlink that does not resolve. Symlinked files and directories count as regular ones.
// The bytes are fingerprinted as they are, so an escrow copy must be byte-exact.
func Find(dir, sub, fp string) (string, error) {
	const op = "escrow.Find"
	if dir == "" {
		return "", fault.NotFoundf(op, "no escrow directory given to find %s", fp)
	}
	root := filepath.Join(dir, sub)
	s := search{fp: fp, seen: map[string]bool{}}
	err := s.visit(root)
	switch {
	case s.match != "":
		return s.match, nil
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return "", fault.Wrapf(err, fault.Invalid, op, "read escrow directory %s", root)
	}
	if len(s.found) == 0 {
		s.found = []string{"none"}
	}
	return "", fault.NotFoundf(op, "no file under %s has fingerprint %s; found: %s", root, fp, strings.Join(s.found, ", "))
}

// search is one Find: seen holds the resolved directories already read, so a symlink loop ends.
type search struct {
	fp, match string
	found     []string
	seen      map[string]bool
}

// visit fingerprints the file at p or reads the directory at p, through symlinks; a symlink that does not resolve is
// listed in found rather than dropped.
func (s *search) visit(p string) error {
	info, err := os.Stat(p)
	if err != nil {
		if l, lerr := os.Lstat(p); lerr == nil && l.Mode()&fs.ModeSymlink != 0 {
			s.found = append(s.found, "unresolved symlink ("+err.Error()+")")
			return nil
		}
		return err
	}
	if info.Mode().IsRegular() {
		b, err := os.ReadFile(p) //nolint:gosec // the operator's escrow directory
		if err != nil {
			return err
		}
		if got := envelope.Fingerprint(b); got != s.fp {
			s.found = append(s.found, got+" ("+p+")")
		} else {
			s.match = p
		}
		return nil
	}
	if !info.IsDir() {
		return nil
	}
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil || s.seen[resolved] {
		return err
	}
	s.seen[resolved] = true
	entries, err := os.ReadDir(p)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := s.visit(filepath.Join(p, e.Name())); err != nil || s.match != "" {
			return err
		}
	}
	return nil
}

// CheckSecretsKeys requires each Secrets key that a backup's manifest names to be the restore's current or previous one
// (ADR-0380 Decision 7), so a backup from before a change of the key restores under the new one. A manifest that names
// no key holds plaintext, which needs a restore without a key or with PreviousNone. A miss is fault.Invalid naming the
// fingerprint and the escrow file that has it, if any.
func CheckSecretsKeys(named backup.Keys, have aesgcm.Keys, dir string) error {
	const op = "escrow.CheckSecretsKeys"
	configured := envelope.SecretsKeys(have)
	has := []string{cmp.Or(configured.SecretsKey, backup.NoSecretsKey)}
	if configured.PreviousSecretsKey != "" {
		has = append(has, configured.PreviousSecretsKey)
	}
	for _, fp := range []string{cmp.Or(named.SecretsKey, backup.NoSecretsKey), named.PreviousSecretsKey} {
		switch {
		case fp == "" || slices.Contains(has, fp):
		case fp == backup.NoSecretsKey:
			return fault.Invalidf(op, "it holds Secret values in plaintext and secrets.encryptionKeyFile is set (fingerprint %s): "+
				"set secrets.previous.none to encrypt them with it, or unset secrets.encryptionKeyFile", configured.SecretsKey)
		default:
			hint := "no escrow file matches it"
			if dir != "" {
				if p, err := Find(dir, SecretsDir, fp); err == nil {
					hint = "the escrow file " + p + " matches it"
				}
			}
			return fault.Invalidf(op, "it holds Secret values under the secrets key %s, and secrets.encryptionKeyFile and "+
				"secrets.previous have %s; %s", fp, strings.Join(has, " and "), hint)
		}
	}
	return nil
}

// MasterPlan is what a restore does with the master secret after the load: write Install, when set, to Path 0600;
// List: acceptNew took another master, or m names none, so ListChanged prints the credentials that change.
type MasterPlan struct {
	Install []byte
	Path    string
	List    bool
}

// PlanMaster, before any part is read, writes nothing (Decision 5): a set masterFile must have m's fingerprint;
// unset, the matching file under dir/MasterDir is to be installed at Decision 7's path; else fault.Invalid naming the
// fingerprint, unless acceptNew. m naming no master is no check, nothing installed, and a list of what may change.
func PlanMaster(m backup.Manifest, masterFile, dataDir, dir string, acceptNew bool) (MasterPlan, error) {
	const op = "escrow.PlanMaster"
	plan := MasterPlan{Path: s3gateway.MasterPath(masterFile, dataDir)}
	if m.MasterSecret == "" {
		plan.List = true
		return plan, nil
	}
	refuse := func(why string) (MasterPlan, error) {
		if acceptNew {
			plan.List = true
			return plan, nil
		}
		return MasterPlan{}, fault.Invalidf(op, "generation %d needs master secret %s: %s; escrow it or pass "+
			"--new-master-secret", m.Generation, m.MasterSecret, why)
	}
	if masterFile != "" {
		b, err := os.ReadFile(masterFile) //nolint:gosec // the operator's s3gateway.masterSecretFile
		if err != nil {
			return refuse("s3gateway.masterSecretFile " + masterFile + " does not read: " + err.Error())
		}
		if envelope.Fingerprint(b) != m.MasterSecret {
			return refuse("s3gateway.masterSecretFile " + masterFile + " has " + envelope.Fingerprint(b))
		}
		return plan, nil
	}
	p, err := Find(dir, MasterDir, m.MasterSecret)
	if err != nil {
		return refuse(err.Error())
	}
	b, err := os.ReadFile(p) //nolint:gosec // the operator's escrow directory
	if err != nil {
		return MasterPlan{}, fault.Wrapf(err, fault.Invalid, op, "read escrow file %s", p)
	}
	plan.Install = b
	return plan, nil
}

// Derived is one credential a new master secret changes: Credential is "s3-keypair" or "lake-token".
type Derived struct {
	Kind            v1.Kind
	Namespace, Name string
	Credential      string
}

// ListChanged reads the loaded store for every credential derived from the master (Decision 5): a Function's
// spec.bindings.blob keypair (addS3Env) and spec.bindings.lake token (resolveLakeEnv), a Lake's spec.bindings.blob keypair
// (engineEnv); keypairs gateway on or off, since a copy may predate the config. nil unless plan.List.
func ListChanged(ctx context.Context, plan MasterPlan, st store.Store) ([]Derived, error) {
	if !plan.List {
		return nil, nil
	}
	fns, err := st.List(ctx, v1.KindFunction.GVK(), store.ListOptions{})
	if err != nil {
		return nil, err
	}
	css, err := st.List(ctx, v1.KindLake.GVK(), store.ListOptions{})
	if err != nil {
		return nil, err
	}
	var out []Derived
	for _, o := range fns.Items {
		fn, ok := o.(*v1.Function)
		if !ok {
			continue
		}
		if len(fn.Spec.Bindings.Blob) > 0 {
			out = append(out, Derived{v1.KindFunction, string(fn.Namespace), string(fn.Name), s3Keypair})
		}
		if len(fn.Spec.Bindings.Lake) > 0 {
			out = append(out, Derived{v1.KindFunction, string(fn.Namespace), string(fn.Name), lakeToken})
		}
	}
	for _, o := range css.Items {
		if cs, ok := o.(*v1.Lake); ok && len(cs.Spec.Bindings.Blob) > 0 {
			out = append(out, Derived{v1.KindLake, string(cs.Namespace), string(cs.Name), s3Keypair})
		}
	}
	slices.SortFunc(out, func(a, b Derived) int {
		return cmp.Or(strings.Compare(string(a.Kind), string(b.Kind)), strings.Compare(a.Namespace, b.Namespace),
			strings.Compare(a.Name, b.Name), strings.Compare(a.Credential, b.Credential))
	})
	return out, nil
}
