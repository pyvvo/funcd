package loopfs_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/internal/platform/loopfs"
)

// TestLoopfsAsRoot makes a preallocated image, mounts it, and removes both (ADR-0294 Decision 6).
func TestLoopfsAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: run `just test-volumes-root`")
	}
	ctx := context.Background()
	dir := t.TempDir()
	image, mount := filepath.Join(dir, "x.img"), filepath.Join(dir, "x")
	require.NoError(t, loopfs.Create(ctx, image, 64<<20, ""))
	fi, err := os.Stat(image)
	require.NoError(t, err)
	require.Equal(t, int64(64<<20), fi.Size())
	require.GreaterOrEqual(t, fi.Sys().(*syscall.Stat_t).Blocks*512, int64(64<<20), "its blocks are allocated")
	require.Error(t, loopfs.Create(ctx, image, 64<<20, ""), "an image is never made over another")

	require.NoError(t, loopfs.Mount(image, mount))
	require.Equal(t, "1", loopAttr(t, mount, "loop/dio"), "the loop device writes the image with direct I/O")
	require.Equal(t, "512", loopAttr(t, mount, "queue/logical_block_size"), "its blocks stay the default where they suffice")
	require.Equal(t, "1", loopAttr(t, mount, "loop/autoclear"), "the device, and the image's blocks, go with the mount")
	require.NoError(t, os.WriteFile(filepath.Join(mount, "catalog.ducklake"), []byte("x"), 0o600))

	require.NoError(t, loopfs.Remove(image, mount))
	_, ok := loopfs.MountedAt(mount)
	require.False(t, ok)
	require.NoFileExists(t, image)
	require.NoDirExists(t, mount)
	require.NoError(t, loopfs.Remove(image, mount), "removing what is gone is a no-op")
}

// TestLoopfsOnA4096ByteSectorDiskAsRoot: the kernel gives a loop device no direct I/O while its blocks, 512 bytes by
// default, are smaller than the sectors of the disk that holds the image. A kernel before 5.8 then refused the mount,
// and later ones, this VM's 6.1 among them, fell back to buffered I/O.
func TestLoopfsOnA4096ByteSectorDiskAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: run `just test-volumes-root`")
	}
	ctx := context.Background()
	dir := diskOf4096ByteSectors(t)

	image, mount := filepath.Join(dir, "x.img"), filepath.Join(dir, "x")
	t.Cleanup(func() { _ = loopfs.Remove(image, mount) })
	require.NoError(t, loopfs.Create(ctx, image, 512<<20, ""))
	require.NoError(t, loopfs.Mount(image, mount))
	require.Equal(t, "1", loopAttr(t, mount, "loop/dio"), "the loop device writes the image with direct I/O")
	written := []byte(strings.Repeat("catalog", 1<<16))
	require.NoError(t, os.WriteFile(filepath.Join(mount, "catalog.ducklake"), written, 0o600))
	require.NoError(t, loopfs.Unmount(mount))

	require.NoError(t, loopfs.Grow(ctx, image, 600<<20))
	require.NoError(t, loopfs.Mount(image, mount))
	got, err := os.ReadFile(filepath.Join(mount, "catalog.ducklake"))
	require.NoError(t, err)
	require.Equal(t, written, got, "a later mount reads what an earlier one wrote")
	require.NoError(t, loopfs.Remove(image, mount))
}

// TestLoopfsWithSmallBlocksOnA4096ByteSectorDiskAsRoot: mkfs.ext4 gives an image under 512 MiB blocks of 1024 bytes,
// which such a disk cannot take directly: the image mounts all the same, with buffered I/O.
func TestLoopfsWithSmallBlocksOnA4096ByteSectorDiskAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: run `just test-volumes-root`")
	}
	dir := diskOf4096ByteSectors(t)
	image, mount := filepath.Join(dir, "x.img"), filepath.Join(dir, "x")
	t.Cleanup(func() { _ = loopfs.Remove(image, mount) })
	require.NoError(t, loopfs.Create(context.Background(), image, 64<<20, ""))
	require.NoError(t, loopfs.Mount(image, mount))
	require.Equal(t, "0", loopAttr(t, mount, "loop/dio"))
	require.NoError(t, os.WriteFile(filepath.Join(mount, "catalog.ducklake"), []byte("x"), 0o600))
	require.NoError(t, loopfs.Remove(image, mount))
}

// diskOf4096ByteSectors mounts a new ext4 filesystem on a device whose sectors are 4096 bytes and returns its mount
// point.
func diskOf4096ByteSectors(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	disk, mount := filepath.Join(dir, "disk"), filepath.Join(dir, "mnt")
	require.NoError(t, os.WriteFile(disk, nil, 0o600))
	require.NoError(t, os.Truncate(disk, 1<<30))
	require.NoError(t, os.Mkdir(mount, 0o700))
	run := func(name string, args ...string) string {
		t.Helper()
		out, err := exec.Command(name, args...).CombinedOutput()
		require.NoError(t, err, "%s %v: %s", name, args, out)
		return strings.TrimSpace(string(out))
	}
	dev := run("/usr/sbin/losetup", "--find", "--show", "--sector-size", "4096", disk)
	t.Cleanup(func() { run("/usr/sbin/losetup", "--detach", dev) })
	run("/usr/sbin/mkfs.ext4", "-q", dev)
	run("/usr/bin/mount", dev, mount)
	// lazy: after a failed test the image's loop device can still hold the disk, which then goes with that device
	t.Cleanup(func() { run("/usr/bin/umount", "--lazy", mount) })
	return mount
}

// loopAttr reads attribute name of the loop device mounted at dir from sysfs.
func loopAttr(t *testing.T, dir, name string) string {
	t.Helper()
	dev, ok := loopfs.MountedAt(dir)
	require.True(t, ok)
	v, err := os.ReadFile(filepath.Join("/sys/block", filepath.Base(dev), name))
	require.NoError(t, err)
	return strings.TrimSpace(string(v))
}
