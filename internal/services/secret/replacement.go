package secret

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/backup"
	"github.com/pyvvo/funcd/internal/backup/envelope"
	"github.com/pyvvo/funcd/internal/kvstore"
	"github.com/pyvvo/funcd/internal/platform/hold"
	"github.com/pyvvo/funcd/internal/secrets/aesgcm"
	"github.com/pyvvo/funcd/internal/snapshot"
	"github.com/pyvvo/funcd/internal/store"
)

const (
	// resealConcurrency is how many values of Stores a pass seals again at once: the KV engine commits them together, and
	// a workload's write meanwhile waits for one such commit (ADR-0380 Decision 4).
	resealConcurrency = 8
	// resealRetry is the wait before a pass that met an error begins again.
	resealRetry = time.Minute
	// resealHoldPoll is how often a change that a held platform delays looks for the release.
	resealHoldPoll = time.Second
	// namedInLog is how many of the values that a pass could not move its log line names.
	namedInLog = 5
)

// eachValue calls fn with each value of a Store that kv holds, the quarantined ones too: the key it is kept at, the
// record it was sealed for, and its stored form, which fn may not keep.
func eachValue(ctx context.Context, kv kvstore.KV, fn func(key, record string, stored []byte) error) error {
	exp, ok := kv.(interface{ SnapshotPrefix(string) snapshot.Source })
	if !ok {
		return fault.Internalf("secret.eachValue", "the KV driver exports no prefix")
	}
	for _, root := range []string{Stores.Root, Stores.Quarantine} {
		if _, err := exp.SnapshotPrefix(root).Snapshot(ctx, func(r snapshot.Record) error {
			key := root + string(r.Key)
			record, ok := Stores.Record(key)
			if !ok {
				return nil
			}
			return fn(key, record, r.Value)
		}); err != nil {
			return err
		}
	}
	return nil
}

// CheckKeys refuses a KV engine that holds a value of a Store which needs a key that keys do not name (ADR-0380 Decision
// 3): the engine is restored on its own, so #93's check of the metastore does not answer for it. The error is
// fault.Invalid and names a value, the key it needs by its fingerprint, and what to set. A value whose frame names no key
// needs none.
func CheckKeys(ctx context.Context, kv kvstore.KV, keys aesgcm.Keys) error {
	const op = "secret.CheckKeys"
	named := envelope.SecretsKeys(keys)
	current := cmp.Or(named.SecretsKey, backup.NoSecretsKey)
	return eachValue(ctx, kv, func(key, _ string, stored []byte) error {
		switch name := keyOf(stored); {
		case name == "" || name == current || name == named.PreviousSecretsKey:
			return nil
		case name == backup.NoSecretsKey:
			return fault.Invalidf(op, "secrets.encryptionKeyFile is set and the KV data holds values of Secrets of type Store in plaintext, such as "+
				"%q: set secrets.previous.none to encrypt them", key)
		case keys.Current == nil:
			return fault.Invalidf(op, "the KV data holds encrypted values of Secrets of type Store, such as %q, and secrets.encryptionKeyFile is not "+
				"set: set it to the key with the fingerprint %s", key, name)
		default:
			return fault.Invalidf(op, "the KV data holds values of Secrets of type Store that another key encrypted, such as %q: set "+
				"secrets.previous.encryptionKeyFile to the key with the fingerprint %s (secrets.encryptionKeyFile has %s)", key, name, named.SecretsKey)
		}
	})
}

// Replacement is the change of the Secrets key that a configuration describes (ADR-0380): every stored Secret value moves
// under the current key while funcd serves. It keeps no record of its progress, so a start begins it again.
type Replacement struct {
	keys  aesgcm.Keys
	retry time.Duration
	ended atomic.Bool
}

// NewReplacement is the change that keys describe, none when they name no previous key.
func NewReplacement(keys aesgcm.Keys) *Replacement {
	return &Replacement{keys: keys, retry: resealRetry}
}

// Pending reports whether a stored value may still need the previous key: from the start until a pass went through every
// value and met no error. A backup asks before it reads.
func (r *Replacement) Pending() bool { return r.keys.Replacing() && !r.ended.Load() }

// Floor refuses a write while the data filesystem is below its free-space floor (ADR-0296).
type Floor interface {
	Check(ctx context.Context, bytes int64) error
}

