package bloom

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type TaskStatus string

const (
	StatusOK      TaskStatus = "ok"
	StatusSkipped TaskStatus = "skipped"
	StatusDryRun  TaskStatus = "dry-run"
	StatusRunning TaskStatus = "running"
)

type UpdateOptions struct {
	DryRun                  bool
	Config                  Config
	HomebrewMetadataUpdated *bool
}

type TaskResult struct {
	Name        string
	Status      TaskStatus
	Message     string
	Summary     []string
	InstallHint string
	Output      string
	Err         error
	Duration    time.Duration
}

type Task struct {
	Name            string
	Description     string
	RequiredCommand string
	InstallHint     string
	Enabled         bool
	Run             func(context.Context, Runner, UpdateOptions) TaskResult
}

type UpdateItem struct {
	Task string
	Name string
}

var builtinTasks = map[string]Task{
	"brew": {
		Name:            "brew",
		Description:     "Update outdated Homebrew formulae",
		RequiredCommand: "brew",
		Run:             runBrewFormulae,
	},
	"cask": {
		Name:            "cask",
		Description:     "Update outdated Homebrew casks",
		RequiredCommand: "brew",
		Run:             runBrewCasks,
	},
	"amp": {
		Name:            "amp",
		Description:     "Update ampcode cli",
		RequiredCommand: "amp",
		Run:             runAmp,
	},
	"claude": {
		Name:            "claude",
		Description:     "Update the native Claude Code install",
		RequiredCommand: "claude",
		Run:             runClaude,
	},
	"agy": {
		Name:            "agy",
		Description:     "Update the Antigravity CLI",
		RequiredCommand: "agy",
		Run:             runAgy,
	},
	"yazi": {
		Name:            "yazi",
		Description:     "Update Yazi plugins and flavors",
		RequiredCommand: "ya",
		Run:             runYazi,
	},
	"nvim": {
		Name:            "nvim",
		Description:     "Update lazy.nvim and vim.pack Neovim plugins",
		RequiredCommand: "nvim",
		Run:             runNeovim,
	},
	"mason": {
		Name:            "mason",
		Description:     "Update Mason packages",
		RequiredCommand: "nvim",
		Run:             runMason,
	},
	"npm": {
		Name:            "npm",
		Description:     "Update global npm packages",
		RequiredCommand: "npm",
		Run:             runNPM,
	},
	"cleanup": {
		Name:            "cleanup",
		Description:     "Run brew cleanup",
		RequiredCommand: "brew",
		Run:             runBrewCleanup,
	},
}

func BuildTasks(cfg Config) ([]Task, error) {
	tasks := make([]Task, 0, len(cfg.TaskOrder))
	for _, name := range cfg.TaskOrder {
		task, ok := builtinTasks[name]
		if !ok {
			return nil, fmt.Errorf("unknown configured task %q", name)
		}
		taskCfg := cfg.Tasks[name]
		task.Enabled = taskCfg.Enabled
		task.InstallHint = taskCfg.InstallHint
		tasks = append(tasks, task)
	}
	return tasks, nil
}

func CheckUpdates(ctx context.Context, r Runner, cfg Config) ([]UpdateItem, error) {
	tasks, err := BuildTasks(cfg)
	if err != nil {
		return nil, err
	}
	tasks = filterRunnableTasks(tasks, r)

	var items []UpdateItem
	homebrewMetadataUpdated := false
	for _, task := range tasks {
		switch task.Name {
		case "brew":
			if err := updateHomebrewMetadataOnce(ctx, r, &homebrewMetadataUpdated); err != nil {
				return nil, err
			}
			names, err := checkBrewFormulaUpdates(ctx, r, cfg.Tasks["brew"])
			if err != nil {
				return nil, err
			}
			items = appendUpdateItems(items, "brew", names)
		case "cask":
			if err := updateHomebrewMetadataOnce(ctx, r, &homebrewMetadataUpdated); err != nil {
				return nil, err
			}
			names, err := checkBrewCaskUpdates(ctx, r, cfg.Tasks["cask"])
			if err != nil {
				return nil, err
			}
			items = appendUpdateItems(items, "cask", names)
		case "mason":
			names, err := checkMasonUpdates(ctx, r, cfg.Tasks["mason"])
			if err != nil {
				return nil, err
			}
			items = appendUpdateItems(items, "mason", names)
		case "npm":
			names, err := checkNPMUpdates(ctx, r, cfg.Tasks["npm"])
			if err != nil {
				return nil, err
			}
			items = appendUpdateItems(items, "npm", names)
		}
	}
	return items, nil
}

func appendUpdateItems(items []UpdateItem, task string, names []string) []UpdateItem {
	for _, name := range names {
		items = append(items, UpdateItem{Task: task, Name: name})
	}
	return items
}

func updateHomebrewMetadataOnce(ctx context.Context, r Runner, updated *bool) error {
	if *updated {
		return nil
	}
	out := runHomebrewUpdate(ctx, r)
	if out.Err != nil {
		return commandError(out)
	}
	*updated = true
	return nil
}

func checkBrewFormulaUpdates(ctx context.Context, r Runner, cfg TaskConfig) ([]string, error) {
	outdated := r.Run(ctx, "brew", "outdated", "--quiet", "--formula")
	if outdated.Err != nil {
		return nil, commandError(outdated)
	}
	return filterNames(resolveBrewFormulaNames(ctx, r, nonEmptyLines(outdated.Stdout)), cfg), nil
}

func checkBrewCaskUpdates(ctx context.Context, r Runner, cfg TaskConfig) ([]string, error) {
	outdated := r.Run(ctx, "brew", "outdated", "--quiet", "--cask", "--greedy")
	if outdated.Err != nil {
		return nil, commandError(outdated)
	}
	return filterNames(nonEmptyLines(outdated.Stdout), cfg), nil
}

