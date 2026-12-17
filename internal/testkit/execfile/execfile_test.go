package execfile

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestIssue1624_WriteWaitsForAForkInFlight: an executable is never written while a fork is in flight, so no child holds
// it open for writing when a test runs it. The test holds syscall.ForkLock for writing, as forkExec does, and is not
// parallel, so that no other test of the package forks while it holds the lock.
func TestIssue1624_WriteWaitsForAForkInFlight(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "fake")
	written := make(chan error, 1)
	syscall.ForkLock.Lock()
	go func() { written <- Write(bin, []byte("#!/bin/sh\nexit 0\n"), 0o700) }()
	select {
	case err := <-written:
		syscall.ForkLock.Unlock()
		t.Fatalf("the file was written while a fork was in flight (error: %v)", err)
	case <-time.After(200 * time.Millisecond):
	}
	_, statErr := os.Stat(bin)
	syscall.ForkLock.Unlock()
	require.ErrorIs(t, statErr, os.ErrNotExist, "nothing is written before the fork ends")
	require.NoError(t, <-written)
	info, err := os.Stat(bin)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
}
