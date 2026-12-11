package bloom

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseYaziPackages(t *testing.T) {
	got := parseYaziPackages(`
Plugins:
  foo/bar (abc123)
  baz (def456)
Flavors:
  theme (zzz)
`)
	want := map[string]string{
		"foo/bar": "abc123",
		"baz":     "def456",
		"theme":   "zzz",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestParseNPMGlobals(t *testing.T) {
	got := parseNPMGlobals(`{
  "dependencies": {
    "npm": { "version": "11.13.0" },
    "@scope/tool": { "version": "1.2.3" }
  }
}`)
	want := map[string]string{
		"npm":         "11.13.0",
		"@scope/tool": "1.2.3",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestParseNPMOutdated(t *testing.T) {
	got, err := parseNPMOutdated(`{
  "@scope/tool": { "current": "1.0.0", "wanted": "1.1.0", "latest": "1.1.0" },
  "npm": { "current": "10.0.0", "wanted": "11.0.0", "latest": "11.0.0" }
}`)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"@scope/tool", "npm"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestDiffVersionMap(t *testing.T) {
	before := map[string]string{"a": "1", "b": "1"}
	after := map[string]string{"a": "2", "b": "1", "c": "1"}
	got := diffVersionMap(before, after)
	want := []string{"a", "c"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestFilterNamesIncludeExclude(t *testing.T) {
	values := []string{"a", "b", "c"}
	cfg := TaskConfig{Include: []string{"c", "a", "missing"}, Exclude: []string{"a"}}
	got := filterNames(values, cfg)
	want := []string{"c"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestProgressBarNoColor(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Color = false
	cfg.ProgressWidth = 8
	bar := NewProgress(nil, cfg).Bar(1, 4)
	want := "[━╸──────]  25%"
	if bar != want {
		t.Fatalf("bar = %q, want %q", bar, want)
	}
}

func TestProgressRenderStartDoesNotDuplicateNonTerminalOutput(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Color = false
	cfg.ProgressWidth = 8
	var out bytes.Buffer
	progress := NewProgress(&out, cfg)

	progress.RenderStart(0, 1, TaskResult{Name: "npm", Status: StatusRunning})
	progress.Render(1, 1, TaskResult{Name: "npm", Status: StatusDryRun, Message: "1 package"})

	got := strings.TrimSpace(out.String())
	want := "[━━━━━━━━] 100% … npm 1 package"
	if got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
}

func TestProgressDisablesColorForNonTerminalOutput(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	cfg := DefaultConfig()
	var out bytes.Buffer

	NewProgress(&out, cfg).Render(1, 1, TaskResult{Name: "npm", Status: StatusOK})

	if strings.Contains(out.String(), "\033[") {
		t.Fatalf("redirected progress output contains ANSI escapes: %q", out.String())
	}
}

func TestProgressDisablesColorForDumbTerminal(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "dumb")
	cfg := DefaultConfig()
	progress := NewProgress(os.Stdout, cfg)

	if progress.cfg.Color {
		t.Fatal("TERM=dumb left progress color enabled")
	}
}

func TestProgressRunningMarkerUsesSpinnerFrame(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Color = false
	cfg.ProgressWidth = 8
	var out bytes.Buffer
	NewProgress(&out, cfg).Render(0, 1, TaskResult{Name: "npm", Status: StatusRunning})

	got := strings.TrimSpace(out.String())
	want := "[────────]   0% ⠋ npm"
	if got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
}

func TestSummaryLinesDoNotUseIconPrefix(t *testing.T) {
	got := summaryLines([]string{"npm", "@scope/tool"})
	want := []string{"npm", "@scope/tool"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestProgressMarkersUsePortableSymbols(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Color = false
	cfg.ProgressWidth = 8
	cases := []struct {
		name string
		res  TaskResult
		want string
	}{
		{name: "ok", res: TaskResult{Name: "brew", Status: StatusOK}, want: "[━━━━━━━━] 100% ✓ brew"},
		{name: "skipped", res: TaskResult{Name: "brew", Status: StatusSkipped}, want: "[━━━━━━━━] 100% · brew"},
		{name: "dry-run", res: TaskResult{Name: "brew", Status: StatusDryRun}, want: "[━━━━━━━━] 100% … brew"},
		{name: "failed", res: TaskResult{Name: "brew", Err: errNotFound}, want: "[━━━━━━━━] 100% ✗ brew"},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			NewProgress(&out, cfg).Render(1, 1, tt.res)
			got := strings.TrimSpace(out.String())
			if got != tt.want {
				t.Fatalf("output = %q, want %q", got, tt.want)
			}
		})
	}
}

type recordingRunner struct {
	paths   map[string]bool
	outputs map[string]CommandOutput
	calls   []string
}

func (r *recordingRunner) LookPath(file string) (string, error) {
	if r.paths[file] {
		return "/bin/" + file, nil
	}
	return "", errNotFound
}

func (r *recordingRunner) Run(_ context.Context, name string, args ...string) CommandOutput {
	call := strings.Join(append([]string{name}, args...), " ")
	r.calls = append(r.calls, call)
	return r.outputs[call]
}

type sequenceRunner struct {
	paths   map[string]bool
	outputs map[string][]CommandOutput
	calls   []string
}

func (r *sequenceRunner) LookPath(file string) (string, error) {
	if r.paths[file] {
		return "/bin/" + file, nil
	}
	return "", errNotFound
}

func (r *sequenceRunner) Run(_ context.Context, name string, args ...string) CommandOutput {
	call := strings.Join(append([]string{name}, args...), " ")
	r.calls = append(r.calls, call)
	seq := r.outputs[call]
	if len(seq) == 0 {
		return CommandOutput{}
	}
	out := seq[0]
	r.outputs[call] = seq[1:]
	return out
}

var errNotFound = &runnerError{"not found"}

type runnerError struct {
	msg string
}

func (e *runnerError) Error() string {
	return e.msg
}

func TestNvimLuaErrorRequiresSentinel(t *testing.T) {
	if err := nvimLuaError(CommandOutput{Stdout: "MASON_DONE\n"}, "mason update", "MASON_DONE"); err != nil {
		t.Fatalf("sentinel present should pass, got %v", err)
	}
	if err := nvimLuaError(CommandOutput{Stdout: "LAZY_MISSING\n"}, "lazy.nvim sync", "LAZY_DONE", "LAZY_MISSING"); err != nil {
		t.Fatalf("alternate marker should pass, got %v", err)
	}
	err := nvimLuaError(CommandOutput{Stderr: "E5108: Error executing lua: boom\n"}, "mason update", "MASON_DONE")
	if err == nil {
		t.Fatal("missing sentinel must fail even with exit code 0")
	}
	if !strings.Contains(err.Error(), "boom") {
		t.Fatalf("error should carry the nvim output, got %v", err)
	}
	if err := nvimLuaError(CommandOutput{Err: errNotFound}, "mason update", "MASON_DONE"); err == nil {
		t.Fatal("non-zero exit must fail")
	}
}

type nvimStubRunner struct {
	output CommandOutput
}

func (r *nvimStubRunner) LookPath(file string) (string, error) {
	if file == "nvim" {
		return "/bin/nvim", nil
	}
	return "", errNotFound
}

func (r *nvimStubRunner) Run(_ context.Context, name string, _ ...string) CommandOutput {
	if name == "nvim" {
		return r.output
	}
	return CommandOutput{Err: errNotFound}
}

func TestRemovePackagesMasonFailsWithoutSentinel(t *testing.T) {
	refs := []PackageRef{{Task: "mason", Name: "lua-language-server"}}

	failedRun := &nvimStubRunner{output: CommandOutput{Stderr: "E5108: Error executing lua: lua-language-server: not found\n"}}
	results := RemovePackages(context.Background(), failedRun, refs, false)
	if results[0].Err == nil {
		t.Fatal("mason removal without sentinel must report an error")
	}

	okRun := &nvimStubRunner{output: CommandOutput{Stdout: "MASON_REMOVED:lua-language-server\nMASON_DONE\n"}}
	results = RemovePackages(context.Background(), okRun, refs, false)
	if results[0].Err != nil {
		t.Fatalf("successful mason removal reported error: %v", results[0].Err)
	}
}

func TestRunBrewFormulaeForceRefreshesMetadataBeforeOutdated(t *testing.T) {
	r := &recordingRunner{
		paths: map[string]bool{"brew": true},
		outputs: map[string]CommandOutput{
			"brew update --force":                {},
			"brew outdated --quiet --formula":    {Stdout: "bloom\n"},
			"brew list --formula --full-name":    {Stdout: "stellarjmr/tool/bloom\n"},
			"brew upgrade stellarjmr/tool/bloom": {},
		},
	}

	res := runBrewFormulae(context.Background(), r, UpdateOptions{Config: DefaultConfig()})
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	want := []string{
		"brew update --force",
		"brew outdated --quiet --formula",
		"brew list --formula --full-name",
		"brew upgrade stellarjmr/tool/bloom",
	}
	if !reflect.DeepEqual(r.calls, want) {
		t.Fatalf("calls = %#v, want %#v", r.calls, want)
	}
}

func TestRunBrewFormulaeAndCasksShareMetadataUpdate(t *testing.T) {
	r := &recordingRunner{
		paths: map[string]bool{"brew": true},
		outputs: map[string]CommandOutput{
			"brew update --force":                   {},
			"brew outdated --quiet --formula":       {Stdout: "bloom\n"},
			"brew list --formula --full-name":       {Stdout: "stellarjmr/tool/bloom\n"},
			"brew upgrade stellarjmr/tool/bloom":    {},
			"brew outdated --quiet --cask --greedy": {Stdout: "iterm2\n"},
			"brew upgrade --cask --greedy iterm2":   {},
		},
	}
	metadataUpdated := false
	opts := UpdateOptions{Config: DefaultConfig(), HomebrewMetadataUpdated: &metadataUpdated}

	brew := runBrewFormulae(context.Background(), r, opts)
	if brew.Err != nil {
		t.Fatal(brew.Err)
	}
	cask := runBrewCasks(context.Background(), r, opts)
	if cask.Err != nil {
		t.Fatal(cask.Err)
	}

	want := []string{
		"brew update --force",
		"brew outdated --quiet --formula",
		"brew list --formula --full-name",
		"brew upgrade stellarjmr/tool/bloom",
		"brew outdated --quiet --cask --greedy",
		"brew info --json=v2 --cask iterm2",
		"brew upgrade --cask --greedy iterm2",
	}
	if !reflect.DeepEqual(r.calls, want) {
		t.Fatalf("calls = %#v, want %#v", r.calls, want)
	}
	if !metadataUpdated {
		t.Fatal("metadata update state was not recorded")
	}
}

func TestRunHomebrewUpdateRetriesBusyLock(t *testing.T) {
	oldDelay := homebrewUpdateLockRetryDelay
	oldRetries := homebrewUpdateLockMaxRetries
	homebrewUpdateLockRetryDelay = 0
	homebrewUpdateLockMaxRetries = 1
	t.Cleanup(func() {
		homebrewUpdateLockRetryDelay = oldDelay
		homebrewUpdateLockMaxRetries = oldRetries
	})
	r := &sequenceRunner{
		paths: map[string]bool{"brew": true},
		outputs: map[string][]CommandOutput{
			"brew update --force": {
				{Err: errors.New("exit status 1"), Stderr: "lockf: 200: already locked\nError: Another `brew update` process is already running."},
				{},
			},
		},
	}

	out := runHomebrewUpdate(context.Background(), r)
	if out.Err != nil {
		t.Fatalf("runHomebrewUpdate returned error after retry: %v", out.Err)
	}
	want := []string{"brew update --force", "brew update --force"}
	if !reflect.DeepEqual(r.calls, want) {
		t.Fatalf("calls = %#v, want %#v", r.calls, want)
	}
}

func TestRunBrewFormulaeDryRunDoesNotUpdateMetadata(t *testing.T) {
	r := &recordingRunner{
		paths: map[string]bool{"brew": true},
		outputs: map[string]CommandOutput{
			"brew outdated --quiet --formula": {Stdout: "bloom\n"},
			"brew list --formula --full-name": {Stdout: "stellarjmr/tool/bloom\n"},
		},
	}

	res := runBrewFormulae(context.Background(), r, UpdateOptions{DryRun: true, Config: DefaultConfig()})
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	want := []string{
		"brew outdated --quiet --formula",
		"brew list --formula --full-name",
	}
	if !reflect.DeepEqual(r.calls, want) {
		t.Fatalf("calls = %#v, want %#v", r.calls, want)
	}
}

func TestCheckUpdatesUsesOfficialCheckCommands(t *testing.T) {
	r := &recordingRunner{
		paths: map[string]bool{"brew": true, "npm": true},
		outputs: map[string]CommandOutput{
			"brew update --force":                   {},
			"brew outdated --quiet --formula":       {Stdout: "bloom\n"},
			"brew list --formula --full-name":       {Stdout: "stellarjmr/tool/bloom\n"},
			"brew outdated --quiet --cask --greedy": {Stdout: "iterm2\n"},
			"npm outdated -g --json --depth=0":      {Stdout: `{"npm":{"current":"1.0.0","wanted":"1.1.0","latest":"1.1.0"}}`},
		},
	}

	got, err := CheckUpdates(context.Background(), r, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	wantItems := []UpdateItem{
		{Task: "brew", Name: "stellarjmr/tool/bloom"},
		{Task: "cask", Name: "iterm2"},
		{Task: "npm", Name: "npm"},
	}
	if !reflect.DeepEqual(got, wantItems) {
		t.Fatalf("items = %#v, want %#v", got, wantItems)
	}

	wantCalls := []string{
		"brew update --force",
		"brew outdated --quiet --formula",
		"brew list --formula --full-name",
		"brew outdated --quiet --cask --greedy",
		"npm outdated -g --json --depth=0",
	}
	if !reflect.DeepEqual(r.calls, wantCalls) {
		t.Fatalf("calls = %#v, want %#v", r.calls, wantCalls)
	}
}

func TestRunBrewCasksUsesOfficialHomebrewCommands(t *testing.T) {
	const iterm2URL = "https://iterm2.com/downloads/stable/iTerm2-3_6_6.zip"
	r := &recordingRunner{
		paths: map[string]bool{"brew": true},
		outputs: map[string]CommandOutput{
			"brew update --force":                   {},
			"brew outdated --quiet --cask --greedy": {Stdout: "iterm2\n"},
			"brew info --json=v2 --cask iterm2":     {Stdout: `{"casks":[{"token":"iterm2","full_token":"iterm2","url":"` + iterm2URL + `"}]}`},
			caskProbeCall(iterm2URL):                {Stdout: "0 0 200 0.040000 0.090000 ip=203.0.113.7\n"},
			"brew upgrade --cask --greedy iterm2":   {},
		},
	}

	res := runBrewCasks(context.Background(), r, UpdateOptions{Config: DefaultConfig()})
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	if res.Output != "" {
		t.Fatalf("output = %q, want no note", res.Output)
	}
	want := []string{
		"brew update --force",
		"brew outdated --quiet --cask --greedy",
		"brew info --json=v2 --cask iterm2",
		caskProbeCall(iterm2URL),
		"brew upgrade --cask --greedy iterm2",
	}
	if !reflect.DeepEqual(r.calls, want) {
		t.Fatalf("calls = %#v, want %#v", r.calls, want)
	}
}

func TestRunAmpUsesOfficialUpdateCommand(t *testing.T) {
	r := &recordingRunner{
		paths: map[string]bool{"amp": true},
		outputs: map[string]CommandOutput{
			"amp --version": {Stdout: "1.0.0\n"},
			"amp update":    {},
		},
	}

	res := runAmp(context.Background(), r, UpdateOptions{Config: DefaultConfig()})
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	want := []string{
		"amp --version",
		"amp update",
		"amp --version",
	}
	if !reflect.DeepEqual(r.calls, want) {
		t.Fatalf("calls = %#v, want %#v", r.calls, want)
	}
}

func TestRunYaziUpdatesAllPackagesByDefault(t *testing.T) {
	r := &recordingRunner{
		paths: map[string]bool{"ya": true},
		outputs: map[string]CommandOutput{
			"ya pkg list":    {Stdout: "Plugins:\n  foo/bar (abc123)\nFlavors:\n  foo/theme (def456)\n"},
			"ya pkg upgrade": {},
		},
	}

	res := runYazi(context.Background(), r, UpdateOptions{Config: DefaultConfig()})
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	want := []string{
		"ya pkg list",
		"ya pkg upgrade",
		"ya pkg list",
	}
	if !reflect.DeepEqual(r.calls, want) {
		t.Fatalf("calls = %#v, want %#v", r.calls, want)
	}
}

func TestRunYaziPassesPackageIDsWhenFiltered(t *testing.T) {
	r := &recordingRunner{
		paths: map[string]bool{"ya": true},
		outputs: map[string]CommandOutput{
			"ya pkg list":              {Stdout: "Plugins:\n  foo/bar (abc123)\nFlavors:\n  foo/theme (def456)\n"},
			"ya pkg upgrade foo/theme": {},
		},
	}
	cfg := DefaultConfig()
	taskCfg := cfg.Tasks["yazi"]
	taskCfg.Include = []string{"foo/theme"}
	cfg.Tasks["yazi"] = taskCfg

	res := runYazi(context.Background(), r, UpdateOptions{Config: cfg})
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	want := []string{
		"ya pkg list",
		"ya pkg upgrade foo/theme",
		"ya pkg list",
	}
	if !reflect.DeepEqual(r.calls, want) {
		t.Fatalf("calls = %#v, want %#v", r.calls, want)
	}
}

func TestRemovePackagesUsesOfficialPackageManagerCommands(t *testing.T) {
	r := &recordingRunner{
		paths: map[string]bool{"brew": true, "ya": true, "npm": true},
		outputs: map[string]CommandOutput{
			"brew uninstall ripgrep":       {},
			"ya pkg delete foo/bar":        {},
			"npm uninstall -g @scope/tool": {},
		},
	}
	refs := []PackageRef{
		{Task: "brew", Name: "ripgrep"},
		{Task: "yazi", Name: "foo/bar"},
		{Task: "npm", Name: "@scope/tool"},
	}

	results := RemovePackages(context.Background(), r, refs, false)
	for _, res := range results {
		if res.Err != nil {
			t.Fatalf("%s:%s failed: %v", res.Package.Task, res.Package.Name, res.Err)
		}
	}
	want := []string{
		"brew uninstall ripgrep",
		"ya pkg delete foo/bar",
		"npm uninstall -g @scope/tool",
	}
	if !reflect.DeepEqual(r.calls, want) {
		t.Fatalf("calls = %#v, want %#v", r.calls, want)
	}
}

func TestRunNPMUsesOfficialGlobalUpdateCommand(t *testing.T) {
	r := &recordingRunner{
		paths: map[string]bool{"npm": true},
		outputs: map[string]CommandOutput{
			"npm list -g --depth=0 --json": {Stdout: `{"dependencies":{"npm":{"version":"1.0.0"}}}`},
			"npm update -g":                {},
		},
	}

	res := runNPM(context.Background(), r, UpdateOptions{Config: DefaultConfig()})
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	want := []string{
		"npm list -g --depth=0 --json",
		"npm update -g",
		"npm list -g --depth=0 --json",
	}
	if !reflect.DeepEqual(r.calls, want) {
		t.Fatalf("calls = %#v, want %#v", r.calls, want)
	}
}

type claudeRunner struct {
	*sequenceRunner
	path string
}

func (r *claudeRunner) LookPath(file string) (string, error) {
	if file == "claude" && r.path != "" {
		return r.path, nil
	}
	return "", errNotFound
}

func newClaudeRunner(path string) *claudeRunner {
	return &claudeRunner{
		path: path,
		sequenceRunner: &sequenceRunner{outputs: map[string][]CommandOutput{
			"claude --version": {{Stdout: "2.1.0 (Claude Code)\n"}, {Stdout: "2.1.1 (Claude Code)\n"}},
			"claude update":    {{Stdout: "Successfully updated from 2.1.0 to version 2.1.1\n"}},
		}},
	}
}

func linkTestExecutable(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

// nativeClaudeHome lays out Claude Code's native installer: a launcher in
// ~/.local/bin linked to a version file in ~/.local/share/claude/versions.
func nativeClaudeHome(t *testing.T) (home, launcher string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", "")
	version := filepath.Join(home, ".local", "share", "claude", "versions", "2.1.0")
	writeTestExecutable(t, version)
	launcher = filepath.Join(home, ".local", "bin", "claude")
	linkTestExecutable(t, version, launcher)
	return home, launcher
}

func TestRunClaudeUpdatesNativeInstall(t *testing.T) {
	_, launcher := nativeClaudeHome(t)
	r := newClaudeRunner(launcher)

	res := runClaude(context.Background(), r, UpdateOptions{Config: DefaultConfig()})
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	want := []string{"claude --version", "claude update", "claude --version"}
	if !reflect.DeepEqual(r.calls, want) {
		t.Fatalf("calls = %#v, want %#v", r.calls, want)
	}
	if res.Status != StatusOK || res.Message != "changed" || !reflect.DeepEqual(res.Summary, []string{"claude"}) {
		t.Fatalf("result = %#v, want a changed claude summary", res)
	}
}

func TestRunClaudeReportsNoChangeWhenAlreadyCurrent(t *testing.T) {
	_, launcher := nativeClaudeHome(t)
	r := newClaudeRunner(launcher)
	r.outputs["claude --version"] = []CommandOutput{{Stdout: "2.1.0 (Claude Code)\n"}, {Stdout: "2.1.0 (Claude Code)\n"}}
	r.outputs["claude update"] = []CommandOutput{{Stdout: "Claude Code is up to date (2.1.0)\n"}}

	res := runClaude(context.Background(), r, UpdateOptions{Config: DefaultConfig()})
	if res.Err != nil || res.Status != StatusOK || len(res.Summary) != 0 {
		t.Fatalf("result = %#v, want ok without a summary", res)
	}
}

func TestRunClaudeReportsUpdateFailure(t *testing.T) {
	_, launcher := nativeClaudeHome(t)
	r := newClaudeRunner(launcher)
	r.outputs["claude update"] = []CommandOutput{{Err: errors.New("exit status 1"), Stderr: "Failed to check for updates\n"}}

	res := runClaude(context.Background(), r, UpdateOptions{Config: DefaultConfig()})
	if res.Err == nil || !strings.Contains(res.Output, "Failed to check for updates") {
		t.Fatalf("result = %#v, want the updater's failure", res)
	}
}

func TestRunClaudeDryRunDoesNotUpdate(t *testing.T) {
	_, launcher := nativeClaudeHome(t)
	r := newClaudeRunner(launcher)

	res := runClaude(context.Background(), r, UpdateOptions{DryRun: true, Config: DefaultConfig()})
	if res.Status != StatusDryRun || res.Message != "claude update" {
		t.Fatalf("result = %#v, want a dry-run claude update", res)
	}
	if len(r.calls) != 0 {
		t.Fatalf("dry run ran %#v", r.calls)
	}
}

func TestRunClaudeHonorsXDGDataHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dataHome := filepath.Join(t.TempDir(), "data")
	t.Setenv("XDG_DATA_HOME", dataHome)
	version := filepath.Join(dataHome, "claude", "versions", "2.1.0")
	writeTestExecutable(t, version)
	launcher := filepath.Join(home, ".local", "bin", "claude")
	linkTestExecutable(t, version, launcher)
	r := newClaudeRunner(launcher)

	if res := runClaude(context.Background(), r, UpdateOptions{Config: DefaultConfig()}); res.Err != nil || res.Status != StatusOK || len(r.calls) != 3 {
		t.Fatalf("result = %#v, calls = %#v; want the native update under XDG_DATA_HOME", res, r.calls)
	}
}

func TestRunClaudeUpdatesLegacyLocalInstall(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", "")
	launcher := filepath.Join(home, ".claude", "local", "claude")
	writeTestExecutable(t, launcher)
	r := newClaudeRunner(launcher)

	if res := runClaude(context.Background(), r, UpdateOptions{Config: DefaultConfig()}); res.Err != nil || res.Status != StatusOK || len(r.calls) != 3 {
		t.Fatalf("result = %#v, calls = %#v; want the legacy local install updated", res, r.calls)
	}
}

func TestRunClaudeLeavesPackageManagerInstallsToTheirTasks(t *testing.T) {
	cases := []struct {
		name   string
		target string
		reason string
	}{
		{name: "homebrew cask", target: "opt/homebrew/Caskroom/claude-code/2.1.0/claude", reason: "managed by Homebrew"},
		{name: "npm global", target: "opt/homebrew/lib/node_modules/@anthropic-ai/claude-code/cli.js", reason: "managed by npm"},
		{name: "launcher wrapper", target: "", reason: "not a native install"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			home, _ := nativeClaudeHome(t)
			root := t.TempDir()
			launcher := filepath.Join(root, "bin", "claude")
			if tt.target == "" {
				// A hand-written wrapper next to the native launcher is not
				// the installer's own layout, even with versions present.
				launcher = filepath.Join(home, ".local", "bin", "claude-wrapper")
				writeTestExecutable(t, launcher)
			} else {
				target := filepath.Join(root, tt.target)
				writeTestExecutable(t, target)
				linkTestExecutable(t, target, launcher)
			}
			r := newClaudeRunner(launcher)

			for _, dryRun := range []bool{false, true} {
				res := runClaude(context.Background(), r, UpdateOptions{DryRun: dryRun, Config: DefaultConfig()})
				if res.Status != StatusSkipped || res.Message != tt.reason {
					t.Fatalf("dryRun=%v result = %#v, want skipped %q", dryRun, res, tt.reason)
				}
			}
			if len(r.calls) != 0 {
				t.Fatalf("calls = %#v, want none for a package-manager install", r.calls)
			}
		})
	}
}

func TestRunClaudeSkipsWhenMissing(t *testing.T) {
	r := newClaudeRunner("")
	if res := runClaude(context.Background(), r, UpdateOptions{Config: DefaultConfig()}); res.Status != StatusSkipped || len(r.calls) != 0 {
		t.Fatalf("result = %#v, calls = %#v; want a silent skip", res, r.calls)
	}
}

type agyRunner struct {
	*sequenceRunner
	path string
}

func (r *agyRunner) LookPath(file string) (string, error) {
	if file == "agy" && r.path != "" {
		return r.path, nil
	}
	return "", errNotFound
}

func newAgyRunner(path string) *agyRunner {
	return &agyRunner{
		path: path,
		sequenceRunner: &sequenceRunner{outputs: map[string][]CommandOutput{
			"agy --version": {{Stdout: "1.5.5\n"}, {Stdout: "1.5.6\n"}},
			"agy update":    {{Stdout: "Update successful! Please restart agy.\n"}},
		}},
	}
}

// installedAgy lays out the official installer's copy: a standalone agy
// binary in ~/.local/bin.
func installedAgy(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), ".local", "bin", "agy")
	writeTestExecutable(t, path)
	return path
}

func TestRunAgyUpdatesInstallerCopy(t *testing.T) {
	r := newAgyRunner(installedAgy(t))

	res := runAgy(context.Background(), r, UpdateOptions{Config: DefaultConfig()})
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	want := []string{"agy --version", "agy update", "agy --version"}
	if !reflect.DeepEqual(r.calls, want) {
		t.Fatalf("calls = %#v, want %#v", r.calls, want)
	}
	if res.Status != StatusOK || res.Message != "changed" || !reflect.DeepEqual(res.Summary, []string{"agy"}) {
		t.Fatalf("result = %#v, want a changed agy summary", res)
	}
}

func TestRunAgyUpdatesCopiesOutsideTheDefaultDirectory(t *testing.T) {
	// The installer's --dir flag puts agy in any directory, and a user may
	// link to that copy from elsewhere on PATH.
	root := t.TempDir()
	custom := filepath.Join(root, "tools", "agy")
	writeTestExecutable(t, custom)
	linked := filepath.Join(root, "bin", "agy")
	linkTestExecutable(t, custom, linked)

	for _, path := range []string{custom, linked} {
		r := newAgyRunner(path)
		if res := runAgy(context.Background(), r, UpdateOptions{Config: DefaultConfig()}); res.Err != nil || res.Status != StatusOK || len(r.calls) != 3 {
			t.Fatalf("%s: result = %#v, calls = %#v; want agy update to run", path, res, r.calls)
		}
	}
}

func TestRunAgyReportsNoChangeWhenAlreadyCurrent(t *testing.T) {
	r := newAgyRunner(installedAgy(t))
	r.outputs["agy --version"] = []CommandOutput{{Stdout: "1.5.6\n"}, {Stdout: "1.5.6\n"}}
	r.outputs["agy update"] = []CommandOutput{{Stdout: "You are already on the latest version.\n"}}

	res := runAgy(context.Background(), r, UpdateOptions{Config: DefaultConfig()})
	if res.Err != nil || res.Status != StatusOK || len(res.Summary) != 0 {
		t.Fatalf("result = %#v, want ok without a summary", res)
	}
}

func TestRunAgyReportsUpdateFailure(t *testing.T) {
	r := newAgyRunner(installedAgy(t))
	r.outputs["agy update"] = []CommandOutput{{Err: errors.New("exit status 1"), Stderr: "failed to download update\n"}}

	res := runAgy(context.Background(), r, UpdateOptions{Config: DefaultConfig()})
	if res.Err == nil || !strings.Contains(res.Output, "failed to download update") {
		t.Fatalf("result = %#v, want the updater's failure", res)
	}
}

func TestRunAgyDryRunDoesNotUpdate(t *testing.T) {
	r := newAgyRunner(installedAgy(t))

	res := runAgy(context.Background(), r, UpdateOptions{DryRun: true, Config: DefaultConfig()})
	if res.Status != StatusDryRun || res.Message != "agy update" {
		t.Fatalf("result = %#v, want a dry-run agy update", res)
	}
	if len(r.calls) != 0 {
		t.Fatalf("dry run ran %#v", r.calls)
	}
}

func TestRunAgySkipsCopiesItCannotUpdate(t *testing.T) {
	cases := []struct {
		name   string
		target string
		reason string
	}{
		// The antigravity-cli cask links agy to the binary in its Caskroom,
		// and the cask task upgrades that copy.
		{name: "homebrew cask", target: "opt/homebrew/Caskroom/antigravity-cli/1.5.5,6740358537805824/antigravity", reason: "managed by Homebrew"},
		{name: "broken link", target: "", reason: "install could not be resolved"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			launcher := filepath.Join(root, "opt", "homebrew", "bin", "agy")
			target := filepath.Join(root, "missing", "agy")
			if tt.target != "" {
				target = filepath.Join(root, tt.target)
				writeTestExecutable(t, target)
			}
			linkTestExecutable(t, target, launcher)
			r := newAgyRunner(launcher)

			for _, dryRun := range []bool{false, true} {
				res := runAgy(context.Background(), r, UpdateOptions{DryRun: dryRun, Config: DefaultConfig()})
				if res.Status != StatusSkipped || res.Message != tt.reason {
					t.Fatalf("dryRun=%v result = %#v, want skipped %q", dryRun, res, tt.reason)
				}
			}
			if len(r.calls) != 0 {
				t.Fatalf("calls = %#v, want none", r.calls)
			}
		})
	}
}

func TestRunAgySkipsWhenMissing(t *testing.T) {
	r := newAgyRunner("")
	if res := runAgy(context.Background(), r, UpdateOptions{Config: DefaultConfig()}); res.Status != StatusSkipped || res.Message != "" || len(r.calls) != 0 {
		t.Fatalf("result = %#v, calls = %#v; want a silent skip", res, r.calls)
	}
}
