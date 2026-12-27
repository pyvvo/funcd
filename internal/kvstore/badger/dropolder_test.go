package badger

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"testing"

	badger "github.com/dgraph-io/badger/v4"
	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/internal/backup"
	"github.com/pyvvo/funcd/internal/kvstore"
)

// ADR-0380 Decision 5: a full export carries every version that Badger still holds of a key, and an incremental one every
// version since its cursor. A write that drops the older ones keeps them out of both, and a restore reads the new value.
func TestDropOlderKeepsEarlierValuesOutOfEveryExport(t *testing.T) {
	t.Parallel()
	const keys = 5
	value := func(gen string, i int) []byte { return []byte(fmt.Sprintf("%s-value-%d", gen, i)) }
	for name, drop := range map[string]bool{"with the mark": true, "without it": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			bucket := newFakeBucket()
			kv, seams := openBackupKV(t, t.TempDir(), bucket)
			t.Cleanup(func() { _ = kv.(io.Closer).Close() })
			write := func(gen string) {
				for i := range keys {
					res, err := kv.(kvstore.Conditional).PutIf(ctx, fmt.Sprintf(".secret/ns/s/%d", i), value(gen, i), kvstore.Write{DropOlder: drop})
					require.NoError(t, err)
					require.True(t, res.Done)
				}
			}
			carried := func(prefix, gen string) int {
				n := 0
				for _, key := range bucket.keys(prefix) {
					data, err := bucket.Get(ctx, key)
					require.NoError(t, err)
					for i := range keys {
						n += bytes.Count(data, value(gen, i))
					}
				}
				return n
			}
			for i := range keys { // as a funcd from before the mark wrote them
				require.NoError(t, kv.Put(ctx, fmt.Sprintf(".secret/ns/s/%d", i), value("first", i)))
			}
			write("second")
			require.NoError(t, seams.Backup.(*exporter).Rebaseline(ctx))
			write("third")
			write("fourth")
			ship(t, seams)

			if !drop {
				require.Equal(t, keys, carried(basePrefix, "first"), "the control: Badger exports what it still holds")
				require.Equal(t, keys, carried(incPrefix, "third"))
				return
			}
			require.Zero(t, carried(basePrefix, "first"))
			require.Equal(t, keys, carried(basePrefix, "second"))
			require.Zero(t, carried(incPrefix, "second"))
			require.Zero(t, carried(incPrefix, "third"))
			require.Equal(t, keys, carried(incPrefix, "fourth"))
			require.NoError(t, restoreDB(t, bucket).View(func(txn *badger.Txn) error {
				for i := range keys {
					item, err := txn.Get([]byte(fmt.Sprintf(".secret/ns/s/%d", i)))
					require.NoError(t, err)
					got, err := item.ValueCopy(nil)
					require.NoError(t, err)
					require.Equal(t, value("fourth", i), got)
				}
				return nil
			}))
		})
	}
}

// ADR-0380 Decision 6: a base and a segment name the Secrets keys as they are before the export reads: here the answer
// comes with a write, which each export then carries. Asked once the read is over, a change that ended meanwhile would
// leave a value that needs the previous key in a backup that does not name it.
func TestExportAsksForItsKeysBeforeItReads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	bucket := newFakeBucket()
	var kv kvstore.KV
	asked := 0
	cfg := BackupConfig{SecretsKeys: func() backup.Keys {
		asked++
		require.NoError(t, kv.Put(ctx, "marker", []byte(fmt.Sprintf("asked-%d;", asked))))
		return backup.Keys{SecretsKey: fmt.Sprintf("k%d", asked), PreviousSecretsKey: fmt.Sprintf("p%d", asked), MasterSecret: "not the KV's"}
	}}
	kv, seams := openBackupKVWith(t, t.TempDir(), bucket, cfg)
	t.Cleanup(func() { _ = kv.(io.Closer).Close() })
	require.NoError(t, seams.Backup.(*exporter).Rebaseline(ctx))
	ship(t, seams)
	base := baseDirOf(t, bucket, 1)
	for i, dir := range []string{base, incDir(1, 1)} {
		data, err := bucket.Get(ctx, dir+"part-00000")
		require.NoError(t, err)
		require.Contains(t, string(data), fmt.Sprintf("asked-%d;", i+1), dir)
		m := readManifest(t, bucket, dir)
		require.Equal(t, fmt.Sprintf("k%d p%d", i+1, i+1), m.SecretsKey+" "+m.PreviousSecretsKey)
	}
	points, err := ListPoints(ctx, bucket)
	require.NoError(t, err)
	require.Len(t, points, 2)
	require.Equal(t, "k2 p2", points[1].SecretsKey+" "+points[1].PreviousSecretsKey, "a point names the keys of its own manifest")
	raw, err := bucket.Get(ctx, base+manifestName)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "not the KV's")
}