func checkNPMUpdates(ctx context.Context, r Runner, cfg TaskConfig) ([]string, error) {
	out := r.Run(ctx, "npm", "outdated", "-g", "--json", "--depth=0")
	names, err := parseNPMOutdated(out.Stdout)
	if err != nil {
		return nil, err
	}
	if out.Err != nil && len(names) == 0 && strings.TrimSpace(out.Stdout) == "" {
		return nil, commandError(out)
	}
	return filterNames(names, cfg), nil
}

func checkMasonUpdates(ctx context.Context, r Runner, cfg TaskConfig) ([]string, error) {
	out := r.Run(ctx, "nvim", "--headless", "-i", "NONE", "+lua "+masonCheckLua(cfg.Include, cfg.Exclude), "+qa")
	if strings.Contains(out.Combined(), "MASON_MISSING") {
		return nil, nil
	}
	if err := nvimLuaError(out, "mason check", "MASON_DONE"); err != nil {
		return nil, err
	}
	var names []string
	for _, line := range nonEmptyLines(out.Combined()) {
		if strings.HasPrefix(line, "MASON_OUTDATED:") {
			names = append(names, strings.TrimPrefix(line, "MASON_OUTDATED:"))
		}
	}
	return uniqueStrings(names), nil
}

func commandError(out CommandOutput) error {
	if text := strings.TrimSpace(out.Combined()); text != "" {
		return fmt.Errorf("%w: %s", out.Err, text)
	}
	return out.Err
}

var homebrewUpdateLockRetryDelay = 2 * time.Second
var homebrewUpdateLockMaxRetries = 5

func updateHomebrewMetadataForTask(ctx context.Context, r Runner, opts UpdateOptions) CommandOutput {
	if opts.HomebrewMetadataUpdated != nil && *opts.HomebrewMetadataUpdated {
		return CommandOutput{}
	}
	out := runHomebrewUpdate(ctx, r)
	if out.Err == nil && opts.HomebrewMetadataUpdated != nil {
		*opts.HomebrewMetadataUpdated = true
	}
	return out
}

func runHomebrewUpdate(ctx context.Context, r Runner) CommandOutput {
	var out CommandOutput
	for attempt := 0; ; attempt++ {
		// Bypass Homebrew's API fast path so newly published third-party tap
		// commits are fetched before Bloom checks for outdated packages.
		out = r.Run(ctx, "brew", "update", "--force")
		if out.Err == nil || !isHomebrewUpdateLockError(out) || attempt >= homebrewUpdateLockMaxRetries {
			break
		}
		if !waitForHomebrewUpdateLockRetry(ctx) {
			break
		}
	}
	return withHomebrewUpdateLockHint(out)
}

