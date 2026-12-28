package gocloud_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/internal/blob"
	"github.com/pyvvo/funcd/internal/blob/blobcontract"
	"github.com/pyvvo/funcd/internal/blob/gocloud"
	"github.com/pyvvo/funcd/internal/testkit/blobseed"
	"github.com/pyvvo/funcd/internal/testkit/s3stub"
)

// Issue 715 / 768: fileblob pages by key while it walks in file-name order, so t/events.json, which sorts
// before the t/events/ directory's keys but is walked after them, was lost past the first 1000.
func TestIssue715_FileListKeepsEveryKey(t *testing.T) {
	testFileListKeepsEveryKey(t)
}

// scenario: file-list-keeps-every-key (ADR-0184).
func TestScenarioFileListKeepsEveryKey(t *testing.T) {
	testFileListKeepsEveryKey(t)
}

// scenario: list-after-contract (ADR-0184) — the contract suite, whose list-after case pins ListAfter on the
// memory and file drivers.
func TestScenarioListAfterContract(t *testing.T) {
	runContract(t)
}

// An s3:// URL may set a prefix for all the keys of the bucket (ADR-0203 Decision 5). S3 orders whole keys, so a listing
// after a key names that prefix too: without it, S3 starts from the first key again when the prefix sorts after the key,
// and finds nothing when it sorts before.
func TestListAfterOnS3KeepsTheURLsPrefix(t *testing.T) {
	t.Parallel()
	for name, params := range map[string][]string{
		"no prefix":              nil,
		"a prefix sorting first": {"prefix=a/"},
		"a prefix sorting last":  {"prefix=zz/"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b, err := gocloud.OpenWith(context.Background(), s3stub.New(t, nil).URL(params...),
				gocloud.OpenOptions{Static: &gocloud.StaticKey{ID: "AKIDSTORE", Secret: "s"}})
			require.NoError(t, err)
			t.Cleanup(func() { _ = b.Close() })
			blobcontract.ListAfter(t, b)
		})
	}
}

// s3blob stores some keys in another form, such as one that spells out its own "__0x<hex>__" escape. S3 orders the stored
// keys, so a listing resumes after the stored form of a key: paged by one, it returns each key once, with one request a
// page.
func TestListAfterOnS3ResumesAfterAStoredKey(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	keys := []string{"a", "a__0x2f__b", "a__0x6z", "a__0x7e__b", "a\x01b", "b/../c", "b__0x2f/", "z"}
	for name, params := range map[string][]string{"no prefix": nil, "a prefix that is escaped too": {"prefix=x../"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := s3stub.New(t, nil)
			b, err := gocloud.OpenWith(ctx, s.URL(params...), gocloud.OpenOptions{Static: &gocloud.StaticKey{ID: "AKIDSTORE", Secret: "s"}})
			require.NoError(t, err)
			t.Cleanup(func() { _ = b.Close() })
			for _, k := range keys {
				require.NoError(t, b.Put(ctx, k, []byte("x"), blob.PutOptions{}))
			}
			var paged []string
			after, more := "", true
			for len(paged) < len(keys) && more {
				var items []blob.Attributes
				items, more, err = b.ListAfter(ctx, "", after, 1)
				require.NoError(t, err)
				require.Len(t, items, 1, "after %q", after)
				after = items[0].Key
				paged = append(paged, after)
			}
			require.ElementsMatch(t, keys, paged)
			require.False(t, more)
			requests, _ := s.Seen()
			require.Len(t, requests, 2*len(keys), "a put and one listing per key")
		})
	}
}

// The keys are seeded through blobseed: the test checks the walk, and 1001 synced Puts are slow (ADR-0278 Decision 4).
func testFileListKeepsEveryKey(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	want := make([]string, 0, 1001)
	objects := make(map[string][]byte, 1001)
	for i := range 1000 {
		want = append(want, fmt.Sprintf("t/events/x%04d", i))
	}
	want = append(want, "t/events.json")
	for _, k := range want {
		objects[k] = []byte("x")
	}
	blobseed.Objects(t, dir, objects)
	b, err := gocloud.Open(ctx, gocloud.FileURL(dir))
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Close() })
	slices.Sort(want)

	items, err := b.List(ctx, "t/")
	require.NoError(t, err)
	got := make([]string, 0, len(items))
	for _, it := range items {
		got = append(got, it.Key)
	}
	require.Contains(t, got, "t/events.json")
	require.Equal(t, want, got)
}
