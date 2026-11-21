package bloom

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// setFullDiskAccess answers the Full Disk Access probe with state for one
// test.
func setFullDiskAccess(t *testing.T, state fullDiskAccessState) {
	t.Helper()
	previous := fullDiskAccessProbe
	fullDiskAccessProbe = func() fullDiskAccessState { return state }
	t.Cleanup(func() { fullDiskAccessProbe = previous })
}

func writeSizedTestFile(t *testing.T, path string, size int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFullDiskAccessFromProbes(t *testing.T) {
	eperm := &fs.PathError{Op: "open", Path: "/probe", Err: syscall.EPERM}
	eacces := &fs.PathError{Op: "open", Path: "/probe", Err: syscall.EACCES}
	missing := &fs.PathError{Op: "open", Path: "/probe", Err: syscall.ENOENT}
	for _, tc := range []struct {
		name    string
		results []error
		want    fullDiskAccessState
	}{
		{"one listing proves the grant", []error{eperm, nil, eperm}, fullDiskAccessGranted},
		{"every existing probe refused", []error{eperm, missing, eperm}, fullDiskAccessDenied},
		{"no probe folder", []error{missing, missing}, fullDiskAccessUnknown},
		// A folder its own mode locks says nothing about privacy protection.
		{"ordinary permission error", []error{eacces, missing}, fullDiskAccessUnknown},
		{"refusal beside an ordinary error", []error{eacces, eperm}, fullDiskAccessDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dirs := make([]string, len(tc.results))
			byDir := map[string]error{}
			for i, err := range tc.results {
				dirs[i] = fmt.Sprintf("/probe/%d", i)
				byDir[dirs[i]] = err
			}
			got := fullDiskAccessFromProbes(dirs, func(dir string) error { return byDir[dir] })
			if got != tc.want {
				t.Fatalf("state = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestReadFullDiskAccessListsTheProtectedFolders(t *testing.T) {
	home := t.TempDir()
	if got := readFullDiskAccess(home); got != fullDiskAccessUnknown {
		t.Fatalf("state without probe folders = %v, want unknown", got)
	}
	// A probe that is not a folder proves nothing either way.
	writeSizedTestFile(t, filepath.Join(home, "Library", "Mail"), 1)
	if got := readFullDiskAccess(home); got != fullDiskAccessUnknown {
		t.Fatalf("state with a file probe = %v, want unknown", got)
	}
	// An empty folder that can be listed is a grant.
	if err := os.MkdirAll(filepath.Join(home, "Library", "Cookies"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := readFullDiskAccess(home); got != fullDiskAccessGranted {
		t.Fatalf("state with a listable probe = %v, want granted", got)
	}
}

func TestReadWouldAskForAppDataOnlyInsideContainers(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	library := filepath.Join(home, "Library")
	inside := []string{
		filepath.Join(library, "Containers", "com.example.foo"),
		filepath.Join(library, "Containers", "com.example.foo", "Data", "Library"),
		filepath.Join(library, "Group Containers", "TEAMID.com.example.foo"),
		// APFS folds case, so this spelling reads the same container.
		filepath.Join(home, "library", "containers", "com.example.foo"),
	}
	outside := []string{
		filepath.Join(library, "Containers"),
		filepath.Join(library, "Group Containers"),
		filepath.Join(library, "Caches", "com.example.foo"),
		filepath.Join(library, "Application Support", "Containers", "com.example.foo"),
		filepath.Join(library, "ContainersBackup", "com.example.foo"),
	}
	for _, state := range []fullDiskAccessState{fullDiskAccessDenied, fullDiskAccessUnknown} {
		setFullDiskAccess(t, state)
		for _, p := range inside {
			if !readWouldAskForAppData(p) {
				t.Fatalf("grant %v: %s should count as another app's data", state, p)
			}
		}
		for _, p := range outside {
			if readWouldAskForAppData(p) {
				t.Fatalf("grant %v: %s should not count as another app's data", state, p)
			}
		}
	}
	setFullDiskAccess(t, fullDiskAccessGranted)
	for _, p := range inside {
		if readWouldAskForAppData(p) {
			t.Fatalf("with Full Disk Access %s needs no prompt", p)
		}
	}
}

func TestUninstallLeavesContainersUnmeasuredWithoutFullDiskAccess(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("BLOOM_TEST_TRASH_DIR", filepath.Join(home, "trash-stub"))
	appPath := filepath.Join(home, "Applications", "Foo.app")
	writeTestInfoPlist(t, appPath, "com.example.foo", "foo")
	container := filepath.Join(home, "Library", "Containers", "com.example.foo")
	groupContainer := filepath.Join(home, "Library", "Group Containers", "TEAMID.com.example.foo")
	cache := filepath.Join(home, "Library", "Caches", "com.example.foo")
	writeSizedTestFile(t, filepath.Join(container, "Data", "big.bin"), 256*1024)
	writeSizedTestFile(t, filepath.Join(groupContainer, "shared.bin"), 128*1024)
	writeSizedTestFile(t, filepath.Join(cache, "cache.db"), 64*1024)
	app := AppEntry{Path: appPath, Name: "Foo", BundleID: "com.example.foo"}

	setFullDiskAccess(t, fullDiskAccessGranted)
	measured := UninstallApp(context.Background(), pathRunner{}, app, true)
	setFullDiskAccess(t, fullDiskAccessDenied)
	plan := UninstallApp(context.Background(), pathRunner{}, app, true)
	if measured.Err != nil || plan.Err != nil {
		t.Fatalf("plan errors = %v, %v", measured.Err, plan.Err)
	}
	for _, p := range []string{container, groupContainer, cache} {
		if !containsString(plan.Files, p) {
			t.Fatalf("plan without Full Disk Access should still list %s: %#v", p, plan.Files)
		}
	}
	containerKB, err := pathSizeKB(context.Background(), OSRunner{}, container)
	if err != nil {
		t.Fatal(err)
	}
	groupKB, err := pathSizeKB(context.Background(), OSRunner{}, groupContainer)
	if err != nil {
		t.Fatal(err)
	}
	if containerKB <= 0 || groupKB <= 0 {
		t.Fatalf("container sizes = %d, %d; want positive", containerKB, groupKB)
	}
	if got, want := plan.RemovedKB, measured.RemovedKB-containerKB-groupKB; got != want {
		t.Fatalf("total without Full Disk Access = %d KB, want %d KB without the containers", got, want)
	}

	res := UninstallApp(context.Background(), pathRunner{}, app, false)
	if res.Err != nil {
		t.Fatalf("uninstall error = %v", res.Err)
	}
	if res.RemovedKB != plan.RemovedKB {
		t.Fatalf("removed = %d KB, want the planned %d KB", res.RemovedKB, plan.RemovedKB)
	}
	sizes := map[string]int64{}
	for _, moved := range res.Moved {
		sizes[moved.Path] = moved.SizeKB
	}
	for _, p := range []string{container, groupContainer} {
		if size, ok := sizes[p]; !ok || size != unmeasuredSizeKB {
			t.Fatalf("moved %s with size %d (listed %v), want it unmeasured", p, size, ok)
		}
	}
	if sizes[cache] <= 0 {
		t.Fatalf("cache size = %d, want it measured", sizes[cache])
	}
	logUninstallResult(res)
	logData, err := os.ReadFile(bloomLogFile(home, "uninstall.log"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logData), "\tFoo\tmoved\tok\tunknown\t"+container+"\n") {
		t.Fatalf("log should record the unmeasured container with an unknown size: %q", logData)
	}
}

func TestStubbornTrashMoveSkipsTreeRepairsInContainersWithoutFullDiskAccess(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	// A Trash that is a file fails every move, so the repairs would run.
	trashFile := filepath.Join(home, "not-a-trash-dir")
	writeSizedTestFile(t, trashFile, 1)
	t.Setenv("BLOOM_TEST_TRASH_DIR", trashFile)
	container := filepath.Join(home, "Library", "Containers", "com.example.foo")
	groupContainer := filepath.Join(home, "Library", "Group Containers", "TEAMID.com.example.foo")
	cache := filepath.Join(home, "Library", "Caches", "com.example.foo")
	for _, p := range []string{container, groupContainer, cache} {
		writeSizedTestFile(t, filepath.Join(p, "data"), 1)
	}

	repaired := func(r *recordingRunner, p string) bool {
		return runnerCallContains(r.calls, "/usr/bin/chflags -R nouchg,noschg,nouappnd "+p) ||
			runnerCallContains(r.calls, "/bin/chmod -R u+w "+p)
	}
	for _, tc := range []struct {
		state      fullDiskAccessState
		path       string
		wantRepair bool
	}{
		{fullDiskAccessDenied, container, false},
		{fullDiskAccessUnknown, groupContainer, false},
		{fullDiskAccessDenied, cache, true},
		{fullDiskAccessGranted, container, true},
	} {
		setFullDiskAccess(t, tc.state)
		r := &recordingRunner{outputs: map[string]CommandOutput{}}
		if err := movePathToTrashStubborn(context.Background(), r, tc.path); err == nil {
			t.Fatalf("move of %s succeeded into a file Trash", tc.path)
		}
		if got := repaired(r, tc.path); got != tc.wantRepair {
			t.Fatalf("grant %v, %s: repairs ran = %v, want %v (calls %#v)", tc.state, tc.path, got, tc.wantRepair, r.calls)
		}
		if _, err := os.Stat(tc.path); err != nil {
			t.Fatalf("%s should stay after the failed move: %v", tc.path, err)
		}
	}
}

func TestUninstallKeepsAContainerItCouldNotMoveWithoutFullDiskAccess(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the folder permission that fails the move")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("BLOOM_TEST_TRASH_DIR", filepath.Join(home, "trash-stub"))
	appPath := filepath.Join(home, "Applications", "Foo.app")
	writeTestInfoPlist(t, appPath, "com.example.foo", "foo")
	container := filepath.Join(home, "Library", "Containers", "com.example.foo")
	writeSizedTestFile(t, filepath.Join(container, "Data", "data"), 1)
	// A locked parent fails the move the way a privacy refusal does.
	containers := filepath.Dir(container)
	if err := os.Chmod(containers, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(containers, 0o755) })
	setFullDiskAccess(t, fullDiskAccessDenied)

	r := &processRunner{}
	res := UninstallApp(context.Background(), r, AppEntry{Path: appPath, Name: "Foo", BundleID: "com.example.foo"}, false)
	if res.Err != nil {
		t.Fatalf("uninstall error = %v", res.Err)
	}
	if !res.AppRemoved || !containsString(res.Failed, container) {
		t.Fatalf("AppRemoved = %v, failed = %#v; want the app moved and the container kept", res.AppRemoved, res.Failed)
	}
	for _, call := range r.calls {
		if strings.HasSuffix(call, " "+container) && (strings.HasPrefix(call, "/usr/bin/chflags ") || strings.HasPrefix(call, "/bin/chmod ")) {
			t.Fatalf("Bloom walked the container without Full Disk Access: %q", call)
		}
	}
	if _, err := os.Stat(filepath.Join(container, "Data", "data")); err != nil {
		t.Fatalf("container should stay in place: %v", err)
	}
}
