//go:build darwin

package bloom

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// userImmutable is UF_IMMUTABLE, the flag chflags uchg sets: macOS then
// refuses to rename the item with EPERM, as privacy protection does.
const userImmutable = 0x2

func TestUninstallNamesLeftoversMacOSRefusedToMove(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("BLOOM_TEST_TRASH_DIR", filepath.Join(home, "trash-stub"))
	appPath := filepath.Join(home, "Applications", "Foo.app")
	writeTestInfoPlist(t, appPath, "com.example.foo", "foo")
	cache := filepath.Join(home, "Library", "Caches", "com.example.foo")
	prefs := filepath.Join(home, "Library", "Preferences", "com.example.foo.plist")
	writeSizedTestFile(t, filepath.Join(cache, "cache.db"), 1)
	writeSizedTestFile(t, prefs, 1)
	if err := syscall.Chflags(cache, userImmutable); err != nil {
		t.Skipf("cannot set the immutable flag here: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Chflags(cache, 0) })

	// The recording runner leaves the flag in place, so the retry is
	// refused as well.
	r := &recordingRunner{outputs: map[string]CommandOutput{}}
	res := UninstallApp(context.Background(), r, AppEntry{Path: appPath, Name: "Foo", BundleID: "com.example.foo"}, false)
	if res.Err != nil {
		t.Fatalf("uninstall error = %v", res.Err)
	}
	if !containsString(res.Failed, cache) || !containsString(res.Denied, cache) {
		t.Fatalf("failed = %#v, denied = %#v; want the flagged cache in both", res.Failed, res.Denied)
	}
	if containsString(res.Denied, prefs) || containsString(res.Failed, prefs) {
		t.Fatalf("the plain preference file should have moved: failed = %#v", res.Failed)
	}
	if !runnerCallContains(r.calls, "/usr/bin/chflags -R nouchg,noschg,nouappnd "+cache) {
		t.Fatalf("outside a container the repairs still run: %#v", r.calls)
	}
	if _, err := os.Stat(filepath.Join(cache, "cache.db")); err != nil {
		t.Fatalf("refused cache should stay in place: %v", err)
	}
}

// A container macOS refuses without Full Disk Access is kept untouched,
// named as refused, and the summary says how to grant the access.
func TestUninstallNamesAContainerMacOSRefusedWithoutFullDiskAccess(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("BLOOM_TEST_TRASH_DIR", filepath.Join(home, "trash-stub"))
	appPath := filepath.Join(home, "Applications", "Foo.app")
	writeTestInfoPlist(t, appPath, "com.example.foo", "foo")
	container := filepath.Join(home, "Library", "Containers", "com.example.foo")
	writeSizedTestFile(t, filepath.Join(container, "Data", "data"), 1)
	// The immutable flag makes macOS refuse the rename with EPERM, as
	// privacy protection does for a container without the grant.
	if err := syscall.Chflags(container, userImmutable); err != nil {
		t.Skipf("cannot set the immutable flag here: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Chflags(container, 0) })
	setFullDiskAccess(t, fullDiskAccessDenied)

	r := &recordingRunner{outputs: map[string]CommandOutput{}}
	res := UninstallApp(context.Background(), r, AppEntry{Path: appPath, Name: "Foo", BundleID: "com.example.foo"}, false)
	if res.Err != nil || !res.AppRemoved {
		t.Fatalf("uninstall error = %v, AppRemoved = %v", res.Err, res.AppRemoved)
	}
	if !containsString(res.Denied, container) {
		t.Fatalf("denied = %#v, failed = %#v; want the container refused", res.Denied, res.Failed)
	}
	for _, call := range r.calls {
		if strings.HasSuffix(call, " "+container) {
			t.Fatalf("Bloom walked the refused container: %q", call)
		}
	}
	var stdout, stderr bytes.Buffer
	app := App{Out: &stdout, Err: &stderr}
	app.printUninstallSummary(BatchSummary{Results: []UninstallResult{res}}, false, false)
	if !strings.Contains(stderr.String(), "! macOS denied access, kept "+container+"\n") ||
		!strings.Contains(stderr.String(), "This terminal lacks Full Disk Access") {
		t.Fatalf("summary should name the refusal and the remedy:\n%s", stderr.String())
	}
}
