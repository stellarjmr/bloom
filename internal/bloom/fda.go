package bloom

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

// fullDiskAccessState is what reading macOS's Full Disk Access folders
// says about the terminal Bloom runs in.
type fullDiskAccessState int

const (
	// fullDiskAccessUnknown means no probe folder could be listed or was
	// refused the way privacy protection refuses. It counts as no grant
	// wherever a read could raise a macOS prompt.
	fullDiskAccessUnknown fullDiskAccessState = iota
	fullDiskAccessGranted
	fullDiskAccessDenied
)

// fullDiskAccessProbe answers for the whole run. The package's tests pin it
// in TestMain, so no test reads the host's protected folders.
var fullDiskAccessProbe = cachedFullDiskAccess

var (
	fullDiskAccessOnce  sync.Once
	fullDiskAccessValue fullDiskAccessState
)

// cachedFullDiskAccess reads the grant once. macOS applies a new grant only
// after the terminal app restarts, so it cannot change during a run.
func cachedFullDiskAccess() fullDiskAccessState {
	fullDiskAccessOnce.Do(func() {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return
		}
		fullDiskAccessValue = readFullDiskAccess(home)
	})
	return fullDiskAccessValue
}

// fullDiskAccessProbeDirs are folders macOS keeps behind Full Disk Access.
// stat succeeds on them without the grant; only listing one proves access.
func fullDiskAccessProbeDirs(home string) []string {
	library := filepath.Join(home, "Library")
	return []string{
		filepath.Join(library, "Mail"),
		filepath.Join(library, "Safari"),
		filepath.Join(library, "Messages"),
		filepath.Join(library, "Cookies"),
	}
}

func readFullDiskAccess(home string) fullDiskAccessState {
	return fullDiskAccessFromProbes(fullDiskAccessProbeDirs(home), listOneEntry)
}

// fullDiskAccessFromProbes lists each probe folder. One listing proves the
// grant. Without the grant privacy protection refuses each probe with
// EPERM, so with no listing any EPERM is a refusal; other errors and
// missing folders prove nothing and leave the grant unknown.
func fullDiskAccessFromProbes(dirs []string, list func(string) error) fullDiskAccessState {
	state := fullDiskAccessUnknown
	for _, dir := range dirs {
		err := list(dir)
		if err == nil {
			return fullDiskAccessGranted
		}
		if errors.Is(err, syscall.EPERM) {
			state = fullDiskAccessDenied
		}
	}
	return state
}

func listOneEntry(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Readdirnames(1); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// readWouldAskForAppData reports whether reading into p may raise macOS's
// "would like to access data from other apps" prompt: p lies inside an
// app's sandbox or group container, and the terminal is not known to have
// Full Disk Access. A read there waits until someone answers the prompt,
// so Bloom leaves such a path unread.
func readWouldAskForAppData(p string) bool {
	return inLibraryFolder(p, "Containers", "Group Containers") && fullDiskAccessProbe() != fullDiskAccessGranted
}

// fullDiskAccessGuardsPath reports whether p lies where macOS keeps
// uninstall leftovers from a terminal without Full Disk Access, whoever
// runs the command: an app's sandbox or group container, its Application
// Scripts, or a cookie file. Only there does the missing grant explain a
// refused move.
func fullDiskAccessGuardsPath(p string) bool {
	return inLibraryFolder(p, "Containers", "Group Containers", "Application Scripts", "Cookies")
}

// inLibraryFolder reports whether p lies below one of the named folders of
// ~/Library, compared without case as APFS does.
func inLibraryFolder(p string, names ...string) bool {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return false
	}
	p = filepath.Clean(p)
	library := filepath.Join(home, "Library")
	for _, name := range names {
		root := filepath.Join(library, name)
		if pathAtOrBelowFold(p, root) && !strings.EqualFold(p, root) {
			return true
		}
	}
	return false
}
