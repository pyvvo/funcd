// Package execfile writes an executable that a test then runs (#1624). Go's forkExec holds syscall.ForkLock for
// writing while it forks, on Linux until the child has exec'd, and a child forked while the file is open for writing
// holds it open until then: running the file in that window fails with text file busy (ETXTBSY, golang/go#22315). A
// parallel test that writes a fake binary while its neighbours fork processes therefore writes it with Write.
package execfile

import (
	"os"
	"syscall"
)

// Write writes data to path with perm, as os.WriteFile does, holding syscall.ForkLock for reading so that no fork is in
// flight while the file is open for writing.
func Write(path string, data []byte, perm os.FileMode) error {
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	return os.WriteFile(path, data, perm)
}
