package bloom

import (
	"bytes"
	"context"
	"errors"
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

func TestTrashMoveRefusedByMacOS(t *testing.T) {
	refused := &os.LinkError{Op: "rename", Old: "/src", New: "/dst", Err: syscall.EPERM}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"refused rename", refused, true},
		{"refused rename behind the Trash wrappers", fmt.Errorf("could not move to Trash: %w", fmt.Errorf("Trash unavailable: %w", refused)), true},
		{"unwritable folder", &os.LinkError{Op: "rename", Old: "/src", New: "/dst", Err: syscall.EACCES}, false},
		{"broken Trash folder", fmt.Errorf("Trash unavailable: %w", &fs.PathError{Op: "mkdir", Path: "/home/.Trash", Err: syscall.EPERM}), false},
		{"no cause", errors.New("could not move to Trash"), false},
		{"no error", nil, false},
	} {
		if got := trashMoveRefusedByMacOS(tc.err); got != tc.want {
			t.Fatalf("%s: refused = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestUninstallSummaryNamesWhatMacOSKept(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	library := filepath.Join(home, "Library")
	container := filepath.Join(library, "Containers", "com.example.foo")
	groupContainer := filepath.Join(library, "Group Containers", "TEAMID.com.example.bar")
	unwritable := filepath.Join(library, "Caches", "com.example.foo")
	flagged := filepath.Join(library, "Caches", "com.example.bar")
	summary := BatchSummary{Results: []UninstallResult{
		{App: AppEntry{Name: "Foo"}, Files: []string{"/Applications/Foo.app"}, Failed: []string{container, unwritable}, Denied: []string{container}},
		{App: AppEntry{Name: "Bar"}, Files: []string{"/Applications/Bar.app"}, Failed: []string{groupContainer, flagged}, Denied: []string{groupContainer, flagged}},
	}}
	const remedy = "This terminal lacks Full Disk Access"
	render := func(summary BatchSummary) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		app := App{Out: &stdout, Err: &stderr}
		processed, failures := app.printUninstallSummary(summary, false, false)
		if processed != len(summary.Results) || failures != 0 {
			t.Fatalf("processed, failures = %d, %d; want %d, 0", processed, failures, len(summary.Results))
		}
		return stderr.String()
	}
	for _, tc := range []struct {
		state      fullDiskAccessState
		wantRemedy bool
	}{
		{fullDiskAccessDenied, true},
		{fullDiskAccessGranted, false},
		{fullDiskAccessUnknown, false},
	} {
		setFullDiskAccess(t, tc.state)
		errText := render(summary)
		for _, want := range []string{
			"! macOS denied access, kept " + container + "\n",
			"! macOS denied access, kept " + groupContainer + "\n",
			"! macOS denied access, kept " + flagged + "\n",
			"! could not move to Trash " + unwritable + "\n",
		} {
			if !strings.Contains(errText, want) {
				t.Fatalf("grant %v: stderr missing %q:\n%s", tc.state, want, errText)
			}
		}
		for _, refused := range []string{container, groupContainer, flagged} {
			if strings.Contains(errText, "could not move to Trash "+refused+"\n") {
				t.Fatalf("grant %v: %s is reported twice:\n%s", tc.state, refused, errText)
			}
		}
		if got := strings.Count(errText, remedy); got != map[bool]int{true: 1, false: 0}[tc.wantRemedy] {
			t.Fatalf("grant %v: remedy printed %d times:\n%s", tc.state, got, errText)
		}
	}

	// Outside the folders the grant guards, a refusal comes from a system
	// flag or SIP, and an ordinary failure needs no grant either.
	setFullDiskAccess(t, fullDiskAccessDenied)
	if errText := render(BatchSummary{Results: []UninstallResult{
		{App: AppEntry{Name: "Bar"}, Files: []string{"/Applications/Bar.app"}, Failed: []string{flagged, unwritable}, Denied: []string{flagged}},
	}}); strings.Contains(errText, remedy) {
		t.Fatalf("remedy printed for refusals the grant does not explain:\n%s", errText)
	}
}

func TestFullDiskAccessGuardsOnlyItsFolders(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	library := filepath.Join(home, "Library")
	for _, p := range []string{
		filepath.Join(library, "Containers", "com.example.foo"),
		filepath.Join(library, "Group Containers", "TEAMID.com.example.foo"),
		filepath.Join(library, "Application Scripts", "com.example.foo"),
		filepath.Join(library, "Cookies", "com.example.foo.binarycookies"),
	} {
		if !fullDiskAccessGuardsPath(p) {
			t.Fatalf("%s should count as guarded by Full Disk Access", p)
		}
	}
	for _, p := range []string{
		filepath.Join(library, "Cookies"),
		filepath.Join(library, "Caches", "com.example.foo"),
		filepath.Join(library, "Application Support", "com.example.foo"),
		filepath.Join(library, "Preferences", "com.example.foo.plist"),
	} {
		if fullDiskAccessGuardsPath(p) {
			t.Fatalf("%s should not count as guarded by Full Disk Access", p)
		}
	}
}

// The stubborn mover hands its last rename error back on both ways out,
// so an unwritable folder is never read as macOS's refusal.
func TestStubbornTrashMoveKeepsTheRenameError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the folder permission that fails the move")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("BLOOM_TEST_TRASH_DIR", filepath.Join(home, "trash-stub"))
	setFullDiskAccess(t, fullDiskAccessDenied)
	for _, p := range []string{
		// Without the grant a container returns before the repairs.
		filepath.Join(home, "Library", "Containers", "com.example.foo"),
		filepath.Join(home, "Library", "Caches", "com.example.foo"),
	} {
		writeSizedTestFile(t, filepath.Join(p, "data"), 1)
		parent := filepath.Dir(p)
		if err := os.Chmod(parent, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })
		err := movePathToTrashStubborn(context.Background(), &recordingRunner{outputs: map[string]CommandOutput{}}, p)
		if !errors.Is(err, syscall.EACCES) {
			t.Fatalf("move of %s: error = %v, want the rename's EACCES", p, err)
		}
		if trashMoveRefusedByMacOS(err) {
			t.Fatalf("move of %s: an unwritable folder read as macOS's refusal", p)
		}
	}
}
