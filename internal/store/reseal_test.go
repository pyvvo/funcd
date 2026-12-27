package store_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/secrets/aesgcm"
	"github.com/pyvvo/funcd/internal/store"
	badgerstore "github.com/pyvvo/funcd/internal/store/badger"
	"github.com/pyvvo/funcd/internal/store/memory"
)

// ADR-0380 Decision 4: a new key moves every stored Secret under it, and nothing else. The object, its resourceVersion
// and the store's revision stay, no watcher hears of it, and a kind with no key is left alone.
func TestResealChangesNoObject(t *testing.T) {
	t.Parallel()
	k1, k2 := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
	for name, open := range map[string]func(t *testing.T) store.Engine{
		"memory": func(*testing.T) store.Engine { return memory.New() },
		"badger": func(t *testing.T) store.Engine {
			eng, err := badgerstore.Open(t.TempDir())
			require.NoError(t, err)
			return eng
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			eng := open(t)
			t.Cleanup(func() { _ = eng.Close() })
			under := func(keys aesgcm.Keys) store.Store {
				ring, err := aesgcm.NewKeyring(keys)
				require.NoError(t, err)
				return store.New(eng, store.WithEncryptor([]v1.Kind{v1.KindSecret}, ring))
			}
			old := under(aesgcm.Keys{Current: k1})
			for _, name := range []v1.ObjectName{"a", "b", "c"} {
				_, err := old.Create(ctx, configSecret(name))
				require.NoError(t, err)
			}
			_, err := old.Create(ctx, configMap("default", "plain"))
			require.NoError(t, err)

			both := under(aesgcm.Keys{Current: k2, Previous: k1})
			_, err = both.Update(ctx, renewed(t, both, "b"))
			require.NoError(t, err, "a write during the change")
			before, err := both.List(ctx, v1.KindSecret.GVK(), store.ListOptions{})
			require.NoError(t, err)
			require.Len(t, before.Items, 3)
			w, err := both.Watch(ctx, v1.KindSecret.GVK(), store.WatchOptions{SinceResourceVersion: before.ResourceVersion})
			require.NoError(t, err)
			defer w.Stop()

			replacer := both.(store.KeyReplacer)
			n, err := replacer.Reseal(ctx, v1.KindSecret)
			require.NoError(t, err)
			require.Equal(t, 2, n, "b was written under the new key already")
			n, err = replacer.Reseal(ctx, v1.KindSecret)
			require.NoError(t, err)
			require.Zero(t, n, "nothing is left")
			n, err = replacer.Reseal(ctx, v1.KindConfigMap)
			require.NoError(t, err)
			require.Zero(t, n, "a ConfigMap has no key")

			after, err := under(aesgcm.Keys{Current: k2}).List(ctx, v1.KindSecret.GVK(), store.ListOptions{})
			require.NoError(t, err, "the new key alone opens them all")
			require.Equal(t, before, after, "neither an object nor the store's revision changed")
			select {
			case ev := <-w.ResultChan():
				t.Fatalf("a watcher heard %s", ev.Type)
			case <-time.After(50 * time.Millisecond):
			}
		})
	}
}

// ADR-0380 Decision 4: a stored Secret that opens under no configured key is named, and the others still move.
func TestResealGoesOnPastARecordThatDoesNotOpen(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	eng := memory.New()
	ring, err := aesgcm.NewKeyring(aesgcm.Keys{Current: bytes.Repeat([]byte{1}, 32)})
	require.NoError(t, err)
	_, err = store.New(eng, store.WithEncryptor([]v1.Kind{v1.KindSecret}, ring)).Create(ctx, configSecret("lost"))
	require.NoError(t, err)
	st := store.New(eng, store.WithEncryptor([]v1.Kind{v1.KindSecret}, tagged("new")))
	_, err = store.New(eng, store.WithEncryptor([]v1.Kind{v1.KindSecret}, tagged("old"))).Create(ctx, configSecret("zeta"))
	require.NoError(t, err)

	n, err := st.(store.KeyReplacer).Reseal(ctx, v1.KindSecret)
	require.ErrorContains(t, err, `Secret "default/lost"`)
	require.NotContains(t, err.Error(), "zeta")
	require.Equal(t, 1, n)
	n, err = store.New(eng).(store.KeyReplacer).Reseal(ctx, v1.KindSecret)
	require.NoError(t, err)
	require.Zero(t, n, "a store with no encryptor has nothing to seal again")
}

// tagged is a Resealer that writes its name before a value and also opens what "old" wrote.
type tagged string

func (e tagged) Encrypt(_ context.Context, pt []byte) ([]byte, error) {
	return append([]byte(string(e)+":"), pt...), nil
}

func (e tagged) Decrypt(_ context.Context, data []byte) ([]byte, error) {
	for _, tag := range []string{string(e), "old"} {
		if pt, ok := bytes.CutPrefix(data, []byte(tag+":")); ok {
			return pt, nil
		}
	}
	return nil, fault.Wrapf(errors.New("no tag"), fault.Invalid, "tagged", "open")
}

func (e tagged) Reseal(ctx context.Context, data []byte) ([]byte, bool, error) {
	pt, err := e.Decrypt(ctx, data)
	if err != nil || bytes.HasPrefix(data, []byte(string(e)+":")) {
		return data, false, err
	}
	out, err := e.Encrypt(ctx, pt)
	return out, err == nil, err
}

func configSecret(name v1.ObjectName) *v1.Secret {
	obj, _ := v1.NewObject(v1.KindSecret)
	s := obj.(*v1.Secret)
	s.Namespace, s.ResourceGroup, s.Name = "default", "rg1", name
	s.Spec.Data = map[string][]byte{"token": []byte("value-of-" + name)}
	return s
}

func renewed(t *testing.T, st store.Store, name v1.ObjectName) *v1.Secret {
	t.Helper()
	obj, err := st.Get(context.Background(), v1.KindSecret.GVK(), "default", name)
	require.NoError(t, err)
	s := obj.(*v1.Secret)
	s.Spec.Data["token"] = []byte("renewed")
	return s
}