// ReplacementDeps are what Run seals again and where. KV is left out when Stores does not seal: the server then keeps no
// value of a Store on disk.
type ReplacementDeps struct {
	Metastore store.KeyReplacer
	KV        kvstore.KV
	Stores    Sealer
	Floor     Floor     // nil never refuses
	Hold      hold.Gate // nil is never held
	Logger    *slog.Logger
}

// Run makes passes until one met no error, and logs that nothing needs the previous key (ADR-0380 Decision 4). It waits
// while the platform is held, and returns at once when there is no change.
func (r *Replacement) Run(ctx context.Context, d ReplacementDeps) {
	if !r.Pending() {
		return
	}
	if d.Hold == nil {
		d.Hold = hold.Never
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	named := envelope.SecretsKeys(r.keys)
	log := d.Logger.With("component", "services.secret.replacement", "secretsKey", named.SecretsKey, "previousSecretsKey", named.PreviousSecretsKey)
	next := "remove secrets.previous, and keep the old key in the escrow while a backup names it"
	if r.keys.PreviousNone {
		next = "remove secrets.previous"
	}
	total := 0
	for {
		wait := resealHoldPoll
		if !d.Hold.Held() {
			n, err := r.pass(ctx, d)
			total += n
			switch {
			case err == nil:
				r.ended.Store(true)
				log.InfoContext(ctx, "every stored Secret value is encrypted with secrets.encryptionKeyFile, and nothing needs the previous key: "+next,
					"values", total)
				return
			case ctx.Err() != nil:
				return
			}
			log.WarnContext(ctx, "stored Secret values still need the previous key: keep secrets.previous", "error", err, "retryIn", r.retry)
			wait = r.retry
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// pass seals again each stored value that the current key does not seal, and returns how many it wrote. A value that it
// cannot move is in the error, and the others go on.
func (r *Replacement) pass(ctx context.Context, d ReplacementDeps) (int, error) {
	n, merr := d.Metastore.Reseal(ctx, v1.KindSecret)
	if d.Stores.mode != ModeSealed {
		return n, merr
	}
	m, err := resealStores(ctx, d)
	return n + m, errors.Join(merr, err)
}

// staleValue is a value under the previous key: where it is kept, and the record that it was sealed for.
type staleValue struct{ key, record string }

func resealStores(ctx context.Context, d ReplacementDeps) (int, error) {
	const op = "secret.Replacement"
	kv, ok := d.KV.(kvstore.Conditional)
	if !ok {
		return 0, fault.Internalf(op, "the KV driver has no conditional write")
	}
	var stale []staleValue
	if err := eachValue(ctx, d.KV, func(key, record string, stored []byte) error {
		if d.Stores.stale(stored) {
			stale = append(stale, staleValue{key: key, record: record})
		}
		return nil
	}); err != nil {
		return 0, err
	}
	var (
		mu   sync.Mutex
		n    int
		left int      // the values that still need the previous key
		why  []string // for the first of them
		g    errgroup.Group
	)
	g.SetLimit(resealConcurrency)
	for _, v := range stale {
		g.Go(func() error {
			changed, err := resealValue(ctx, d, kv, v)
			mu.Lock()
			defer mu.Unlock()
			if changed {
				n++
			}
			if err != nil {
				if left++; left <= namedInLog {
					why = append(why, fmt.Sprintf("%q: %v", v.key, err))
				}
			}
			return nil
		})
	}
	_ = g.Wait() // each value's error is kept above
	if left > 0 {
		return n, fault.Internalf(op, "%d value(s) of Secrets of type Store still need the previous key: %s", left, strings.Join(why, "; "))
	}
	return n, nil
}

// errClosed is a value that does not open under the key that its frame names: funcd never rewrites what it cannot open.
var errClosed = errors.New("it does not open: it was changed or moved; write it again or delete it")

// resealValue seals v again if it is still what it was: a write since, by a workload, is under the current key already.
func resealValue(ctx context.Context, d ReplacementDeps, kv kvstore.Conditional, v staleValue) (changed bool, err error) {
	e, found, err := kv.GetEntry(ctx, v.key)
	if err != nil || !found {
		return false, err
	}
	out, stale, err := d.Stores.Reseal(v.record, e.Value)
	if err != nil {
		return false, errClosed
	}
	if !stale {
		return false, nil
	}
	if d.Floor != nil {
		if err := d.Floor.Check(ctx, int64(len(out))); err != nil {
			return false, err
		}
	}
	res, err := kv.PutIf(ctx, v.key, out, kvstore.Write{IfVersion: e.Version, DropOlder: true})
	return res.Done, err
}
