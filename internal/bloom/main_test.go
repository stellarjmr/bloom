package bloom

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestMain points the package at an empty Caskroom, so no test reads the
// host's install receipts, which would decide what a cask's zap reaches.
// It also answers the Full Disk Access probe as granted, so no test reads
// the host's protected folders or depends on the terminal's grant; a test
// of the missing grant sets the probe itself.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "bloom-test-caskroom-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	caskroomDirs = []string{filepath.Join(dir, "Caskroom")}
	fullDiskAccessProbe = func() fullDiskAccessState { return fullDiskAccessGranted }
	homebrewDownloadSetting = func(string) string { return "" }
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