func waitForHomebrewUpdateLockRetry(ctx context.Context) bool {
	if homebrewUpdateLockRetryDelay <= 0 {
		return true
	}
	timer := time.NewTimer(homebrewUpdateLockRetryDelay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func isHomebrewUpdateLockError(out CommandOutput) bool {
	text := strings.ToLower(out.Combined())
	return strings.Contains(text, "already locked") ||
		strings.Contains(text, "another `brew update` process is already running") ||
		strings.Contains(text, "another brew update process is already running")
}

func withHomebrewUpdateLockHint(out CommandOutput) CommandOutput {
	if out.Err == nil || !isHomebrewUpdateLockError(out) {
		return out
	}
	hint := "Homebrew is already updating; wait for the other brew update to finish, then rerun bm update."
	if strings.Contains(out.Combined(), hint) {
		return out
	}
	if strings.TrimSpace(out.Stderr) == "" {
		out.Stderr = hint
	} else {
		out.Stderr = strings.TrimRight(out.Stderr, "\n") + "\n" + hint + "\n"
	}
	return out
}

func requireCommand(r Runner, taskName, command, hint string) (TaskResult, bool) {
	if _, err := r.LookPath(command); err != nil {
		return TaskResult{
			Status: StatusSkipped,
		}, false
	}
	return TaskResult{}, true
}

func runBrewFormulae(ctx context.Context, r Runner, opts UpdateOptions) TaskResult {
	if res, ok := requireCommand(r, "brew", "brew", opts.Config.Tasks["brew"].InstallHint); !ok {
		return res
	}
	if !opts.DryRun {
		update := updateHomebrewMetadataForTask(ctx, r, opts)
		if update.Err != nil {
			return failed(update)
		}
	}
	outdated := r.Run(ctx, "brew", "outdated", "--quiet", "--formula")
	if outdated.Err != nil {
		return failed(outdated)
	}
	formulae := filterNames(resolveBrewFormulaNames(ctx, r, nonEmptyLines(outdated.Stdout)), opts.Config.Tasks["brew"])
	if len(formulae) == 0 {
		return TaskResult{Status: StatusOK}
	}
	if opts.DryRun {
		return TaskResult{Status: StatusDryRun, Message: fmt.Sprintf("%d formulae", len(formulae)), Summary: summaryLines(formulae)}
	}
	args := append([]string{"upgrade"}, formulae...)
	upgrade := r.Run(ctx, "brew", args...)
	if upgrade.Err != nil {
		return failed(upgrade)
	}
	return TaskResult{Status: StatusOK, Message: fmt.Sprintf("%d changed", len(formulae)), Summary: summaryLines(formulae)}
}

func runBrewCasks(ctx context.Context, r Runner, opts UpdateOptions) TaskResult {
	if res, ok := requireCommand(r, "cask", "brew", opts.Config.Tasks["cask"].InstallHint); !ok {
		return res
	}
	if !opts.DryRun {
		update := updateHomebrewMetadataForTask(ctx, r, opts)
		if update.Err != nil {
			return failed(update)
		}
	}
	outdated := r.Run(ctx, "brew", "outdated", "--quiet", "--cask", "--greedy")
	if outdated.Err != nil {
		return failed(outdated)
	}
	casks := filterNames(nonEmptyLines(outdated.Stdout), opts.Config.Tasks["cask"])
	if len(casks) == 0 {
		return TaskResult{Status: StatusOK}
	}
	if opts.DryRun {
		return TaskResult{Status: StatusDryRun, Message: fmt.Sprintf("%d casks", len(casks)), Summary: summaryLines(casks)}
	}
	var notes []string
	if unreachable := unreachableCasks(ctx, r, casks); len(unreachable) > 0 {
		reachable := make([]string, 0, len(casks))
		for _, name := range casks {
			if host, ok := unreachable[name]; ok {
				notes = append(notes, caskSkipNote(name, host))
				continue
			}
			reachable = append(reachable, name)
		}
		casks = reachable
	}
	output := strings.Join(notes, "\n")
	if len(casks) == 0 {
		return TaskResult{Status: StatusOK, Output: output}
	}
	args := append([]string{"upgrade", "--cask", "--greedy"}, casks...)
	upgrade := r.Run(ctx, "brew", args...)
	if upgrade.Err != nil {
		res := failed(upgrade)
		if output != "" {
			res.Output = output + "\n" + res.Output
		}
		return res
	}
	return TaskResult{Status: StatusOK, Message: fmt.Sprintf("%d changed", len(casks)), Summary: summaryLines(casks), Output: output}
}

func runAmp(ctx context.Context, r Runner, opts UpdateOptions) TaskResult {
	if res, ok := requireCommand(r, "amp", "amp", opts.Config.Tasks["amp"].InstallHint); !ok {
		return res
	}
	if opts.DryRun {
		return TaskResult{Status: StatusDryRun, Message: "amp update"}
	}
	before := strings.TrimSpace(r.Run(ctx, "amp", "--version").Stdout)
	update := r.Run(ctx, "amp", "update")
	if update.Err != nil {
		return failed(update)
	}
	after := strings.TrimSpace(r.Run(ctx, "amp", "--version").Stdout)
	if before != "" && after != "" && before != after {
		return TaskResult{Status: StatusOK, Message: "changed", Summary: []string{"amp"}}
	}
	return TaskResult{Status: StatusOK}
}

func runClaude(ctx context.Context, r Runner, opts UpdateOptions) TaskResult {
	path, err := r.LookPath("claude")
	if err != nil {
		return TaskResult{Status: StatusSkipped}
	}
	if reason := claudeInstallSkipReason(path); reason != "" {
		return TaskResult{Status: StatusSkipped, Message: reason}
	}
	if opts.DryRun {
		return TaskResult{Status: StatusDryRun, Message: "claude update"}
	}
	before := strings.TrimSpace(r.Run(ctx, "claude", "--version").Stdout)
	update := r.Run(ctx, "claude", "update")
	if update.Err != nil {
		return failed(update)
	}
	after := strings.TrimSpace(r.Run(ctx, "claude", "--version").Stdout)
	if before != "" && after != "" && before != after {
		return TaskResult{Status: StatusOK, Message: "changed", Summary: []string{"claude"}}
	}
	return TaskResult{Status: StatusOK}
}

// claudeInstallSkipReason reports why the claude task leaves the executable at
// path alone, or "" when Claude Code's own installer owns it. claude update
// hands a Homebrew or npm install to that package manager, which the cask and
// npm tasks already run, so only two layouts qualify: the native launcher,
// which resolves into $XDG_DATA_HOME/claude/versions (by default
// ~/.local/share/claude/versions), and the legacy local install under
// ~/.claude/local, which no Bloom package task updates.
func claudeInstallSkipReason(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "install could not be resolved"
	}
	if home, err := os.UserHomeDir(); err == nil && filepath.IsAbs(home) {
		if pathBelowDirectory(resolved, claudeVersionsDir(home)) ||
			pathBelowDirectory(resolved, filepath.Join(home, ".claude", "local")) {
			return ""
		}
	}
	for _, part := range strings.Split(resolved, string(os.PathSeparator)) {
		switch part {
		case "Caskroom", "Cellar":
			return "managed by Homebrew"
		case "node_modules":
			return "managed by npm"
		}
	}
	return "not a native install"
}

func claudeVersionsDir(home string) string {
	dataHome := os.Getenv("XDG_DATA_HOME")
	if !filepath.IsAbs(dataHome) {
		dataHome = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(dataHome, "claude", "versions")
}

// pathBelowDirectory reports whether the resolved path lies below dir. Each
// ancestor is compared by filesystem identity, so a dir reached through a
// symlink or spelled with different case on a case-insensitive volume still
// counts.
func pathBelowDirectory(path, dir string) bool {
	want, err := os.Stat(dir)
	if err != nil || !want.IsDir() {
		return false
	}
	current := filepath.Dir(path)
	for {
		if info, err := os.Stat(current); err == nil && os.SameFile(info, want) {
			return true
		}
		parent := filepath.Dir(current)
		if parent == current {
			return false
		}
		current = parent
	}
}

func runAgy(ctx context.Context, r Runner, opts UpdateOptions) TaskResult {
	path, err := r.LookPath("agy")
	if err != nil {
		return TaskResult{Status: StatusSkipped}
	}
	if reason := agyInstallSkipReason(path); reason != "" {
		return TaskResult{Status: StatusSkipped, Message: reason}
	}
	if opts.DryRun {
		return TaskResult{Status: StatusDryRun, Message: "agy update"}
	}
	before := strings.TrimSpace(r.Run(ctx, "agy", "--version").Stdout)
	update := r.Run(ctx, "agy", "update")
	if update.Err != nil {
		return failed(update)
	}
	after := strings.TrimSpace(r.Run(ctx, "agy", "--version").Stdout)
	if before != "" && after != "" && before != after {
		return TaskResult{Status: StatusOK, Message: "changed", Summary: []string{"agy"}}
	}
	return TaskResult{Status: StatusOK}
}

// agyInstallSkipReason reports why the agy task leaves the executable at path
// alone, or "" when agy update should run. The official installer copies a
// standalone agy binary into ~/.local/bin, or the directory given to its --dir
// flag, so that copy can live anywhere. The antigravity-cli Homebrew cask
// links agy into its Caskroom instead, and the cask task already upgrades it.
func agyInstallSkipReason(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "install could not be resolved"
	}
	for _, part := range strings.Split(resolved, string(os.PathSeparator)) {
		if part == "Caskroom" {
			return "managed by Homebrew"
		}
	}
	return ""
}

func runYazi(ctx context.Context, r Runner, opts UpdateOptions) TaskResult {
	if res, ok := requireCommand(r, "yazi", "ya", opts.Config.Tasks["yazi"].InstallHint); !ok {
		return res
	}
	beforeOut := r.Run(ctx, "ya", "pkg", "list")
	before := parseYaziPackages(beforeOut.Stdout)
	taskCfg := opts.Config.Tasks["yazi"]
	selected := filterNames(mapNames(before), taskCfg)
	before = pickVersionMap(before, selected)
	if opts.DryRun {
		return TaskResult{Status: StatusDryRun, Message: fmt.Sprintf("%d packages", len(selected)), Summary: summaryLines(selected)}
	}
	if hasPackageFilter(taskCfg) && len(selected) == 0 {
		return TaskResult{Status: StatusOK}
	}
	args := []string{"pkg", "upgrade"}
	if hasPackageFilter(taskCfg) {
		args = append(args, selected...)
	}
	upgrade := r.Run(ctx, "ya", args...)
	if upgrade.Err != nil {
		return failed(upgrade)
	}
	afterOut := r.Run(ctx, "ya", "pkg", "list")
	after := pickVersionMap(parseYaziPackages(afterOut.Stdout), selected)
	summary := diffVersionMap(before, after)
	if len(summary) == 0 {
		return TaskResult{Status: StatusOK}
	}
	return TaskResult{Status: StatusOK, Message: fmt.Sprintf("%d changed", len(summary)), Summary: summary}
}

func runNPM(ctx context.Context, r Runner, opts UpdateOptions) TaskResult {
	if res, ok := requireCommand(r, "npm", "npm", opts.Config.Tasks["npm"].InstallHint); !ok {
		return res
	}
	beforeOut := r.Run(ctx, "npm", "list", "-g", "--depth=0", "--json")
	if beforeOut.Err != nil {
		return failed(beforeOut)
	}
	before := parseNPMGlobals(beforeOut.Stdout)
	selected := filterNames(mapNames(before), opts.Config.Tasks["npm"])
	before = pickVersionMap(before, selected)
	if opts.DryRun {
		return TaskResult{Status: StatusDryRun, Message: fmt.Sprintf("%d packages", len(selected)), Summary: summaryLines(selected)}
	}
	if len(selected) == 0 {
		return TaskResult{Status: StatusOK}
	}
	args := []string{"update", "-g"}
	if hasPackageFilter(opts.Config.Tasks["npm"]) {
		args = append(args, selected...)
	}
	update := r.Run(ctx, "npm", args...)
	if update.Err != nil {
		return failed(update)
	}
	afterOut := r.Run(ctx, "npm", "list", "-g", "--depth=0", "--json")
	after := pickVersionMap(parseNPMGlobals(afterOut.Stdout), selected)
	summary := diffVersionMap(before, after)
	if len(summary) == 0 {
		return TaskResult{Status: StatusOK}
	}
	return TaskResult{Status: StatusOK, Message: fmt.Sprintf("%d changed", len(summary)), Summary: summary}
}

func runBrewCleanup(ctx context.Context, r Runner, opts UpdateOptions) TaskResult {
	if res, ok := requireCommand(r, "cleanup", "brew", opts.Config.Tasks["cleanup"].InstallHint); !ok {
		return res
	}
	if opts.DryRun {
		return TaskResult{Status: StatusDryRun, Message: "brew cleanup"}
	}
	cleanup := r.Run(ctx, "brew", "cleanup")
	if cleanup.Err != nil {
		return failed(cleanup)
	}
	return TaskResult{Status: StatusOK, Message: "done", Summary: []string{"cleanup"}}
}

func runNeovim(ctx context.Context, r Runner, opts UpdateOptions) TaskResult {
	if res, ok := requireCommand(r, "nvim", "nvim", opts.Config.Tasks["nvim"].InstallHint); !ok {
		return res
	}
	nvimDir := filepath.Join(configHome(), "nvim")
	lazyLock := filepath.Join(nvimDir, "lazy-lock.json")
	packLock := filepath.Join(nvimDir, "nvim-pack-lock.json")
	hasLazy := fileExists(lazyLock)
	hasPack := fileExists(packLock)
	if !hasLazy && !hasPack {
		return TaskResult{Status: StatusSkipped}
	}

	taskCfg := opts.Config.Tasks["nvim"]
	beforeLazy := map[string]string{}
	beforePack := map[string]string{}
	if hasLazy {
		beforeLazy = parseLazyLockFile(lazyLock)
	}
	if hasPack {
		beforePack = parsePackLockFile(packLock)
	}
	lazyNames := filterNames(mapNames(beforeLazy), taskCfg)
	packNames := filterNames(mapNames(beforePack), taskCfg)

	if opts.DryRun {
		parts := make([]string, 0, 2)
		if hasLazy && shouldRunPackageSet(lazyNames, taskCfg) {
			parts = append(parts, "lazy.nvim")
		}
		if hasPack && shouldRunPackageSet(packNames, taskCfg) {
			parts = append(parts, "vim.pack")
		}
		if len(parts) == 0 {
			return TaskResult{Status: StatusOK}
		}
		return TaskResult{Status: StatusDryRun, Message: strings.Join(parts, ", ")}
	}

	if hasLazy && shouldRunPackageSet(lazyNames, taskCfg) {
		out := r.Run(ctx, "nvim", "--headless", "-i", "NONE", "+lua "+lazyLua(lazyNames, hasPackageFilter(taskCfg)), "+qa")
		if err := nvimLuaError(out, "lazy.nvim sync", "LAZY_DONE", "LAZY_MISSING"); err != nil {
			return TaskResult{Err: err, Output: out.Combined()}
		}
	}
	if hasPack && shouldRunPackageSet(packNames, taskCfg) {
		// vim.pack.update({names}, {force=true}) applies updates without the interactive confirmation buffer.
		out := r.Run(ctx, "nvim", "--headless", "-i", "NONE", "+lua "+vimPackLua(packNames, hasPackageFilter(taskCfg)), "+qa")
		if err := nvimLuaError(out, "vim.pack update", "VIM_PACK_DONE", "VIM_PACK_MISSING"); err != nil {
			return TaskResult{Err: err, Output: out.Combined()}
		}
	}

	afterLazy := map[string]string{}
	afterPack := map[string]string{}
	if hasLazy {
		afterLazy = parseLazyLockFile(lazyLock)
	}
	if hasPack {
		afterPack = parsePackLockFile(packLock)
	}
	if hasPackageFilter(taskCfg) {
		beforeLazy = pickVersionMap(beforeLazy, lazyNames)
		afterLazy = pickVersionMap(afterLazy, lazyNames)
		beforePack = pickVersionMap(beforePack, packNames)
		afterPack = pickVersionMap(afterPack, packNames)
	}

	summary := diffVersionMap(beforeLazy, afterLazy)
	summary = append(summary, diffVersionMap(beforePack, afterPack)...)
	if len(summary) == 0 {
		return TaskResult{Status: StatusOK}
	}
	return TaskResult{Status: StatusOK, Message: fmt.Sprintf("%d changed", len(summary)), Summary: summary}
}

func runMason(ctx context.Context, r Runner, opts UpdateOptions) TaskResult {
	if res, ok := requireCommand(r, "mason", "nvim", opts.Config.Tasks["mason"].InstallHint); !ok {
		return res
	}
	if opts.DryRun {
		return TaskResult{Status: StatusDryRun, Message: "mason registry"}
	}
	out := r.Run(ctx, "nvim", "--headless", "-i", "NONE", "+lua "+masonLua(opts.Config.Tasks["mason"].Include, opts.Config.Tasks["mason"].Exclude), "+qa")
	if strings.Contains(out.Combined(), "MASON_MISSING") {
		return TaskResult{Status: StatusSkipped}
	}
	if err := nvimLuaError(out, "mason update", "MASON_DONE"); err != nil {
		return TaskResult{Err: err, Output: out.Combined()}
	}
	var summary []string
	var diagnostics []string
	for _, line := range nonEmptyLines(out.Combined()) {
		switch {
		case strings.HasPrefix(line, "MASON_UPDATED:"):
			summary = append(summary, strings.TrimPrefix(line, "MASON_UPDATED:"))
		case strings.HasPrefix(line, "MASON_DIAG:"):
			diagnostics = append(diagnostics, strings.TrimPrefix(line, "MASON_DIAG:"))
		}
	}
	output := strings.Join(diagnostics, "\n")
	if len(summary) == 0 {
		return TaskResult{Status: StatusOK, Output: output}
	}
	return TaskResult{Status: StatusOK, Message: fmt.Sprintf("%d changed", len(summary)), Summary: summary, Output: output}
}

func failed(out CommandOutput) TaskResult {
	return TaskResult{Err: out.Err, Output: out.Combined()}
}

// nvimLuaError reports whether a headless nvim Lua chunk ran to completion.
// nvim --headless exits 0 even when the +lua chunk raises a Lua error, so
// completion is detected by an explicit sentinel marker that each chunk
// writes only after it finished successfully (or determined it has nothing
// to do).
func nvimLuaError(out CommandOutput, what string, markers ...string) error {
	if out.Err != nil {
		return commandError(out)
	}
	combined := out.Combined()
	for _, marker := range markers {
		if strings.Contains(combined, marker) {
			return nil
		}
	}
	if text := strings.TrimSpace(combined); text != "" {
		return fmt.Errorf("%s did not complete: %s", what, text)
	}
	return fmt.Errorf("%s did not complete", what)
}

func nonEmptyLines(text string) []string {
	var lines []string
	for text != "" {
		line := text
		if before, after, ok := strings.Cut(text, "\n"); ok {
			line = before
			text = after
		} else {
			text = ""
		}
		line = strings.TrimSpace(line)
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func summaryLines(values []string) []string {
	return append([]string(nil), values...)
}

func diffVersionMap(before, after map[string]string) []string {
	names := make([]string, 0, len(before))
	for name := range before {
		names = append(names, name)
	}
	sort.Strings(names)

	summary := make([]string, 0, len(before)+len(after))
	for _, name := range names {
		oldVersion := before[name]
		newVersion := after[name]
		if newVersion != "" && newVersion != oldVersion {
			summary = append(summary, name)
		}
	}

	names = names[:0]
	for name := range after {
		if before[name] == "" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		summary = append(summary, name)
	}
	return summary
}

func filterNames(values []string, cfg TaskConfig) []string {
	if len(values) == 0 {
		return nil
	}
	if len(cfg.Include) == 0 && len(cfg.Exclude) == 0 {
		return append([]string(nil), values...)
	}

	filtered := make([]string, 0, len(values))
	if len(cfg.Include) > 0 {
		available := make(map[string]bool, len(values))
		for _, value := range values {
			available[value] = true
		}
		seen := make(map[string]bool, len(cfg.Include))
		for _, value := range cfg.Include {
			if available[value] && !seen[value] {
				filtered = append(filtered, value)
				seen[value] = true
			}
		}
	} else {
		filtered = append(filtered, values...)
	}

	if len(cfg.Exclude) == 0 {
		return filtered
	}
	excluded := map[string]bool{}
	for _, value := range cfg.Exclude {
		excluded[value] = true
	}
	out := filtered[:0]
	for _, value := range filtered {
		if !excluded[value] {
			out = append(out, value)
		}
	}
	return out
}

func resolveBrewFormulaNames(ctx context.Context, r Runner, outdated []string) []string {
	if len(outdated) == 0 {
		return nil
	}
	out := r.Run(ctx, "brew", "list", "--formula", "--full-name")
	if out.Err != nil {
		return outdated
	}
	fullNames := nonEmptyLines(out.Stdout)
	fullNamesByShort := make(map[string]string, len(fullNames))
	for _, name := range fullNames {
		fullNamesByShort[brewShortName(name)] = name
	}
	resolved := make([]string, 0, len(outdated))
	for _, name := range outdated {
		if fullName := fullNamesByShort[brewShortName(name)]; fullName != "" {
			resolved = append(resolved, fullName)
		} else {
			resolved = append(resolved, name)
		}
	}
	return resolved
}

func brewShortName(name string) string {
	if idx := strings.LastIndex(name, "/"); idx >= 0 {
		return name[idx+1:]
	}
	return name
}

func hasPackageFilter(cfg TaskConfig) bool {
	return len(cfg.Include) > 0 || len(cfg.Exclude) > 0
}

func shouldRunPackageSet(names []string, cfg TaskConfig) bool {
	return !hasPackageFilter(cfg) || len(names) > 0
}

func mapNames(values map[string]string) []string {
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func pickVersionMap(values map[string]string, names []string) map[string]string {
	out := make(map[string]string, len(names))
	for _, name := range names {
		if version, ok := values[name]; ok {
			out[name] = version
		}
	}
	return out
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func parseYaziPackages(output string) map[string]string {
	packages := map[string]string{}
	inPackages := false
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		switch line {
		case "Plugins:", "Flavors:":
			inPackages = true
			continue
		}
		if !inPackages || line == "" {
			continue
		}
		name := line
		rev := ""
		if open := strings.LastIndex(line, "("); open >= 0 && strings.HasSuffix(line, ")") {
			name = strings.TrimSpace(line[:open])
			rev = strings.TrimSuffix(line[open+1:], ")")
		}
		if name != "" {
			packages[name] = rev
		}
	}
	return packages
}

func parseNPMGlobals(output string) map[string]string {
	type npmDep struct {
		Version string `json:"version"`
	}
	var parsed struct {
		Dependencies map[string]npmDep `json:"dependencies"`
	}
	if err := json.Unmarshal([]byte(output), &parsed); err != nil {
		return map[string]string{}
	}
	result := make(map[string]string, len(parsed.Dependencies))
	for name, dep := range parsed.Dependencies {
		if dep.Version != "" {
			result[name] = dep.Version
		}
	}
	return result
}

func parseNPMOutdated(output string) ([]string, error) {
	output = strings.TrimSpace(output)
	if output == "" {
		return nil, nil
	}
	var parsed map[string]json.RawMessage
	if err := json.Unmarshal([]byte(output), &parsed); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(parsed))
	for name := range parsed {
		if name != "" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names, nil
}

func parseLazyLockFile(path string) map[string]string {
	content, err := os.ReadFile(path)
	if err != nil {
		return map[string]string{}
	}
	var parsed map[string]struct {
		Commit string `json:"commit"`
	}
	if err := json.Unmarshal(content, &parsed); err != nil {
		return map[string]string{}
	}
	result := make(map[string]string, len(parsed))
	for name, item := range parsed {
		if item.Commit != "" {
			result[name] = item.Commit
		}
	}
	return result
}

func parsePackLockFile(path string) map[string]string {
	content, err := os.ReadFile(path)
	if err != nil {
		return map[string]string{}
	}
	var parsed struct {
		Plugins map[string]struct {
			Rev string `json:"rev"`
		} `json:"plugins"`
	}
	if err := json.Unmarshal(content, &parsed); err != nil {
		return map[string]string{}
	}
	result := make(map[string]string, len(parsed.Plugins))
	for name, item := range parsed.Plugins {
		if item.Rev != "" {
			result[name] = item.Rev
		}
	}
	return result
}

func lazyLua(names []string, filtered bool) string {
	plugins := "nil"
	if filtered {
		plugins = luaStringArray(names)
	}
	return strings.ReplaceAll(`
local ok_lazy, lazy = pcall(require, 'lazy')
if not ok_lazy then
  vim.api.nvim_out_write('LAZY_MISSING\n')
  return
end

local opts = { wait = true, show = false }
if __BLOOM_PLUGINS__ ~= nil then
  opts.plugins = __BLOOM_PLUGINS__
end
lazy.sync(opts)
vim.api.nvim_out_write('LAZY_DONE\n')
`, "__BLOOM_PLUGINS__", plugins)
}

func vimPackLua(names []string, filtered bool) string {
	plugins := "nil"
	if filtered {
		plugins = luaStringArray(names)
	}
	return strings.ReplaceAll(`
if not vim.pack then
  vim.api.nvim_out_write('VIM_PACK_MISSING\n')
  return
end

vim.pack.update(__BLOOM_PLUGINS__, { force = true })
vim.api.nvim_out_write('VIM_PACK_DONE\n')
`, "__BLOOM_PLUGINS__", plugins)
}

func luaStringArray(values []string) string {
	if len(values) == 0 {
		return "{}"
	}
	quoted := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.ReplaceAll(value, `\`, `\\`)
		value = strings.ReplaceAll(value, `"`, `\"`)
		quoted = append(quoted, `"`+value+`"`)
	}
	return "{ " + strings.Join(quoted, ", ") + " }"
}

// masonLocateLua returns Lua that locates mason.nvim on disk and prepends
// it (and its registry plugin if present) to the runtimepath. This lets
// our headless invocations require('mason') successfully regardless of
// whether the user's init.lua loads it (LazyVim, vim.pack opt, vim.pack
// start, or a custom pack group all work).
func masonLocateLua() string {
	return `
local function _bloom_dir_exists(p)
  return p ~= nil and p ~= '' and vim.fn.isdirectory(p) == 1
end

-- Locate a plugin directory regardless of plugin manager.
-- Covers lazy.nvim, vim.pack (any group), packer, mini.deps, pckr, rocks.nvim,
-- the user's own packpath additions and anything in &rtp / &packpath.
local function _bloom_locate_plugin(name)
  local seen = {}
  local function try(p)
    if not p or p == '' or seen[p] then return nil end
    seen[p] = true
    if _bloom_dir_exists(p) then return p end
    return nil
  end

  local roots = {}
  roots[#roots + 1] = vim.fn.stdpath('data')
  roots[#roots + 1] = vim.fn.stdpath('data') .. '/site'
  for _, p in ipairs(vim.opt.packpath:get()) do roots[#roots + 1] = p end

  for _, root in ipairs(roots) do
    local hit = try(root .. '/lazy/' .. name)
      or try(root .. '/pack/core/start/' .. name)
      or try(root .. '/pack/core/opt/' .. name)
    if hit then return hit end
    for _, p in ipairs(vim.fn.glob(root .. '/pack/*/start/' .. name, true, true)) do
      if _bloom_dir_exists(p) then return p end
    end
    for _, p in ipairs(vim.fn.glob(root .. '/pack/*/opt/' .. name, true, true)) do
      if _bloom_dir_exists(p) then return p end
    end
  end

  -- Already on runtimepath?
  for _, p in ipairs(vim.opt.rtp:get()) do
    if p:sub(-#name) == name and _bloom_dir_exists(p) then return p end
  end

  -- Last resort: deep search for the canonical entry file under stdpath('data').
  if name == 'mason.nvim' then
    local found = vim.fn.globpath(vim.fn.stdpath('data'), '**/lua/mason/init.lua', true, true)
    for _, file in ipairs(found) do
      local plugin = vim.fn.fnamemodify(file, ':h:h:h')
      if _bloom_dir_exists(plugin) then return plugin end
    end
  end

  return nil
end

for _, name in ipairs({ 'mason.nvim', 'mason-registry' }) do
  local path = _bloom_locate_plugin(name)
  if path then
    vim.opt.rtp:prepend(path)
  end
end

local ok_lazy, lazy = pcall(require, 'lazy')
if ok_lazy then
  pcall(lazy.load, { plugins = { 'mason.nvim' } })
end
`
}

func masonLua(include, exclude []string) string {
	lua := `
local pip_args = {}
local proxy = os.getenv('PIP_PROXY')
if proxy then
  pip_args = { '--proxy', proxy }
end

local include = __BLOOM_INCLUDE__
local exclude = __BLOOM_EXCLUDE__
local include_set = {}
local exclude_set = {}
for _, name in ipairs(include) do
  include_set[name] = true
end
for _, name in ipairs(exclude) do
  exclude_set[name] = true
end

local function wants_package(name)
  if next(include_set) ~= nil and not include_set[name] then
    return false
  end
  return not exclude_set[name]
end

local ok_mason, mason = pcall(require, 'mason')
if not ok_mason then
  vim.api.nvim_out_write('MASON_MISSING\n')
  return
end

mason.setup({
  pip = {
    upgrade_pip = false,
    install_args = pip_args,
  },
  ui = {
    border = 'single',
    backdrop = 40,
    width = 0.7,
    height = 0.7,
    icons = {
      package_installed = '✓',
      package_pending = '⠋',
      package_uninstalled = '✗',
    },
  },
})

local a = require('mason-core.async')
local registry = require('mason-registry')

local function installed_package_names()
  local install_root = vim.fn.stdpath('data') .. '/mason'
  local ok_settings, settings = pcall(require, 'mason.settings')
  if ok_settings and settings and settings.current and settings.current.install_root_dir then
    install_root = settings.current.install_root_dir
  end
  local packages_dir = install_root .. '/packages'
  if vim.fn.isdirectory(packages_dir) == 0 then
    return {}
  end
  local entries = vim.fn.readdir(packages_dir)
  table.sort(entries)
  local names = {}
  for _, name in ipairs(entries) do
    if name ~= '.' and name ~= '..' then
      table.insert(names, name)
    end
  end
  return names
end

local function reload_sources()
  if not registry.sources or not registry.sources.iterate then
    return
  end
  for source in registry.sources:iterate({ include_uninstalled = true }) do
    if source and type(source.reload) == 'function' then
      pcall(source.reload, source)
    end
  end
end

local function find_package(name)
  if registry.sources and registry.sources.iterate then
    for source in registry.sources:iterate({ include_uninstalled = true }) do
      if source and type(source.get_package) == 'function' then
        local ok_pkg, pkg = pcall(source.get_package, source, name)
        if ok_pkg and pkg then
          local id = pkg.spec and pkg.spec.source and pkg.spec.source.id or ''
          if not id:match('^pkg:mason/') then
            return pkg
          end
        end
      end
    end
  end
  local ok_pkg, pkg = pcall(registry.get_package, name)
  if ok_pkg and pkg then
    local id = pkg.spec and pkg.spec.source and pkg.spec.source.id or ''
    if not id:match('^pkg:mason/') then
      return pkg
    end
  end
  return nil
end

a.run_blocking(function()
  local ok, result = a.wait(registry.update)
  a.scheduler()
  if not ok then
    error(('Failed to update Mason registries: %s'):format(vim.inspect(result)))
  end
  reload_sources()
  a.scheduler()

  local outdated = {}
  local skipped = {}
  for _, name in ipairs(installed_package_names()) do
    if wants_package(name) then
      local pkg = find_package(name)
      if pkg then
        local current_version = pkg:get_installed_version()
        local latest_version = pkg:get_latest_version()
        if current_version ~= latest_version then
          table.insert(outdated, pkg)
        end
      else
        table.insert(skipped, name)
      end
    end
  end

  if #skipped > 0 then
    vim.api.nvim_out_write(('MASON_DIAG:registry source not loaded; %d package(s) could not be resolved: %s\n'):format(
      #skipped, table.concat(skipped, ', ')))
  end

  if #outdated == 0 then
    vim.api.nvim_out_write('MASON_NO_UPDATES\n')
    return
  end

  for _, pkg in ipairs(outdated) do
    a.wait(function(resolve, reject)
      pkg:install({}, function(success, install_result)
        (success and resolve or reject)(install_result)
      end)
    end)
    a.scheduler()
    vim.api.nvim_out_write(('MASON_UPDATED:%s\n'):format(pkg.name))
  end
end)
vim.api.nvim_out_write('MASON_DONE\n')
`
	lua = masonLocateLua() + lua
	lua = strings.ReplaceAll(lua, "__BLOOM_INCLUDE__", luaStringArray(include))
	lua = strings.ReplaceAll(lua, "__BLOOM_EXCLUDE__", luaStringArray(exclude))
	return lua
}

func masonCheckLua(include, exclude []string) string {
	lua := `
local include = __BLOOM_INCLUDE__
local exclude = __BLOOM_EXCLUDE__
local include_set = {}
local exclude_set = {}
for _, name in ipairs(include) do
  include_set[name] = true
end
for _, name in ipairs(exclude) do
  exclude_set[name] = true
end

local function wants_package(name)
  if next(include_set) ~= nil and not include_set[name] then
    return false
  end
  return not exclude_set[name]
end

local ok_mason, mason = pcall(require, 'mason')
if not ok_mason then
  vim.api.nvim_out_write('MASON_MISSING\n')
  return
end

mason.setup({})

local a = require('mason-core.async')
local registry = require('mason-registry')

local function installed_package_names()
  local install_root = vim.fn.stdpath('data') .. '/mason'
  local ok_settings, settings = pcall(require, 'mason.settings')
  if ok_settings and settings and settings.current and settings.current.install_root_dir then
    install_root = settings.current.install_root_dir
  end
  local packages_dir = install_root .. '/packages'
  if vim.fn.isdirectory(packages_dir) == 0 then
    return {}
  end
  local entries = vim.fn.readdir(packages_dir)
  table.sort(entries)
  local names = {}
  for _, name in ipairs(entries) do
    if name ~= '.' and name ~= '..' then
      table.insert(names, name)
    end
  end
  return names
end

local function reload_sources()
  if not registry.sources or not registry.sources.iterate then
    return
  end
  for source in registry.sources:iterate({ include_uninstalled = true }) do
    if source and type(source.reload) == 'function' then
      pcall(source.reload, source)
    end
  end
end

local function find_package(name)
  if registry.sources and registry.sources.iterate then
    for source in registry.sources:iterate({ include_uninstalled = true }) do
      if source and type(source.get_package) == 'function' then
        local ok_pkg, pkg = pcall(source.get_package, source, name)
        if ok_pkg and pkg then
          local id = pkg.spec and pkg.spec.source and pkg.spec.source.id or ''
          if not id:match('^pkg:mason/') then
            return pkg
          end
        end
      end
    end
  end
  local ok_pkg, pkg = pcall(registry.get_package, name)
  if ok_pkg and pkg then
    local id = pkg.spec and pkg.spec.source and pkg.spec.source.id or ''
    if not id:match('^pkg:mason/') then
      return pkg
    end
  end
  return nil
end

a.run_blocking(function()
  local ok, result = a.wait(registry.update)
  a.scheduler()
  if not ok then
    error(('Failed to update Mason registries: %s'):format(vim.inspect(result)))
  end
  reload_sources()
  a.scheduler()

  local skipped = {}
  for _, name in ipairs(installed_package_names()) do
    if wants_package(name) then
      local pkg = find_package(name)
      if pkg then
        local current_version = pkg:get_installed_version()
        local latest_version = pkg:get_latest_version()
        if current_version ~= latest_version then
          vim.api.nvim_out_write(('MASON_OUTDATED:%s\n'):format(pkg.name))
        end
      else
        table.insert(skipped, name)
      end
    end
  end

  if #skipped > 0 then
    vim.api.nvim_out_write(('MASON_DIAG:registry source not loaded; %d package(s) could not be resolved: %s\n'):format(
      #skipped, table.concat(skipped, ', ')))
  end
end)
vim.api.nvim_out_write('MASON_DONE\n')
`
	lua = masonLocateLua() + lua
	lua = strings.ReplaceAll(lua, "__BLOOM_INCLUDE__", luaStringArray(include))
	lua = strings.ReplaceAll(lua, "__BLOOM_EXCLUDE__", luaStringArray(exclude))
	return lua
}
