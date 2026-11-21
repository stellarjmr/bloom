package bloom

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

// Uninstall scanning and removal for macOS .app bundles.
//
// Inspiration: tw93/Mole (MIT). The set of cleanup locations below reflects
// well-known, publicly documented macOS user/library paths that any app
// uninstaller must consider. The implementation here is original Bloom code
// in Go; no Mole source is copied.

// AppEntry describes a discovered macOS .app bundle.
type AppEntry struct {
	Path string
	Name string // bundle basename without .app; used for identity and leftover matching
	// DisplayName is a sanitized, potentially localized UI label. It must not
	// participate in leftover matching, cask detection, or process identity.
	DisplayName string
	BundleID    string
	SizeKB      int64
	// LastUsedEpoch is seconds since the Unix epoch for the bundle's
	// kMDItemLastUsedDate metadata, or 0 when unknown.
	LastUsedEpoch int64
}

func appBundleBaseName(path string) string {
	base := filepath.Base(path)
	if len(base) >= len(".app") && strings.EqualFold(base[len(base)-len(".app"):], ".app") {
		return base[:len(base)-len(".app")]
	}
	return base
}

// UninstallResult captures the outcome for a single app removal.
type UninstallResult struct {
	App                   AppEntry
	RemovedKB             int64
	Files                 []string
	Moved                 []UninstallMovedPath
	Failed                []string
	Err                   error
	BrewCask              string
	BrewRemoved           bool
	AppRemoved            bool
	StillRunning          bool
	SharedBundleSibling   bool
	SharedBundleUncertain bool
	SiblingPaths          []string
	// KeptData lists protected folders the app's leftover rules matched and
	// uninstall left in place.
	KeptData []UninstallKeptPath
	// FamilyBuilds lists other installed builds of the same app, and
	// FamilyKept the matched leftovers left in place because they are named
	// for the whole family or carry one of those builds' bundle IDs.
	FamilyBuilds []string
	FamilyKept   []string
	// AppReturned records that something reappeared at the app path after
	// the bundle moved to Trash; the remaining data was left to that copy.
	AppReturned bool
	// AppPathErr records why the app path could not be checked after the
	// bundle moved to Trash; the remaining data was kept as for a return.
	AppPathErr error
	// ZapSkipped records that Homebrew's uninstall runs without --zap,
	// because the zap would also remove ZapKept: the user's own files,
	// ~/.config, or protected data.
	ZapSkipped bool
	ZapKept    []UninstallKeptPath
	// Denied lists the failed leftovers whose move macOS itself refused,
	// as it does for app containers in a terminal without Full Disk Access.
	Denied []string
}

// skipZap leaves --zap out of the cask's uninstall and records why.
func (res *UninstallResult) skipZap(items []UninstallKeptPath) {
	if len(items) == 0 {
		return
	}
	res.ZapSkipped = true
	for _, item := range items {
		known := false
		for _, kept := range res.ZapKept {
			if strings.EqualFold(kept.Path, item.Path) {
				known = true
				break
			}
		}
		if !known {
			res.ZapKept = append(res.ZapKept, item)
		}
	}
}

// uninstallBundleMovedHook lets tests stand in for an updater that puts the
// app back between the bundle's Trash move and its leftovers. Nil otherwise.
var uninstallBundleMovedHook func(appPath string)

var errAppPathOccupied = errors.New("app path is occupied again")

// appPathStillEmpty returns nil only when the app path is confirmed absent
// after its bundle moved to Trash. Anything there again returns
// errAppPathOccupied, and any other probe error is returned as is, because
// it cannot rule out a copy at the path.
func appPathStillEmpty(appPath string) error {
	_, err := os.Lstat(appPath)
	switch {
	case err == nil:
		return errAppPathOccupied
	case errors.Is(err, os.ErrNotExist):
		return nil
	default:
		return err
	}
}

// noteAppPathCheck records a failed app-path check on the result: a copy
// back at the path marks the app returned, and any other error is kept as
// the reason the path could not be checked.
func (res *UninstallResult) noteAppPathCheck(err error) {
	switch {
	case err == nil:
	case errors.Is(err, errAppPathOccupied):
		res.AppReturned = true
	default:
		res.AppPathErr = err
	}
}

type UninstallMovedPath struct {
	Path   string
	SizeKB int64
}

// BatchSummary aggregates per-app results plus shared post-batch effects.
type BatchSummary struct {
	Results        []UninstallResult
	TotalRemovedKB int64
	BrewAutoremove bool
}

var defaultAppDirs = []string{
	"/Applications",
	"/Applications/Setapp",
	"~/Applications",
}

type officialUninstallerRule struct {
	Vendor string
	// BundleIDs match exactly, for a vendor whose standalone products share
	// the prefix of the one that installs services.
	BundleIDs      []string
	BundlePrefixes []string
	NameFragments  []string
}

var officialUninstallerRules = []officialUninstallerRule{
	{Vendor: "ESET", BundlePrefixes: []string{"com.eset."}, NameFragments: []string{"eset management agent", "eset remote administrator agent", "eset endpoint security", "eset endpoint antivirus"}},
	{Vendor: "Jamf", BundlePrefixes: []string{"com.jamf.", "com.jamfsoftware."}, NameFragments: []string{"jamf connect", "jamf protect", "jamf self service"}},
	{Vendor: "CrowdStrike", BundlePrefixes: []string{"com.crowdstrike."}, NameFragments: []string{"crowdstrike", "crowdstrike falcon", "falcon sensor"}},
	{Vendor: "SentinelOne", BundlePrefixes: []string{"com.sentinelone.", "com.sentinel-labs."}, NameFragments: []string{"sentinelone", "sentinel agent"}},
	{Vendor: "GlobalProtect", BundlePrefixes: []string{"com.paloaltonetworks."}, NameFragments: []string{"globalprotect"}},
	{Vendor: "Cisco", BundlePrefixes: []string{"com.cisco.anyconnect", "com.cisco.secureclient"}, NameFragments: []string{"cisco secure client", "cisco anyconnect"}},
	// Each of these leaves a root daemon, privileged helper, or system
	// extension behind when only the app moves to Trash. The IDs follow
	// Mole's list; the Bitdefender, Intego, Norton, and Trend Micro ones are
	// unconfirmed there, and a wrong ID only matches nothing.
	// TeamViewer and TeamViewer Host install their services from a package.
	// QuickSupport (TeamViewerQS), QuickJoin (TeamViewerQJ), and TeamViewer
	// Meeting (blizz) are plain apps that the generic path removes whole.
	{Vendor: "TeamViewer", BundleIDs: []string{"com.teamviewer.TeamViewer", "com.teamviewer.TeamViewerHost", "com.teamviewer.TeamViewerUninstaller"}, BundlePrefixes: []string{"com.teamviewer.TeamViewer.", "com.teamviewer.TeamViewerHost."}},
	{Vendor: "Adobe Genuine Service", BundlePrefixes: []string{"com.adobe.gcclient", "gocart."}, NameFragments: []string{"adobe genuine service"}},
	{Vendor: "Avast", BundlePrefixes: []string{"com.avast.aafm", "com.avast.avast", "com.avast.hub"}},
	{Vendor: "AVG", BundlePrefixes: []string{"com.avg.hub"}, NameFragments: []string{"avgantivirus", "avg antivirus"}},
	{Vendor: "Malwarebytes", BundlePrefixes: []string{"com.malwarebytes.mbam"}},
	{Vendor: "Bitdefender", BundlePrefixes: []string{"com.bitdefender.antivirusformac"}},
	{Vendor: "Intego", BundlePrefixes: []string{"com.intego.virusbarrier.", "com.intego.virusbarrier-", "com.intego.app.netbarrier"}},
	{Vendor: "Kaspersky", BundlePrefixes: []string{"com.kaspersky.kav"}},
	{Vendor: "Norton", BundlePrefixes: []string{"com.symantec.nfm"}},
	{Vendor: "Trend Micro", BundlePrefixes: []string{"com.trendmicro.tmsm", "com.trendmicro.icore"}},
	{Vendor: "Alibaba Cloud Security", BundlePrefixes: []string{"com.alibaba.security."}},
}

// ScanApplications walks the standard macOS application directories and
// returns every .app bundle that is not a system-protected component.
func ScanApplications(ctx context.Context) ([]AppEntry, error) {
	home, _ := os.UserHomeDir()
	preferredLanguages := readPreferredAppleLanguages(ctx)
	seen := map[string]bool{}
	var apps []AppEntry

	for _, dir := range defaultAppDirs {
		root := dir
		if strings.HasPrefix(root, "~") && home != "" {
			root = filepath.Join(home, root[1:])
		}
		info, err := os.Stat(root)
		if err != nil || !info.IsDir() {
			continue
		}
		walkAppDir(ctx, root, preferredLanguages, seen, &apps)
	}

	apps = dedupeAppEntriesByBundleID(apps, home)
	sort.Slice(apps, func(i, j int) bool {
		left := strings.ToLower(apps[i].displayName())
		right := strings.ToLower(apps[j].displayName())
		if left == right {
			return apps[i].Path < apps[j].Path
		}
		return left < right
	})
	return apps, nil
}

func walkAppDir(ctx context.Context, root string, preferredLanguages []string, seen map[string]bool, out *[]AppEntry) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, entry := range entries {
		select {
		case <-ctx.Done():
			return
		default:
		}
		name := entry.Name()
		full := filepath.Join(root, name)
		if !strings.HasSuffix(strings.ToLower(name), ".app") {
			// Recurse one level for grouping folders such as "Utilities".
			if entry.IsDir() && root == "/Applications" && !strings.HasPrefix(name, ".") {
				sub, err := os.ReadDir(full)
				if err != nil {
					continue
				}
				for _, child := range sub {
					if !strings.HasSuffix(strings.ToLower(child.Name()), ".app") {
						continue
					}
					addAppEntry(ctx, filepath.Join(full, child.Name()), preferredLanguages, seen, out)
				}
			}
			continue
		}
		addAppEntry(ctx, full, preferredLanguages, seen, out)
	}
}

func addAppEntry(ctx context.Context, path string, preferredLanguages []string, seen map[string]bool, out *[]AppEntry) {
	if seen[path] {
		return
	}
	if isProtectedAppPath(path) {
		return
	}
	seen[path] = true
	entry := AppEntry{
		Path: path,
		Name: appBundleBaseName(path),
	}
	entry.DisplayName = readAppDisplayName(ctx, path, preferredLanguages)
	entry.BundleID = readBundleID(path)
	entry.SizeKB, _ = pathSizeKB(ctx, OSRunner{}, path)
	entry.LastUsedEpoch = readLastUsedEpoch(path)
	*out = append(*out, entry)
}

func dedupeAppEntriesByBundleID(apps []AppEntry, home string) []AppEntry {
	if len(apps) < 2 {
		return apps
	}
	byBundleID := map[string]int{}
	out := make([]AppEntry, 0, len(apps))
	for _, app := range apps {
		bundleID := strings.ToLower(strings.TrimSpace(app.BundleID))
		if bundleID == "" {
			out = append(out, app)
			continue
		}
		idx, ok := byBundleID[bundleID]
		if !ok {
			byBundleID[bundleID] = len(out)
			out = append(out, app)
			continue
		}
		if appScanPreferenceRank(app.Path, home) < appScanPreferenceRank(out[idx].Path, home) {
			out[idx] = app
		}
	}
	return out
}

// hiddenAppBundle reports a bundle whose name starts with a dot, such as the
// .Aegis-backup-1.app copy a manual reinstall leaves beside Aegis.app.
func hiddenAppBundle(path string) bool {
	return strings.HasPrefix(filepath.Base(filepath.Clean(path)), ".")
}

// appScanPreferenceRank orders copies that share a bundle ID, lowest first.
// A hidden bundle ranks below every visible one wherever it sits, so the menu
// lists the live app rather than a backup; one with no visible twin stays.
func appScanPreferenceRank(path, home string) int {
	cleaned := filepath.Clean(path)
	roots := expandedAppScanRoots(home)
	hidden := 0
	if hiddenAppBundle(cleaned) {
		hidden = len(roots)*2 + 1
	}
	for i, root := range roots {
		if appPathIsDirectChildOfRoot(cleaned, root) {
			return hidden + i
		}
	}
	for i, root := range roots {
		if pathIsWithinRoot(cleaned, root) {
			return hidden + len(roots) + i
		}
	}
	return hidden + len(roots)*2
}

func expandedAppScanRoots(home string) []string {
	roots := make([]string, 0, len(defaultAppDirs))
	for _, dir := range defaultAppDirs {
		root := dir
		if strings.HasPrefix(root, "~") && home != "" {
			root = filepath.Join(home, root[1:])
		}
		roots = append(roots, filepath.Clean(root))
	}
	return roots
}

func appPathIsDirectChildOfRoot(path, root string) bool {
	rel, ok := relativePathWithinRoot(path, root)
	if !ok || rel == "." || strings.Contains(rel, string(os.PathSeparator)) {
		return false
	}
	return strings.HasSuffix(strings.ToLower(rel), ".app")
}

func pathIsWithinRoot(path, root string) bool {
	_, ok := relativePathWithinRoot(path, root)
	return ok
}

func relativePathWithinRoot(path, root string) (string, bool) {
	if root == "" {
		return "", false
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return rel, true
}

// readLastUsedEpoch returns the bundle's Spotlight kMDItemLastUsedDate as a
// Unix timestamp. Falls back to the bundle's mtime so freshly scanned items
// never display as "Unknown" forever.
func readLastUsedEpoch(appPath string) int64 {
	cmd := exec.Command("/usr/bin/mdls", "-name", "kMDItemLastUsedDate", "-raw", appPath)
	out, err := cmd.Output()
	if err == nil {
		raw := strings.TrimSpace(string(out))
		if raw != "" && raw != "(null)" {
			// mdls prints e.g. "2024-08-13 09:31:22 +0000".
			if t, err := time.Parse("2006-01-02 15:04:05 -0700", raw); err == nil {
				if epoch := t.Unix(); epoch > epochFloor {
					return epoch
				}
			}
		}
	}
	if info, err := os.Stat(appPath); err == nil {
		if epoch := info.ModTime().Unix(); epoch > epochFloor {
			return epoch
		}
	}
	return 0
}

// epochFloor rejects clearly bogus timestamps (e.g. 2001-01-01 default).
const epochFloor int64 = 978307200

// FormatLastUsed turns a Unix timestamp into a short human-readable phrase.
func FormatLastUsed(epoch int64) string {
	if epoch <= 0 {
		return "Unknown"
	}
	days := int((time.Now().Unix() - epoch) / 86400)
	if days < 0 {
		days = 0
	}
	switch {
	case days == 0:
		return "Today"
	case days == 1:
		return "Yesterday"
	case days < 7:
		return fmt.Sprintf("%d days ago", days)
	case days < 30:
		w := days / 7
		if w == 1 {
			return "1 week ago"
		}
		return fmt.Sprintf("%d weeks ago", w)
	case days < 365:
		m := days / 30
		if m == 1 {
			return "1 month ago"
		}
		return fmt.Sprintf("%d months ago", m)
	default:
		y := days / 365
		if y == 1 {
			return "1 year ago"
		}
		return fmt.Sprintf("%d years ago", y)
	}
}

// isProtectedAppPath skips Apple system bundles that should never be touched.
func isProtectedAppPath(path string) bool {
	if appPathStringIsProtected(path) {
		return true
	}
	if target := symlinkTargetPath(path); target != "" && appPathStringIsProtected(target) {
		return true
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil && resolved != "" && resolved != path && appPathStringIsProtected(resolved) {
		return true
	}
	return false
}

func appPathStringIsProtected(path string) bool {
	lower := strings.ToLower(filepath.Clean(path))
	if lower == "/system" || strings.HasPrefix(lower, "/system/") {
		return true
	}
	base := appBundleBaseName(path)
	switch strings.ToLower(base) {
	case "finder", "system preferences", "system settings", "safari",
		"app store", "messages", "facetime", "mail", "contacts",
		"calendar", "reminders", "notes", "maps", "photos", "music",
		"tv", "podcasts", "news", "stocks", "voice memos",
		"home", "find my", "freeform", "shortcuts", "automator",
		"image capture", "preview", "quicktime player", "textedit",
		"calculator", "chess", "dictionary", "stickies", "weather",
		"time machine", "migration assistant", "feedback assistant", "console", "activity monitor",
		"disk utility", "keychain access", "terminal":
		return true
	}
	return false
}

func officialUninstallerVendor(app AppEntry) string {
	bundleID := strings.ToLower(app.BundleID)
	name := strings.ToLower(app.Name)
	pathName := strings.ToLower(appBundleBaseName(app.Path))
	for _, rule := range officialUninstallerRules {
		for _, id := range rule.BundleIDs {
			if bundleID != "" && bundleID == strings.ToLower(id) {
				return rule.Vendor
			}
		}
		for _, prefix := range rule.BundlePrefixes {
			if prefix != "" && strings.HasPrefix(bundleID, strings.ToLower(prefix)) {
				return rule.Vendor
			}
		}
		for _, fragment := range rule.NameFragments {
			fragment = strings.ToLower(fragment)
			if fragment != "" && (strings.Contains(name, fragment) || strings.Contains(pathName, fragment)) {
				return rule.Vendor
			}
		}
	}
	return ""
}

func symlinkTargetPath(path string) string {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return ""
	}
	target, err := os.Readlink(path)
	if err != nil || target == "" {
		return ""
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(path), target)
	}
	return filepath.Clean(target)
}

func readBundleID(appPath string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return readBundleIDWithContext(ctx, appPath)
}

func readBundleIDWithContext(ctx context.Context, appPath string) string {
	plists, _ := bundleInfoPlistCandidates(appPath)
	for _, plist := range plists {
		if id := readBundleIDFromPlist(ctx, plist); id != "" {
			return id
		}
	}
	return ""
}

func readBundleIDFromPlist(ctx context.Context, plist string) string {
	cmd := exec.CommandContext(ctx, "/usr/bin/plutil", "-extract", "CFBundleIdentifier", "raw", plist)
	out, err := cmd.Output()
	id := ""
	if err == nil {
		id = strings.TrimSpace(string(out))
	} else {
		data, readErr := os.ReadFile(plist)
		if readErr == nil && validXMLPlistData(data) {
			id = readXMLPlistStringData(data, "CFBundleIdentifier")
		}
	}
	if id == "(null)" || id == "" {
		return ""
	}
	if !looksLikeBundleID(id) {
		return ""
	}
	return id
}

func readBundleExecutable(appPath string) string {
	plist := filepath.Join(appPath, "Contents", "Info.plist")
	if _, err := os.Stat(plist); err != nil {
		return ""
	}
	cmd := exec.Command("/usr/bin/plutil", "-extract", "CFBundleExecutable", "raw", plist)
	out, err := cmd.Output()
	name := ""
	if err == nil {
		name = strings.TrimSpace(string(out))
	} else {
		name = readXMLPlistString(plist, "CFBundleExecutable")
	}
	if name == "(null)" {
		return ""
	}
	return name
}

func readXMLPlistString(plist, key string) string {
	data, err := os.ReadFile(plist)
	if err != nil {
		return ""
	}
	text := string(data)
	marker := "<key>" + key + "</key>"
	idx := strings.Index(text, marker)
	if idx < 0 {
		return ""
	}
	rest := text[idx+len(marker):]
	start := strings.Index(rest, "<string>")
	if start < 0 {
		return ""
	}
	rest = rest[start+len("<string>"):]
	end := strings.Index(rest, "</string>")
	if end < 0 {
		return ""
	}
	return strings.TrimSpace(rest[:end])
}

func looksLikeBundleID(id string) bool {
	parts := strings.Split(id, ".")
	if len(parts) < 2 {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
		for i, r := range part {
			if i == 0 && !isBundleIDAlphaNum(r) {
				return false
			}
			if !isBundleIDAlphaNum(r) && r != '-' {
				return false
			}
		}
	}
	return true
}

func isBundleIDAlphaNum(r rune) bool {
	return (r >= 'a' && r <= 'z') ||
		(r >= 'A' && r <= 'Z') ||
		(r >= '0' && r <= '9')
}

func bundleIDEqual(id, want string) bool {
	return strings.EqualFold(id, want)
}

// UninstallKeptPath is a matched leftover that uninstall keeps because it
// holds the user's own content rather than app state.
type UninstallKeptPath struct {
	Path   string
	Reason string
}

type protectedUninstallDataRoot struct {
	path   string
	reason string
	// appOwned lists paths inside the root, relative to it, that belong to
	// an app rather than to the user's data: Steam's own client bundle, or
	// the native messaging manifests and extension descriptors other apps
	// install into a browser profile. A cask step may remove them.
	appOwned []string
}

// protectedUninstallDataRoots lists data an uninstall keeps because it is
// the user's own content rather than app state, following Mole's personal
// data review: game and save libraries, virtual machines and Windows
// bottles, browser profiles, and the few stores that live under Caches.
func protectedUninstallDataRoots(home string) []protectedUninstallDataRoot {
	support := filepath.Join(home, "Library", "Application Support")
	caches := filepath.Join(home, "Library", "Caches")
	containers := filepath.Join(home, "Library", "Containers")
	roots := []protectedUninstallDataRoot{
		// Steam's name match reaches this folder, which holds the installed
		// game library (steamapps) and local saves (userdata). The steam
		// cask's zap lists it too.
		{path: filepath.Join(support, "Steam"), reason: "the Steam library with installed games and saves", appOwned: []string{"Steam.AppBundle"}},
		{path: filepath.Join(containers, "com.utmapp.UTM"), reason: "UTM's virtual machines"},
		{path: filepath.Join(support, "VirtualBuddy"), reason: "VirtualBuddy's virtual machines"},
		{path: filepath.Join(support, "CrossOver"), reason: "CrossOver bottles with installed Windows apps"},
		{path: filepath.Join(containers, "com.isaacmarovitz.Whisky"), reason: "Whisky bottles with installed Windows apps"},
		{path: filepath.Join(caches, "Buzz"), reason: "Buzz's Whisper models and plugins"},
		{path: filepath.Join(caches, "com.spotify.client"), reason: "Spotify's offline music"},
		{path: filepath.Join(caches, "com.raycast.macos"), reason: "Raycast's clipboard history"},
		{path: filepath.Join(caches, "MullvadBrowser"), reason: "the Mullvad Browser profile"},
	}
	for _, name := range []string{
		"OpenEmu", "Dolphin", "PCSX2", "RetroArch", "PrismLauncher", "minecraft", "Citra",
		"Cemu", "Ryujinx", "PPSSPP", "RPCS3", "MultiMC", "ATLauncher",
	} {
		roots = append(roots, protectedUninstallDataRoot{path: filepath.Join(support, name), reason: "game libraries and saves"})
	}
	browserIntegrations := []string{"NativeMessagingHosts", "External Extensions"}
	for _, name := range []string{
		"Google/Chrome", "Google/Chrome Beta", "Google/Chrome Dev", "Google/Chrome Canary",
		"Microsoft Edge", "Microsoft Edge Beta", "Microsoft Edge Dev", "Microsoft Edge Canary",
		"com.operasoftware.Opera", "com.operasoftware.OperaGX", "com.operasoftware.OperaNext",
		"com.operasoftware.OperaDeveloper", "Chromium", "Vivaldi", "Arc", "Firefox", "zen",
	} {
		roots = append(roots, protectedUninstallDataRoot{path: filepath.Join(support, filepath.FromSlash(name)), reason: "browser profiles with passwords, bookmarks, and history", appOwned: browserIntegrations})
	}
	var braveIntegrations []string
	for _, channel := range []string{"Brave-Browser", "Brave-Browser-Beta", "Brave-Browser-Nightly", "Brave-Origin", "Brave-Origin-Beta", "Brave-Origin-Nightly"} {
		for _, integration := range browserIntegrations {
			braveIntegrations = append(braveIntegrations, channel+"/"+integration)
		}
	}
	roots = append(roots, protectedUninstallDataRoot{path: filepath.Join(support, "BraveSoftware"), reason: "browser profiles with passwords, bookmarks, and history", appOwned: braveIntegrations})
	return roots
}

// protectedUninstallData reports the protected root that path is, lies
// inside, or holds, compared case-insensitively like the default APFS volume.
func protectedUninstallData(path string) (UninstallKeptPath, bool) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return UninstallKeptPath{}, false
	}
	path = filepath.Clean(path)
	for _, root := range protectedUninstallDataRoots(home) {
		rootPath := filepath.Clean(root.path)
		if pathAtOrBelowFold(path, rootPath) {
			return UninstallKeptPath{Path: rootPath, Reason: root.reason}, true
		}
		if pathAtOrBelowFold(rootPath, path) {
			return UninstallKeptPath{Path: path, Reason: "holding " + root.reason}, true
		}
	}
	return UninstallKeptPath{}, false
}

// leftoverFamily describes the other installed builds of an app that its
// leftovers may also belong to.
type leftoverFamily struct {
	// names are the family's base-name leftover names, lowercased, set only
	// while a build sharing the base name is installed.
	names []string
	// extendedIDs are installed builds' bundle IDs that strictly extend the
	// selected app's; a leftover named with one belongs to that build.
	extendedIDs []string
}

func leftoverFamilyFromScan(app AppEntry, scan uninstallSiblingScan) leftoverFamily {
	family := leftoverFamily{extendedIDs: scan.ExtendedIDs}
	if scan.NameFamily {
		family.names = familyNameVariants(app.Name)
	}
	return family
}

// keeps reports whether path is a leftover another installed build uses.
func (f leftoverFamily) keeps(path string) bool {
	base := filepath.Base(path)
	for _, id := range f.extendedIDs {
		if nameHasBundleIDBoundary(base, id) {
			return true
		}
	}
	leaf := strings.ToLower(base)
	leaf = strings.TrimSuffix(leaf, ".savedstate")
	leaf = strings.TrimSuffix(leaf, ".plist")
	return containsString(f.names, leaf)
}

type relatedPathSet struct {
	paths      []string
	keptData   []UninstallKeptPath
	familyKept []string
}

// FindRelatedPaths returns every cleanup candidate for the given app.
// Includes the bundle itself, then standard ~/Library subdirectories that
// match by bundle id or app basename. Paths are de-duplicated and ordered.
func FindRelatedPaths(app AppEntry) []string {
	return findRelatedPaths(app, leftoverFamily{}).paths
}

// findRelatedPaths is FindRelatedPaths that leaves out what protected folders
// and the app's other installed builds keep, and reports both.
func findRelatedPaths(app AppEntry, family leftoverFamily) relatedPathSet {
	home, _ := os.UserHomeDir()
	if home == "" {
		return relatedPathSet{paths: []string{app.Path}}
	}

	paths := []string{app.Path}
	add := func(p string) {
		if p == "" {
			return
		}
		paths = append(paths, p)
	}

	for _, root := range userLibraryLeftoverRoots(home) {
		if app.BundleID != "" {
			matchBundleIDInDir(root, app.BundleID, &paths)
		}
		for _, p := range matchLiteralNamesInDir(root, displayNameLeftoverNames(home, root, app)) {
			if nameTokenLeftoverAllowed(p, app) {
				paths = append(paths, p)
			}
		}
	}
	// Builds of one family often share a data folder for an extended name
	// and an executable name, which crash reports are keyed by, so while
	// another build with the base name is installed those stay as well.
	if len(family.names) == 0 {
		matchBundleLeafExactPaths(home, app, &paths)
		matchDiagnosticReports(app, &paths)
		matchCrashReporterPlists(app, &paths)
	}
	matchVSCodePaths(app, &paths)

	// Embedded helper bundles (XPC services, app extensions, and login-item
	// .app helpers) frequently carry their own bundle id and write their own
	// ~/Library data, which a primary-bundle-id match would miss. Match those
	// leftovers by exact embedded bundle id only, so cleanup stays scoped to
	// the app's own helper data.
	for _, embeddedID := range discoverEmbeddedBundleIDs(app.Path, app.BundleID) {
		matchBundleIDLeftovers(home, embeddedID, &paths)
	}

	// Preferences: <bundleID>.plist + ByHost variants
	prefDir := filepath.Join(home, "Library", "Preferences")
	if app.BundleID != "" {
		add(filepath.Join(prefDir, app.BundleID+".plist"))
		matchBundleIDInDir(filepath.Join(prefDir, "ByHost"), app.BundleID, &paths)
	}

	// LaunchAgents: <bundleID>.plist or an agent whose program lives in the
	// bundle. Labels and text mentions alone do not prove ownership.
	matchOwnedLaunchAgents(context.Background(), home, newLaunchAgentOwner(app), &paths)

	// Cookies + HTTPStorages binarycookies
	cookies := filepath.Join(home, "Library", "Cookies")
	if app.BundleID != "" {
		add(filepath.Join(cookies, app.BundleID+".binarycookies"))
	}

	// Keep only existing paths and dedupe.
	seen := map[string]bool{}
	keptSeen := map[string]bool{}
	var out []string
	var kept []UninstallKeptPath
	var familyKept []string
	for _, p := range paths {
		if p == "" || isHomeConfigPath(p) || isSharedDeveloperRoot(p) || seen[p] {
			continue
		}
		seen[p] = true
		if _, err := os.Lstat(p); err != nil {
			continue
		}
		if item, ok := protectedUninstallData(p); ok {
			if !keptSeen[item.Path] {
				keptSeen[item.Path] = true
				kept = append(kept, item)
			}
			continue
		}
		if p != app.Path && family.keeps(p) {
			familyKept = append(familyKept, p)
			continue
		}
		out = append(out, p)
	}

	return relatedPathSet{paths: out, keptData: kept, familyKept: familyKept}
}

// leftoverNameToken returns the app bundle name used for literal leftover
// names in shared ~/Library roots, or "" when the name is too short to
// identify the app's data without hitting unrelated entries.
func leftoverNameToken(app AppEntry) string {
	name := strings.TrimSpace(app.Name)
	if utf8.RuneCountInString(name) < 3 {
		return ""
	}
	return name
}

// displayNameLeftoverNames returns the literal entry names root may hold for
// the app's name. Only Application Support, Caches, Logs, and Saved
// Application State are keyed by name. Containers, Group Containers,
// Application Scripts, HTTPStorages, and WebKit are keyed by bundle ID; a
// name token there is usually a vendor or another product's ID component.
// A name that merely starts or contains the app's name ("Telegram Desktop"
// for "Telegram") belongs to another product and is never derived here.
func displayNameLeftoverNames(home, root string, app AppEntry) []string {
	name := leftoverNameToken(app)
	if name == "" {
		return nil
	}
	compact := []string{name}
	spaced := strings.Contains(name, " ")
	if spaced {
		compact = append(compact, strings.ReplaceAll(name, " ", ""))
	}
	library := filepath.Join(home, "Library")
	switch filepath.Clean(root) {
	case filepath.Join(library, "Application Support"):
		if !spaced {
			return compact
		}
		return append(compact, strings.ReplaceAll(name, " ", "_"), strings.ReplaceAll(name, " ", "-"))
	case filepath.Join(library, "Caches"), filepath.Join(library, "Logs"):
		return compact
	case filepath.Join(library, "Saved Application State"):
		states := make([]string, 0, len(compact))
		for _, variant := range compact {
			states = append(states, variant+".savedState")
		}
		return states
	}
	return nil
}

// matchLiteralNamesInDir returns entries of dir whose names equal one of
// names, compared case-insensitively like the default APFS volume.
func matchLiteralNamesInDir(dir string, names []string) []string {
	if len(names) == 0 {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, entry := range entries {
		for _, name := range names {
			if strings.EqualFold(entry.Name(), name) {
				out = append(out, filepath.Join(dir, entry.Name()))
				break
			}
		}
	}
	return out
}

// bundleLeafDataDirVariants derives narrowly evidenced literal data-directory
// names from the final Bundle ID component. Some apps extend their display
// name there (AyuGram -> AyuGramDesktop) while keeping that extended name for
// their data directory. The leaf must extend this app's own name at a clear
// word boundary; a leaf naming another product must never become a candidate.
func bundleLeafDataDirVariants(app AppEntry) []string {
	if !looksLikeBundleID(app.BundleID) {
		return nil
	}
	appName := strings.TrimSpace(app.Name)
	if utf8.RuneCountInString(appName) < 3 {
		return nil
	}
	parts := strings.Split(app.BundleID, ".")
	bundleLeaf := parts[len(parts)-1]
	if len(bundleLeaf) < 8 || strings.EqualFold(bundleLeaf, appName) || !hasLowerUpperTransition(bundleLeaf) {
		return nil
	}
	appNameNoSpaces := strings.ReplaceAll(appName, " ", "")
	if utf8.RuneCountInString(appNameNoSpaces) < 3 || len(appNameNoSpaces) >= len(bundleLeaf) {
		return nil
	}
	if !strings.EqualFold(bundleLeaf[:len(appNameNoSpaces)], appNameNoSpaces) {
		return nil
	}
	rest := bundleLeaf[len(appNameNoSpaces):]
	if rest == "" || !isASCIIUpperOrDigit(rest[0]) {
		return nil
	}
	return uniqueStrings([]string{
		bundleLeaf,
		appName + " " + splitCamelASCII(rest),
	})
}

func hasLowerUpperTransition(value string) bool {
	for i := 1; i < len(value); i++ {
		if value[i-1] >= 'a' && value[i-1] <= 'z' && value[i] >= 'A' && value[i] <= 'Z' {
			return true
		}
	}
	return false
}

func isASCIIUpperOrDigit(value byte) bool {
	return (value >= 'A' && value <= 'Z') || (value >= '0' && value <= '9')
}

func splitCamelASCII(value string) string {
	var out strings.Builder
	out.Grow(len(value) + 4)
	for i := 0; i < len(value); i++ {
		current := value[i]
		if i > 0 && current >= 'A' && current <= 'Z' {
			previous := value[i-1]
			nextIsLower := i+1 < len(value) && value[i+1] >= 'a' && value[i+1] <= 'z'
			if (previous >= 'a' && previous <= 'z') ||
				(previous >= '0' && previous <= '9') ||
				(previous >= 'A' && previous <= 'Z' && nextIsLower) {
				out.WriteByte(' ')
			}
		}
		out.WriteByte(current)
	}
	return out.String()
}

func matchBundleLeafExactPaths(home string, app AppEntry, out *[]string) {
	for _, variant := range bundleLeafDataDirVariants(app) {
		paths := []string{
			filepath.Join(home, "Library", "Application Support", variant),
			filepath.Join(home, "Library", "Caches", variant),
			filepath.Join(home, "Library", "Logs", variant),
			filepath.Join(home, "Library", "Preferences", variant+".plist"),
			filepath.Join(home, "Library", "Saved Application State", variant+".savedState"),
		}
		for _, path := range paths {
			if !shouldProtectCleanPath(path) {
				*out = append(*out, path)
			}
		}
	}
}

// nameTokenLeftoverAllowed guards literal name-variant matches against
// trashing data that belongs to a different app or to protected user data.
// Bundle-ID matches are precise and do not pass through this check.
func nameTokenLeftoverAllowed(path string, app AppEntry) bool {
	if isVSCodeDataDir(path) && !isVSCodeStableApp(app) && !isVSCodeInsidersApp(app) {
		return false
	}
	if strings.EqualFold(filepath.Base(path), strings.TrimSpace(app.Name)) {
		return true
	}
	return !shouldProtectCleanPath(path)
}

// isVSCodeDataDir reports whether path is one of Visual Studio Code's known
// Application Support directories, whose names collide with generic app
// names like "Code".
func isVSCodeDataDir(path string) bool {
	home, _ := os.UserHomeDir()
	if home == "" {
		return false
	}
	if filepath.Dir(filepath.Clean(path)) != filepath.Join(home, "Library", "Application Support") {
		return false
	}
	base := filepath.Base(path)
	return strings.EqualFold(base, "Code") || strings.EqualFold(base, "Code - Insiders")
}

func isVSCodeStableApp(app AppEntry) bool {
	return bundleIDEqual(app.BundleID, "com.microsoft.VSCode") || strings.EqualFold(app.Name, "Visual Studio Code")
}

func isVSCodeInsidersApp(app AppEntry) bool {
	return bundleIDEqual(app.BundleID, "com.microsoft.VSCodeInsiders") || strings.EqualFold(app.Name, "Visual Studio Code - Insiders")
}

func matchVSCodePaths(app AppEntry, out *[]string) {
	home, _ := os.UserHomeDir()
	if home == "" {
		return
	}

	stable := isVSCodeStableApp(app)
	insiders := isVSCodeInsidersApp(app)
	if !stable && !insiders {
		return
	}
	add := func(p string) {
		*out = append(*out, p)
	}
	if insiders {
		add(filepath.Join(home, ".vscode-insiders"))
		add(filepath.Join(home, "Library", "Application Support", "Code - Insiders"))
		add(filepath.Join(home, "Library", "Caches", "com.microsoft.VSCodeInsiders"))
		add(filepath.Join(home, "Library", "Caches", "com.microsoft.VSCodeInsiders.ShipIt"))
		return
	}
	add(filepath.Join(home, ".vscode"))
	add(filepath.Join(home, "Library", "Application Support", "Code"))
	add(filepath.Join(home, "Library", "Caches", "com.microsoft.VSCode"))
	add(filepath.Join(home, "Library", "Caches", "com.microsoft.VSCode.ShipIt"))
}

// matchBundleIDInDir appends entries of dir whose names carry bundleID as a
// complete dot-delimited run. That covers the ID itself, helper data such as
// <id>.ShipIt or <id>.<UUID>.plist, and qualified names such as
// TEAMID.<id>.widgets or group.<id>. Vendors reuse one Team ID and domain
// prefix across products, so a shared prefix, or the ID extended with a
// hyphen or underscore (another product), never matches.
func matchBundleIDInDir(dir, bundleID string, out *[]string) {
	if !looksLikeBundleID(bundleID) {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if nameHasBundleIDBoundary(entry.Name(), bundleID) {
			*out = append(*out, filepath.Join(dir, entry.Name()))
		}
	}
}

// nameHasBundleIDBoundary reports whether name contains bundleID, compared
// ASCII case-insensitively, with a dot or the end of the name on both sides.
func nameHasBundleIDBoundary(name, bundleID string) bool {
	if !looksLikeBundleID(bundleID) {
		return false
	}
	name = asciiLower(name)
	id := asciiLower(bundleID)
	for start := 0; start <= len(name)-len(id); {
		idx := strings.Index(name[start:], id)
		if idx < 0 {
			return false
		}
		idx += start
		end := idx + len(id)
		if (idx == 0 || name[idx-1] == '.') && (end == len(name) || name[end] == '.') {
			return true
		}
		start = idx + 1
	}
	return false
}

// asciiLower lowercases ASCII letters only, so non-ASCII names cannot fold
// into an ASCII bundle ID.
func asciiLower(value string) string {
	out := []byte(value)
	for i, ch := range out {
		if ch >= 'A' && ch <= 'Z' {
			out[i] = ch + ('a' - 'A')
		}
	}
	return string(out)
}

func matchDiagnosticReports(app AppEntry, out *[]string) {
	home, _ := os.UserHomeDir()
	if home == "" {
		return
	}
	dir := filepath.Join(home, "Library", "Logs", "DiagnosticReports")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	prefixes := diagnosticReportPrefixes(app)
	if len(prefixes) == 0 {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !diagnosticReportNameMatches(name, prefixes) {
			continue
		}
		*out = append(*out, filepath.Join(dir, name))
	}
}

// isSharedRuntimeExecutable reports whether name is a runtime executable that
// many apps ship unrenamed. Every such Electron app reports crashes as
// Electron-*.ips and runs as a process named Electron, so the name identifies
// no particular app.
func isSharedRuntimeExecutable(name string) bool {
	return strings.EqualFold(strings.TrimSpace(name), "electron")
}

// identifyingBundleExecutable returns the bundle executable unless it is a
// shared runtime name; callers then fall back to the app's own name.
func identifyingBundleExecutable(appPath string) string {
	if executable := readBundleExecutable(appPath); !isSharedRuntimeExecutable(executable) {
		return executable
	}
	return ""
}

func diagnosticReportPrefixes(app AppEntry) []string {
	values := []string{
		identifyingBundleExecutable(app.Path),
		strings.ReplaceAll(app.Name, " ", ""),
	}
	prefixes := []string{}
	seen := map[string]bool{}
	for _, value := range values {
		value = strings.TrimSpace(value)
		// The Electron runtime app itself has no reports of its own to claim.
		if len(value) < 2 || isSharedRuntimeExecutable(value) {
			continue
		}
		value = strings.ToLower(value)
		if seen[value] {
			continue
		}
		seen[value] = true
		prefixes = append(prefixes, value)
	}
	return prefixes
}

func diagnosticReportNameMatches(name string, prefixes []string) bool {
	lower := strings.ToLower(name)
	switch filepath.Ext(lower) {
	case ".ips", ".crash", ".spin", ".diag":
	default:
		return false
	}
	for _, prefix := range prefixes {
		if strings.HasPrefix(lower, prefix+".") || strings.HasPrefix(lower, prefix+"_") || strings.HasPrefix(lower, prefix+"-") {
			return true
		}
	}
	return false
}

func matchCrashReporterPlists(app AppEntry, out *[]string) {
	home, _ := os.UserHomeDir()
	if home == "" {
		return
	}
	dir := filepath.Join(home, "Library", "Application Support", "CrashReporter")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	prefixes := crashReporterPrefixes(app)
	if len(prefixes) == 0 {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || !crashReporterNameMatches(entry.Name(), prefixes) {
			continue
		}
		*out = append(*out, filepath.Join(dir, entry.Name()))
	}
}

func crashReporterPrefixes(app AppEntry) []string {
	values := []string{
		app.Name,
		strings.ReplaceAll(app.Name, " ", ""),
		identifyingBundleExecutable(app.Path),
	}
	prefixes := []string{}
	seen := map[string]bool{}
	for _, value := range values {
		value = strings.TrimSpace(value)
		if len(value) < 3 || isSharedRuntimeExecutable(value) {
			continue
		}
		value = strings.ToLower(value)
		if seen[value] {
			continue
		}
		seen[value] = true
		prefixes = append(prefixes, value)
	}
	return prefixes
}

func crashReporterNameMatches(name string, prefixes []string) bool {
	lower := strings.ToLower(name)
	if filepath.Ext(lower) != ".plist" {
		return false
	}
	for _, prefix := range prefixes {
		if strings.HasPrefix(lower, prefix+"_") {
			return true
		}
	}
	return false
}

// UninstallApp moves the bundle and all related files for one app to Trash.
// If dryRun is true, no files are touched and Files lists what would be
// moved. For Homebrew casks, the real run records the same preflight cleanup
// plan for paths that Homebrew removes before Bloom can move remaining
// leftovers itself.
//
// Order matters for Homebrew casks: brew must be invoked BEFORE the .app
// bundle is deleted so it can detect its own artifact and clean its
// receipt under Caskroom. Otherwise `brew list --cask` would still
// report the cask as installed.
func UninstallApp(ctx context.Context, runner Runner, app AppEntry, dryRun bool) UninstallResult {
	res := UninstallResult{App: app}
	if app.Path == "" {
		res.Err = errors.New("missing app path")
		return res
	}
	selectedIdentity := cleanPathIdentity(app.Path)
	if selectedIdentity == "" {
		res.Err = fmt.Errorf("app bundle not found: %s", app.Path)
		return res
	}
	identityAnchor, err := pinUninstallAppIdentity(app.Path, selectedIdentity)
	if err != nil {
		res.Err = fmt.Errorf("could not secure app bundle identity: %w", err)
		return res
	}
	if identityAnchor != nil {
		defer identityAnchor.Close()
	}
	boundBundleID := readBundleID(app.Path)
	if boundBundleID != "" {
		app.BundleID = boundBundleID
		res.App = app
	}
	if vendor := officialUninstallerVendor(app); vendor != "" {
		res.Err = fmt.Errorf("requires the official %s uninstaller", vendor)
		return res
	}

	siblingScan := scanUninstallBundleSiblings(ctx, app)
	applyUninstallSiblingScan(&res, siblingScan)
	sharedBundleData := res.SharedBundleSibling || res.SharedBundleUncertain
	family := leftoverFamilyFromScan(app, siblingScan)

	cask := detectHomebrewCask(ctx, runner, app)
	res.BrewCask = cask
	if cask != "" && sharedBundleData {
		res.Err = sharedBundleZapRefusal(app, res)
		return res
	}
	// A channel build's cask zaps the stable build's folders and preferences
	// and the other way round, so --zap must not run while one is installed.
	if cask != "" && len(res.FamilyBuilds) > 0 {
		res.Err = familyZapRefusal(res.FamilyBuilds)
		return res
	}
	if cask != "" {
		zapReach, err := caskZapDecision(ctx, runner, cask)
		if err != nil {
			res.Err = err
			return res
		}
		res.skipZap(zapReach)
	}

	var paths []string
	loginItemHelpers := []string(nil)
	if sharedBundleData {
		// Bundle-ID data, launch services, login items, and Dock entries may be
		// shared by the surviving copy. Only the explicitly selected bundle is
		// safe to move in this mode.
		paths = nil
		if !isHomeConfigPath(app.Path) {
			paths = append(paths, app.Path)
		}
	} else {
		related := findRelatedPaths(app, family)
		paths, res.KeptData, res.FamilyKept = related.paths, related.keptData, related.familyKept
		loginItemHelpers = discoverLoginItemHelperBundleIDs(app.Path)
		// The cask's zap reaches the same folders by name, so a protected
		// folder that Bloom's own rules matched must not meet --zap either.
		if cask != "" {
			res.skipZap(res.KeptData)
		}
	}
	pathSizes := make(map[string]int64, len(paths))
	appBundlePlanned := false
	// Planned LaunchAgent plists are bound to the identity, and the launchd
	// program, that proved ownership while the bundle still exists; one
	// replaced or rewritten before its final move stays in place.
	type plannedLaunchAgent struct {
		identity string
		program  string
	}
	launchAgentOwner := newLaunchAgentOwner(app)
	launchAgents := map[string]plannedLaunchAgent{}
	home, _ := os.UserHomeDir()
	for _, p := range paths {
		pathSizes[p] = plannedPathSizeKB(ctx, p)
		if p == app.Path {
			appBundlePlanned = true
		}
		if home != "" && filepath.Dir(p) == userLaunchAgentsDir(home) {
			identity := cleanPathIdentity(p)
			owned, program := launchAgentOwner.ownership(ctx, p)
			if !owned || identity == "" || cleanPathIdentity(p) != identity {
				identity = ""
			}
			launchAgents[p] = plannedLaunchAgent{identity: identity, program: program}
		}
	}

	if dryRun && cask != "" {
		res.BrewRemoved = true
	}

	if !dryRun {
		if !uninstallAppIdentityMatches(app, selectedIdentity, boundBundleID) {
			res.Err = errors.New("app bundle changed during uninstall; retry after rescanning")
			return res
		}
		liveSiblingScan := scanUninstallBundleSiblings(ctx, app)
		if !sharedBundleData && (len(liveSiblingScan.Paths) > 0 || !liveSiblingScan.Complete || familyScanAddsBuilds(siblingScan, liveSiblingScan)) {
			applyUninstallSiblingScan(&res, liveSiblingScan)
			res.Err = errors.New("installed app copies changed during uninstall; retry to review the safer plan")
			return res
		}
		applyUninstallSiblingScan(&res, liveSiblingScan)

		liveCask := detectHomebrewCask(ctx, runner, app)
		if liveCask != cask {
			res.Err = errors.New("Homebrew cask ownership changed during uninstall; retry after rescanning")
			return res
		}
		if cask != "" && (res.SharedBundleSibling || res.SharedBundleUncertain) {
			res.Err = sharedBundleZapRefusal(app, res)
			return res
		}
		if cask != "" && len(res.FamilyBuilds) > 0 {
			res.Err = familyZapRefusal(res.FamilyBuilds)
			return res
		}
		if cask != "" {
			zapReach, err := caskZapDecision(ctx, runner, cask)
			if err != nil {
				res.Err = err
				return res
			}
			res.skipZap(zapReach)
			if liveKept := findRelatedPaths(app, family).keptData; len(liveKept) > 0 {
				res.KeptData = liveKept
				res.skipZap(liveKept)
			}
		}

		if !sharedBundleData {
			res.StillRunning = stopApp(ctx, runner, app, siblingScan.FamilyExecutables)
		}
		if cask != "" {
			// Quitting the app can take its whole save window and may write
			// files the zap would then take, such as a document saved from
			// the save prompt, so the stanzas are judged again right before
			// brew runs. A zap left out at plan time stays out.
			zapReach, err := caskZapDecision(ctx, runner, cask)
			if err != nil {
				res.Err = err
				return res
			}
			res.skipZap(zapReach)
			// Homebrew's own record decides, not its exit status. A cask it no
			// longer lists is gone. One it still lists, or a list that cannot
			// be read, means brew could not run or stopped part way; moving
			// the bundle anyway would leave a receipt that a later
			// brew upgrade --cask can reinstall the app from.
			out := runner.Run(ctx, "brew", brewCaskUninstallArgs(cask, !res.ZapSkipped)...)
			listed, listErr := brewCaskListed(ctx, runner, cask)
			if listErr != nil || listed {
				res.Err = brewCaskUninstallError(cask, out, listErr)
				return res
			}
			res.BrewRemoved = true
		}
	}

	recordRemovedPath := func(p string, size int64) {
		res.Files = append(res.Files, p)
		if size > 0 {
			res.RemovedKB += size
		}
		if !dryRun && p == app.Path {
			res.AppRemoved = true
		}
	}
	recordBloomMovedPath := func(p string, size int64) {
		recordRemovedPath(p, size)
		res.Moved = append(res.Moved, UninstallMovedPath{Path: p, SizeKB: size})
	}
	moveAppBundle := func() bool {
		if !appBundlePlanned {
			return false
		}
		size := pathSizes[app.Path]
		if _, err := os.Lstat(app.Path); err != nil {
			// brew uninstall may have already removed paths from the preflight plan.
			if res.BrewRemoved {
				recordRemovedPath(app.Path, size)
			}
			return res.AppRemoved
		}
		if err := moveAppBundleToTrash(ctx, runner, app.Path, selectedIdentity); err != nil {
			res.Failed = append(res.Failed, app.Path)
			return false
		}
		recordBloomMovedPath(app.Path, size)
		return true
	}
	// An updater or a quick reinstall can put the app back the moment its
	// bundle leaves, and from then on the data and registrations at its path
	// belong to that copy. Each later step asks first; a probe that cannot
	// rule out a copy counts as one, and the first answer other than an
	// empty path sticks.
	appPathClear := func() bool {
		if res.AppReturned || res.AppPathErr != nil {
			return false
		}
		err := appPathStillEmpty(app.Path)
		res.noteAppPathCheck(err)
		return err == nil
	}
	moveLeftoverPath := func(p string) {
		size := pathSizes[p]
		if _, err := os.Lstat(p); err != nil {
			// brew uninstall may have already removed paths from the preflight plan.
			if res.BrewRemoved {
				recordRemovedPath(p, size)
			}
			return
		}
		expectedIdentity := ""
		if planned, ok := launchAgents[p]; ok {
			if planned.identity == "" || cleanPathIdentity(p) != planned.identity ||
				!launchAgentOwner.stillOwns(ctx, p, planned.program) {
				res.Failed = append(res.Failed, p)
				return
			}
			expectedIdentity = planned.identity
		}
		if err := movePathToTrashStubbornGuarded(ctx, runner, p, expectedIdentity, appPathClear); err != nil {
			// A leftover kept for a returned app was not a failed move.
			if !errors.Is(err, errTrashMoveStopped) {
				res.Failed = append(res.Failed, p)
				if trashMoveRefusedByMacOS(err) {
					res.Denied = append(res.Denied, p)
				}
			}
			return
		}
		recordBloomMovedPath(p, size)
	}

	if dryRun {
		for _, p := range paths {
			recordRemovedPath(p, pathSizes[p])
		}
	} else {
		// The app bundle is the gate for Bloom-managed cleanup: if it cannot
		// be moved, leave related sandbox/support files in place so the app is
		// not left half-uninstalled.
		if !moveAppBundle() {
			res.Err = errors.New("app bundle was not removed; skipped related files to avoid partial uninstall")
			return res
		}
		if uninstallBundleMovedHook != nil {
			uninstallBundleMovedHook(app.Path)
		}
		for _, p := range paths {
			if p == app.Path {
				continue
			}
			if !appPathClear() {
				break
			}
			moveLeftoverPath(p)
		}
	}

	// Login items, helper agents, and the LaunchServices record are keyed by
	// the app's path and identity, so a copy that came back keeps them. A
	// step can wait seconds on another process, so each one asks again.
	if !dryRun && res.AppRemoved {
		if !sharedBundleData {
			// Login items are matched by name, which a same-named build
			// installed elsewhere would answer to as well.
			if appPathClear() && !familyBuildNamed(res.FamilyBuilds, app.Name) {
				removeLoginItem(ctx, runner, app)
			}
			bootoutLoginItemHelpers(ctx, runner, loginItemHelpers, appPathClear)
		}
		if appPathClear() {
			unregisterLaunchServices(ctx, runner, app.Path)
		}
	}

	if !dryRun && !res.AppRemoved {
		res.Err = errors.New("app bundle was not removed; skipped related files to avoid partial uninstall")
	} else if len(res.Failed) > 0 && len(res.Files) == 0 && !res.BrewRemoved {
		res.Err = fmt.Errorf("nothing removed (%d failures)", len(res.Failed))
	}
	return res
}

// brewCaskUninstallArgs is Homebrew's uninstall of cask, with --zap unless
// the zap would take data Bloom keeps.
func brewCaskUninstallArgs(cask string, zap bool) []string {
	args := []string{"uninstall", "--cask", "--force"}
	if zap {
		args = append(args, "--zap")
	}
	return append(args, cask)
}

// brewCaskUninstallCommand is the command line Bloom runs, or would run, for
// the app's cask.
func brewCaskUninstallCommand(res UninstallResult) string {
	if res.BrewCask == "" {
		return ""
	}
	return "brew " + strings.Join(brewCaskUninstallArgs(res.BrewCask, !res.ZapSkipped), " ")
}

// BatchUninstall uninstalls a list of apps and then runs shared post-batch
// cleanup once: refresh LaunchServices, remove Dock entries, run
// `brew autoremove` if any cask was removed. Bloom-managed paths are moved to
// Trash; paths that macOS refuses to trash are reported as failures instead of
// being permanently deleted.
func BatchUninstall(ctx context.Context, runner Runner, apps []AppEntry, dryRun bool) BatchSummary {
	var sum BatchSummary
	anyBrew := false
	removedApps := []AppEntry{}
	dockCleanupApps := []AppEntry{}
	dockCleanupResults := []int{}

	for _, app := range apps {
		res := UninstallApp(ctx, runner, app, dryRun)
		sum.Results = append(sum.Results, res)
		if !dryRun {
			logUninstallResult(res)
		}
		sum.TotalRemovedKB += res.RemovedKB
		if res.Err == nil && (dryRun || res.AppRemoved) {
			removedApps = append(removedApps, res.App)
			if !res.SharedBundleSibling && !res.SharedBundleUncertain && !res.AppReturned && res.AppPathErr == nil {
				dockCleanupApps = append(dockCleanupApps, res.App)
				dockCleanupResults = append(dockCleanupResults, len(sum.Results)-1)
			}
		}
		if res.BrewRemoved {
			anyBrew = true
		}
	}
	if dryRun {
		sum.BrewAutoremove = anyBrew
		return sum
	}
	if len(dockCleanupApps) > 0 {
		// An app put back while the rest of the batch ran keeps its tiles,
		// and its summary says why.
		for n, err := range removeAppsFromDock(ctx, runner, dockCleanupApps) {
			sum.Results[dockCleanupResults[n]].noteAppPathCheck(err)
		}
	}
	if len(removedApps) > 0 {
		refreshLaunchServices(ctx, runner)
	}
	if anyBrew {
		out := runner.Run(ctx, "brew", "autoremove")
		sum.BrewAutoremove = out.Err == nil
	}
	return sum
}

// removeLoginItem deletes a macOS Login Item entry whose name matches the app.
// Uses System Events via osascript, which is Apple's documented mechanism for
// programmatic Login Items management.
func removeLoginItem(ctx context.Context, runner Runner, app AppEntry) {
	name := strings.ReplaceAll(app.Name, `\`, `\\`)
	name = strings.ReplaceAll(name, `"`, `\"`)
	script := fmt.Sprintf(`tell application "System Events"
		try
			repeat with i from (count of login items) to 1 by -1
				try
					if name of login item i is "%s" then
						delete login item i
					end if
				end try
			end repeat
		end try
	end tell`, name)
	_ = runTeardownStep(ctx, runner, uninstallTeardownStepTimeout, "/usr/bin/osascript", "-e", script)
}

// userLibraryLeftoverRoots lists the standard per-user ~/Library directories
// that app uninstall scanning checks for leftover data.
func userLibraryLeftoverRoots(home string) []string {
	return []string{
		filepath.Join(home, "Library", "Application Support"),
		filepath.Join(home, "Library", "Caches"),
		filepath.Join(home, "Library", "HTTPStorages"),
		filepath.Join(home, "Library", "Containers"),
		filepath.Join(home, "Library", "Group Containers"),
		filepath.Join(home, "Library", "WebKit"),
		filepath.Join(home, "Library", "Logs"),
		filepath.Join(home, "Library", "Saved Application State"),
		filepath.Join(home, "Library", "Application Scripts"),
	}
}

// matchBundleIDLeftovers appends leftover paths that match a single bundle id
// across the standard user Library roots, preferences, ByHost, and cookies.
// Matching requires the complete bundle id on dot boundaries (never a fuzzy
// app name), so it is safe to run for embedded helper/XPC/extension bundle ids
// discovered inside an app. Helper LaunchAgents are found by the ownership
// scan in FindRelatedPaths instead. Non-existent candidates are dropped later
// by FindRelatedPaths.
func matchBundleIDLeftovers(home, bundleID string, out *[]string) {
	if bundleID == "" {
		return
	}
	for _, root := range userLibraryLeftoverRoots(home) {
		matchBundleIDInDir(root, bundleID, out)
	}
	prefDir := filepath.Join(home, "Library", "Preferences")
	*out = append(*out, filepath.Join(prefDir, bundleID+".plist"))
	matchBundleIDInDir(filepath.Join(prefDir, "ByHost"), bundleID, out)
	*out = append(*out, filepath.Join(home, "Library", "Cookies", bundleID+".binarycookies"))
}

// discoverEmbeddedBundleIDs walks an app bundle's Contents for embedded helper
// bundles (XPC services, .appex app extensions, and login-item .app helpers)
// and returns their unique CFBundleIdentifiers. The app's own bundle id and any
// protected ids (Apple system, password managers, security/network tooling) are
// excluded so embedded leftover matching never reaches protected data. Only
// .app helpers nested under Contents/Library/LoginItems are collected; other
// nested .app bundles may be unrelated products and are skipped.
func discoverEmbeddedBundleIDs(appPath, primaryBundleID string) []string {
	if appPath == "" {
		return nil
	}
	contents := filepath.Join(appPath, "Contents")
	if info, err := os.Stat(contents); err != nil || !info.IsDir() {
		return nil
	}
	loginItems := filepath.Join(appPath, "Contents", "Library", "LoginItems") + string(os.PathSeparator)

	const (
		maxDepth   = 12
		maxBundles = 128
		maxDirs    = 4000
	)
	collected := 0
	visited := 0
	seen := map[string]bool{}
	var ids []string

	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		if depth > maxDepth || collected >= maxBundles || visited >= maxDirs {
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		visited++
		for _, entry := range entries {
			if collected >= maxBundles || visited >= maxDirs {
				return
			}
			if !entry.IsDir() {
				continue
			}
			child := filepath.Join(dir, entry.Name())
			switch strings.ToLower(filepath.Ext(entry.Name())) {
			case ".xpc", ".appex":
				collected++
				if id := readBundleID(child); id != "" && !bundleIDEqual(id, primaryBundleID) &&
					!shouldProtectCleanData(id) && !seen[id] {
					seen[id] = true
					ids = append(ids, id)
				}
			case ".app":
				if strings.HasPrefix(child, loginItems) {
					collected++
					if id := readBundleID(child); id != "" && !bundleIDEqual(id, primaryBundleID) &&
						!shouldProtectCleanData(id) && !seen[id] {
						seen[id] = true
						ids = append(ids, id)
					}
				}
			}
			walk(child, depth+1)
		}
	}
	walk(contents, 0)
	return ids
}

func discoverLoginItemHelperBundleIDs(appPath string) []string {
	root := filepath.Join(appPath, "Contents", "Library", "LoginItems")
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	ids := []string{}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".app") {
			continue
		}
		id := readBundleID(filepath.Join(root, entry.Name()))
		if id != "" {
			ids = append(ids, id)
		}
	}
	return uniqueStrings(ids)
}

// bootoutLoginItemHelpers asks allowed before each helper and stops at the
// first refusal, so a copy of the app that returns meanwhile keeps the rest.
func bootoutLoginItemHelpers(ctx context.Context, runner Runner, helperIDs []string, allowed func() bool) {
	if len(helperIDs) == 0 {
		return
	}
	uid := os.Getuid()
	for _, id := range helperIDs {
		if !allowed() {
			return
		}
		if !looksLikeBundleID(id) {
			continue
		}
		_ = runTeardownStep(ctx, runner, uninstallTeardownStepTimeout, "/bin/launchctl", "bootout", fmt.Sprintf("gui/%d/%s", uid, id))
	}
}

// lsregisterPath returns the canonical path for the Launch Services helper
// shipped with macOS.
const lsregisterPath = "/System/Library/Frameworks/CoreServices.framework/Versions/A/Frameworks/LaunchServices.framework/Versions/A/Support/lsregister"

const (
	launchServicesUnregisterTimeout = 3 * time.Second
	launchServicesGCTimeout         = 10 * time.Second
)

// unregisterLaunchServices removes the app bundle from the LaunchServices
// database so stale entries do not linger in Spotlight or "Open With".
func unregisterLaunchServices(ctx context.Context, runner Runner, appPath string) {
	if appPath == "" {
		return
	}
	probeCtx, cancel := context.WithTimeout(ctx, launchServicesUnregisterTimeout)
	defer cancel()
	_ = runner.Run(probeCtx, lsregisterPath, "-u", appPath)
}

// refreshLaunchServices garbage-collects stale LaunchServices records. The
// removed bundle is unregistered directly above; forcing a domain-wide rebuild
// here can terminate unrelated active app extensions and network tunnels.
func refreshLaunchServices(ctx context.Context, runner Runner) {
	probeCtx, cancel := context.WithTimeout(ctx, launchServicesGCTimeout)
	defer cancel()
	_ = runner.Run(probeCtx, lsregisterPath, "-gc")
}

// removeAppsFromDock rewrites com.apple.dock to drop app tiles whose bundle id
// or file-data path matches one of the removed bundles, then restarts Dock.
// The rest of a batch can take minutes, so each app's path is checked again
// before its tiles are read and before each deletion. An app that an updater
// or a reinstall put back keeps its remaining tiles, and the result holds
// that app's failed check at its index (nil for the others).
func removeAppsFromDock(ctx context.Context, runner Runner, apps []AppEntry) []error {
	if len(apps) == 0 {
		return nil
	}
	kept := make([]error, len(apps))
	changed := false
nextApp:
	for n, app := range apps {
		if kept[n] = appPathStillEmpty(app.Path); kept[n] != nil {
			continue
		}
		for _, array := range []string{"persistent-apps", "persistent-others", "recent-apps"} {
			count := dockTileCount(ctx, runner, array)
			for i := count - 1; i >= 0; i-- {
				if !dockTileMatchesApp(ctx, runner, array, i, app) {
					continue
				}
				if kept[n] = appPathStillEmpty(app.Path); kept[n] != nil {
					continue nextApp
				}
				out := runTeardownStep(ctx, runner, uninstallTeardownStepTimeout, "/usr/libexec/PlistBuddy", "-c",
					fmt.Sprintf("Delete :%s:%d", array, i),
					dockPlistPath())
				if out.Err == nil {
					changed = true
				}
			}
		}
	}
	if changed {
		_ = runTeardownStep(ctx, runner, uninstallTeardownStepTimeout, "/usr/bin/killall", "Dock")
	}
	return kept
}

func dockPlistPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "Preferences", "com.apple.dock.plist")
}

func dockTileCount(ctx context.Context, runner Runner, array string) int {
	out := runTeardownStep(ctx, runner, uninstallTeardownStepTimeout, "/usr/libexec/PlistBuddy", "-c",
		fmt.Sprintf("Print :%s", array), dockPlistPath())
	if out.Err != nil {
		return 0
	}
	count := 0
	for _, line := range strings.Split(out.Stdout, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "Dict {") {
			count++
		}
	}
	return count
}

func dockTileMatchesApp(ctx context.Context, runner Runner, array string, index int, app AppEntry) bool {
	url := runTeardownStep(ctx, runner, uninstallTeardownStepTimeout, "/usr/libexec/PlistBuddy", "-c",
		fmt.Sprintf("Print :%s:%d:tile-data:file-data:_CFURLString", array, index),
		dockPlistPath())
	bundleID := runTeardownStep(ctx, runner, uninstallTeardownStepTimeout, "/usr/libexec/PlistBuddy", "-c",
		fmt.Sprintf("Print :%s:%d:tile-data:bundle-identifier", array, index),
		dockPlistPath())
	if app.BundleID != "" && bundleID.Err == nil && strings.TrimSpace(bundleID.Stdout) == app.BundleID {
		return true
	}
	if url.Err != nil {
		return false
	}
	if app.Path == "" {
		return false
	}
	s := strings.TrimSpace(url.Stdout)
	return strings.Contains(s, app.Path) || strings.Contains(s, urlPathEscape(app.Path))
}

func urlPathEscape(p string) string {
	// Minimal escaping for the file:// URL form used by Dock plists.
	r := strings.NewReplacer(" ", "%20")
	return r.Replace(p)
}

// Best-effort teardown steps run under their own time limits; a step that
// times out is skipped for that app and the rest of the uninstall continues.
// Without a limit, osascript can wait out the two-minute Apple Event timeout
// on an Automation prompt for every app in a batch. The quit window stays
// longer so the app's own save-changes sheet can still be answered before
// Bloom escalates to signals.
var (
	uninstallTeardownStepTimeout = 5 * time.Second
	stopAppQuitTimeout           = 30 * time.Second
)

func runTeardownStep(ctx context.Context, runner Runner, timeout time.Duration, name string, args ...string) CommandOutput {
	stepCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return runner.Run(stepCtx, name, args...)
}

const stopAppQuitPolls = 10
const stopAppForcePolls = 5
const stopAppProcessProbeTimeout = 2 * time.Second

var stopAppPollInterval = 100 * time.Millisecond

// stopApp quits the app. familyExecutables are the executable names of the
// app's other installed builds: one that shares the app's executable name
// would also answer to it, so only processes inside the selected bundle count.
func stopApp(ctx context.Context, runner Runner, app AppEntry, familyExecutables []string) bool {
	matchName := readBundleExecutable(app.Path)
	if matchName == "" {
		matchName = app.Name
	}
	bundleOnly := false
	for _, executable := range familyExecutables {
		if strings.EqualFold(executable, matchName) {
			bundleOnly = true
		}
	}

	running := appProcessRunning(ctx, runner, app, matchName, bundleOnly)
	if running {
		if script := quitAppScript(app); script != "" {
			_ = runTeardownStep(ctx, runner, stopAppQuitTimeout, "/usr/bin/osascript", "-e", script)
		}
		running = !waitForAppProcessExit(ctx, runner, app, matchName, bundleOnly, stopAppQuitPolls)
	}

	unloadMatchingLaunchAgents(ctx, runner, app)

	if running {
		running = !forceQuitAppProcesses(ctx, runner, app, matchName, bundleOnly)
	}
	return running
}

// appProcessRunning reports whether the app is running. A distinctive
// executable name counts every process with that name, which also notices a
// translocated copy. A shared runtime name such as Electron belongs to every
// unrenamed Electron app, so only processes whose executable lies inside the
// selected bundle count.
func appProcessRunning(ctx context.Context, runner Runner, app AppEntry, matchName string, bundleOnly bool) bool {
	if bundleOnly || isSharedRuntimeExecutable(matchName) {
		return len(matchingAppProcessIDs(ctx, runner, app, matchName)) > 0
	}
	return processRunning(ctx, runner, matchName)
}

func waitForAppProcessExit(ctx context.Context, runner Runner, app AppEntry, matchName string, bundleOnly bool, polls int) bool {
	if bundleOnly || isSharedRuntimeExecutable(matchName) {
		return waitForMatchedAppProcessesExit(ctx, runner, app, matchName, polls)
	}
	return waitForProcessExit(ctx, runner, matchName, polls)
}

// familyBuildNamed reports whether one of builds has the app's own name.
func familyBuildNamed(builds []string, name string) bool {
	for _, build := range builds {
		if strings.EqualFold(appBundleBaseName(build), strings.TrimSpace(name)) {
			return true
		}
	}
	return false
}

// unloadMatchingLaunchAgents unloads only agents the app owns, so a sibling
// channel's agent or an unrelated agent that merely watches the app path
// keeps running. Each agent is judged immediately before its own unload,
// with its identity bracketing the check, so time spent on earlier agents
// cannot leave a stale verdict for a plist an updater rewrites meanwhile.
func unloadMatchingLaunchAgents(ctx context.Context, runner Runner, app AppEntry) {
	home, _ := os.UserHomeDir()
	if home == "" {
		return
	}
	dir := userLaunchAgentsDir(home)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	owner := newLaunchAgentOwner(app)
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		plist := filepath.Join(dir, entry.Name())
		identity := cleanPathIdentity(plist)
		if identity == "" || !owner.owns(ctx, plist) || cleanPathIdentity(plist) != identity {
			continue
		}
		_ = runTeardownStep(ctx, runner, uninstallTeardownStepTimeout, "/bin/launchctl", "unload", plist)
	}
}

func forceQuitAppProcesses(ctx context.Context, runner Runner, app AppEntry, matchName string, bundleOnly bool) bool {
	processes := matchingAppProcessRecords(ctx, runner, app, matchName)
	if len(processes) == 0 {
		return !appProcessRunning(ctx, runner, app, matchName, bundleOnly)
	}
	terminated := make([]matchedAppProcess, 0, len(processes))
	for _, process := range processes {
		if signalMatchedAppProcess(ctx, runner, app, matchName, process, "-TERM") {
			terminated = append(terminated, process)
		}
	}
	if len(terminated) == 0 {
		return !appProcessRunning(ctx, runner, app, matchName, bundleOnly)
	}
	if waitForMatchedAppProcessesExit(ctx, runner, app, matchName, stopAppForcePolls) {
		return true
	}

	// Escalate only the exact processes that received TERM, and revalidate
	// their start identity and executable again so PID reuse cannot redirect
	// KILL to a replacement process.
	for _, process := range terminated {
		_ = signalMatchedAppProcess(ctx, runner, app, matchName, process, "-KILL")
	}
	return waitForMatchedAppProcessesExit(ctx, runner, app, matchName, stopAppForcePolls)
}

type matchedAppProcess struct {
	pid   string
	start string
}

func matchingAppProcessRecords(ctx context.Context, runner Runner, app AppEntry, matchName string) []matchedAppProcess {
	var matched []matchedAppProcess
	for _, pid := range matchingAppProcessIDs(ctx, runner, app, matchName) {
		startBefore := processStartIdentity(ctx, runner, pid)
		if startBefore == "" {
			continue
		}
		processPath := processExecutablePath(ctx, runner, pid)
		startAfter := processStartIdentity(ctx, runner, pid)
		if startAfter == "" || startBefore != startAfter ||
			!processPathMatchesAppBundle(processPath, matchName, appBundlePathCandidates(app.Path)) {
			continue
		}
		matched = append(matched, matchedAppProcess{pid: pid, start: startAfter})
	}
	return matched
}

func signalMatchedAppProcess(ctx context.Context, runner Runner, app AppEntry, matchName string, process matchedAppProcess, signal string) bool {
	if process.pid == "" || process.start == "" || (signal != "-TERM" && signal != "-KILL") {
		return false
	}
	if currentStart := processStartIdentity(ctx, runner, process.pid); currentStart != process.start {
		return false
	}
	processPath := processExecutablePath(ctx, runner, process.pid)
	if !processPathMatchesAppBundle(processPath, matchName, appBundlePathCandidates(app.Path)) {
		return false
	}
	return runner.Run(ctx, "/bin/kill", signal, process.pid).Err == nil
}

func waitForMatchedAppProcessesExit(ctx context.Context, runner Runner, app AppEntry, matchName string, polls int) bool {
	for i := 0; i < polls; i++ {
		if len(matchingAppProcessIDs(ctx, runner, app, matchName)) == 0 {
			return true
		}
		if stopAppPollInterval <= 0 {
			continue
		}
		timer := time.NewTimer(stopAppPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return true
		case <-timer.C:
		}
	}
	return len(matchingAppProcessIDs(ctx, runner, app, matchName)) == 0
}

func matchingAppProcessIDs(ctx context.Context, runner Runner, app AppEntry, matchName string) []string {
	if matchName == "" {
		return nil
	}
	bundlePaths := appBundlePathCandidates(app.Path)
	if len(bundlePaths) == 0 {
		return nil
	}
	var matched []string
	for _, pid := range processIDs(ctx, runner, matchName) {
		processPath := processExecutablePath(ctx, runner, pid)
		if processPathMatchesAppBundle(processPath, matchName, bundlePaths) {
			matched = append(matched, pid)
		}
	}
	return matched
}

func appBundlePathCandidates(appPath string) []string {
	var paths []string
	seen := map[string]bool{}
	addPath := func(path string) {
		if path == "" {
			return
		}
		path = filepath.Clean(path)
		if !seen[path] {
			seen[path] = true
			paths = append(paths, path)
		}
	}
	addPath(appPath)
	addPath(symlinkTargetPath(appPath))
	if resolved, err := filepath.EvalSymlinks(appPath); err == nil {
		addPath(resolved)
	}
	return paths
}

func processExecutablePath(ctx context.Context, runner Runner, pid string) string {
	probeCtx, cancel := context.WithTimeout(ctx, stopAppProcessProbeTimeout)
	defer cancel()
	out := runner.Run(probeCtx, "/bin/ps", "-ww", "-p", pid, "-o", "comm=")
	if out.Err != nil || probeCtx.Err() != nil {
		return ""
	}
	for _, line := range strings.Split(out.Stdout, "\n") {
		if path := strings.TrimSpace(line); path != "" {
			return path
		}
	}
	return ""
}

func processStartIdentity(ctx context.Context, runner Runner, pid string) string {
	probeCtx, cancel := context.WithTimeout(ctx, stopAppProcessProbeTimeout)
	defer cancel()
	out := runner.Run(probeCtx, "/bin/ps", "-ww", "-p", pid, "-o", "lstart=")
	if out.Err != nil || probeCtx.Err() != nil {
		return ""
	}
	return strings.TrimSpace(out.Stdout)
}

func processPathMatchesAppBundle(processPath, matchName string, bundlePaths []string) bool {
	if processPath == "" || matchName == "" || !filepath.IsAbs(processPath) {
		return false
	}
	processPaths := []string{filepath.Clean(processPath)}
	if resolved, err := filepath.EvalSymlinks(processPath); err == nil && resolved != "" {
		processPaths = append(processPaths, filepath.Clean(resolved))
	}
	seen := map[string]bool{}
	for _, processPath := range processPaths {
		if seen[processPath] {
			continue
		}
		seen[processPath] = true
		for _, bundlePath := range bundlePaths {
			expected := filepath.Join(bundlePath, "Contents", "MacOS", matchName)
			if processPath == filepath.Clean(expected) {
				return true
			}
		}
	}
	return false
}

func quitAppScript(app AppEntry) string {
	if looksLikeBundleID(app.BundleID) {
		return fmt.Sprintf("tell application id %q to quit", app.BundleID)
	}
	if app.Name != "" {
		return fmt.Sprintf("tell application %q to quit", app.Name)
	}
	return ""
}

func processRunning(ctx context.Context, runner Runner, name string) bool {
	return len(processIDs(ctx, runner, name)) > 0
}

func processIDs(ctx context.Context, runner Runner, name string) []string {
	if name == "" {
		return nil
	}
	out := runner.Run(ctx, "/usr/bin/pgrep", "-x", "--", processPatternLiteral(name))
	if out.Err != nil {
		return nil
	}
	var pids []string
	for _, field := range strings.Fields(out.Stdout) {
		if looksLikePID(field) {
			pids = append(pids, field)
		}
	}
	return pids
}

// processPatternLiteral escapes the POSIX extended regular expression
// characters pgrep reads in its pattern, so CFBundleExecutable, which the app
// controls, matches only a process of exactly that name: unescaped, "Foo (Beta"
// failed to compile and read as not running, and ".*" matched every process.
// A backslash before any other byte is undefined in POSIX ERE, so only these
// are escaped. They are all ASCII, so the name is walked byte by byte and any
// other byte, a control byte included, stays as it is and matches itself.
func processPatternLiteral(name string) string {
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		if strings.IndexByte(`[](){}.^$*+?|\`, name[i]) >= 0 {
			b.WriteByte('\\')
		}
		b.WriteByte(name[i])
	}
	return b.String()
}

func looksLikePID(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func waitForProcessExit(ctx context.Context, runner Runner, name string, polls int) bool {
	for i := 0; i < polls; i++ {
		if !processRunning(ctx, runner, name) {
			return true
		}
		if stopAppPollInterval <= 0 {
			continue
		}
		timer := time.NewTimer(stopAppPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return true
		case <-timer.C:
		}
	}
	return !processRunning(ctx, runner, name)
}

// caskroomDirs lists the standard Homebrew Caskroom locations on macOS.
// Apple Silicon uses /opt/homebrew, Intel uses /usr/local.
var caskroomDirs = []string{
	"/opt/homebrew/Caskroom",
	"/usr/local/Caskroom",
}

// detectHomebrewCask returns the cask token that owns app, or "" if none.
// The lookup follows Homebrew's documented Caskroom layout
// (<prefix>/Caskroom/<token>/<version>/...) and uses progressively broader
// strategies to handle apps that are not symlinked from /Applications.
func detectHomebrewCask(ctx context.Context, runner Runner, app AppEntry) string {
	if _, err := runner.LookPath("brew"); err != nil {
		return ""
	}
	if token := caskTokenFromResolvedPath(app.Path); token != "" {
		return token
	}
	if token := caskTokenFromSymlink(app.Path); token != "" {
		return token
	}
	bundle := filepath.Base(app.Path)
	if token := caskTokenByBundleSearch(bundle); token != "" {
		return token
	}
	return caskTokenByBrewQuery(ctx, runner, app)
}

// caskTokenFromCaskroomPath returns the token component when path is inside
// any known Caskroom, else "".
func caskTokenFromCaskroomPath(path string) string {
	for _, room := range caskroomDirs {
		prefix := room + "/"
		if !strings.HasPrefix(path, prefix) {
			continue
		}
		rest := strings.TrimPrefix(path, prefix)
		token := rest
		if idx := strings.Index(rest, "/"); idx >= 0 {
			token = rest[:idx]
		}
		if isValidCaskToken(token) {
			return token
		}
	}
	return ""
}

func caskTokenFromResolvedPath(appPath string) string {
	resolved, err := filepath.EvalSymlinks(appPath)
	if err != nil || resolved == "" {
		return ""
	}
	return caskTokenFromCaskroomPath(resolved)
}

func caskTokenFromSymlink(appPath string) string {
	info, err := os.Lstat(appPath)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return ""
	}
	target, err := os.Readlink(appPath)
	if err != nil || target == "" {
		return ""
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(appPath), target)
	}
	return caskTokenFromCaskroomPath(filepath.Clean(target))
}

// caskTokenByBundleSearch walks each Caskroom looking for a directory entry
// matching the bundle name. Returns the token only if exactly one cask owns
// that bundle, to avoid uninstalling the wrong package.
func caskTokenByBundleSearch(bundle string) string {
	if bundle == "" {
		return ""
	}
	tokens := map[string]bool{}
	for _, room := range caskroomDirs {
		entries, err := os.ReadDir(room)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			token := entry.Name()
			if !isValidCaskToken(token) {
				continue
			}
			if matchesBundleUnderCask(filepath.Join(room, token), bundle) {
				tokens[token] = true
			}
		}
	}
	if len(tokens) != 1 {
		return ""
	}
	for token := range tokens {
		return token
	}
	return ""
}

// matchesBundleUnderCask reports whether a Caskroom/<token>/* tree
// contains an entry literally named bundle (e.g. "Foo.app").
func matchesBundleUnderCask(caskDir, bundle string) bool {
	versions, err := os.ReadDir(caskDir)
	if err != nil {
		return false
	}
	for _, ver := range versions {
		if !ver.IsDir() {
			continue
		}
		entries, err := os.ReadDir(filepath.Join(caskDir, ver.Name()))
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if strings.EqualFold(entry.Name(), bundle) {
				return true
			}
		}
	}
	return false
}

// caskTokenByBrewQuery is the slowest fallback: list all installed casks,
// match by lowercased app name, then verify with brew info that the cask
// actually owns this app bundle. A bare name match is not enough: the token
// feeds `brew uninstall --cask --zap`, which deletes data permanently, so an
// unverified token must never be returned.
func caskTokenByBrewQuery(ctx context.Context, runner Runner, app AppEntry) string {
	out := runner.Run(ctx, "brew", "list", "--cask")
	if out.Err != nil {
		return ""
	}
	wanted := strings.ToLower(app.Name)
	for _, line := range strings.Split(out.Stdout, "\n") {
		token := strings.TrimSpace(line)
		if token == "" {
			continue
		}
		if !strings.EqualFold(token, wanted) {
			continue
		}
		info := runner.Run(ctx, "brew", "info", "--cask", token)
		if info.Err != nil {
			return ""
		}
		// brew info lists artifacts by bundle name ("Foo.app (App)") and may
		// mention the full path in auxiliary artifact lines.
		if strings.Contains(info.Stdout, app.Path) || strings.Contains(info.Stdout, filepath.Base(app.Path)) {
			return token
		}
		return ""
	}
	return ""
}

// brewCaskListed reports whether `brew list --cask` lists token. An error
// means Homebrew could not answer, which never counts as "not listed".
func brewCaskListed(ctx context.Context, runner Runner, token string) (bool, error) {
	out := runner.Run(ctx, "brew", "list", "--cask")
	if out.Err != nil {
		return false, errors.New(brewErrorLine(out))
	}
	for _, line := range strings.Split(out.Stdout, "\n") {
		if strings.TrimSpace(line) == token {
			return true, nil
		}
	}
	return false, nil
}

func brewCaskUninstallError(cask string, out CommandOutput, listErr error) error {
	switch {
	case out.Err != nil:
		return fmt.Errorf("brew uninstall --cask %s failed, so Bloom moved nothing: %s", cask, brewErrorLine(out))
	case listErr != nil:
		return fmt.Errorf("could not confirm that Homebrew removed cask %s, so Bloom moved nothing: %v", cask, listErr)
	default:
		return fmt.Errorf("Homebrew still lists cask %s after brew uninstall, so Bloom moved nothing", cask)
	}
}

// brewErrorLine returns Homebrew's own explanation: its first "Error:" line
// without the prefix, else its first line of output, else the exit status.
func brewErrorLine(out CommandOutput) string {
	first := ""
	for _, text := range []string{out.Stderr, out.Stdout} {
		for _, line := range strings.Split(text, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			if rest, ok := strings.CutPrefix(line, "Error:"); ok && strings.TrimSpace(rest) != "" {
				return strings.TrimSpace(rest)
			}
			if first == "" {
				first = line
			}
		}
	}
	if first != "" {
		return first
	}
	if out.Err != nil {
		return out.Err.Error()
	}
	return "no output"
}

func isValidCaskToken(token string) bool {
	if token == "" {
		return false
	}
	for i, r := range token {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9':
		case r == '-' || r == '_' || r == '@' || r == '.':
			if i == 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func moveAppBundleToTrash(ctx context.Context, runner Runner, appPath, expectedIdentity string) error {
	err := movePathToTrashStubbornWithIdentity(ctx, runner, appPath, expectedIdentity)
	if err == nil {
		return nil
	}
	if testTrashDir() != "" {
		return err
	}
	return moveAppBundleToTrashWithAdmin(ctx, runner, appPath, expectedIdentity)
}

func moveAppBundleToTrashWithAdmin(ctx context.Context, runner Runner, appPath, expectedIdentity string) error {
	if err := validateTrashMovePath(appPath); err != nil {
		return err
	}
	if !strings.HasSuffix(strings.ToLower(filepath.Base(appPath)), ".app") {
		return fmt.Errorf("not an app bundle: %s", appPath)
	}
	if isProtectedAppPath(appPath) {
		return fmt.Errorf("protected app bundle: %s", appPath)
	}
	info, err := os.Lstat(appPath)
	if err != nil {
		return err
	}
	if expectedIdentity != "" && cleanPathIdentity(appPath) != expectedIdentity {
		return errors.New("app bundle changed during uninstall")
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing admin Trash move for symlink app bundle: %s", appPath)
	}

	home, err := os.UserHomeDir()
	if err != nil || home == "" || home == string(os.PathSeparator) || home == "/var/root" {
		return errors.New("user Trash unavailable")
	}
	trashDir := filepath.Join(home, ".Trash")
	if info, err := os.Lstat(trashDir); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("Trash is a symlink: %s", trashDir)
	}
	createdTrashWithAdmin := false
	if err := os.MkdirAll(trashDir, 0o700); err != nil {
		out := runInteractive(ctx, runner, "/usr/bin/sudo", "/bin/mkdir", "-p", trashDir)
		if out.Err != nil {
			return fmt.Errorf("could not create Trash: %w", out.Err)
		}
		createdTrashWithAdmin = true
	}
	if info, err := os.Lstat(trashDir); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("Trash is not a normal directory: %s", trashDir)
	}

	owner := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
	_ = os.Chmod(trashDir, 0o700)
	if createdTrashWithAdmin {
		_ = runInteractive(ctx, runner, "/usr/bin/sudo", "/bin/chmod", "700", trashDir)
		_ = runInteractive(ctx, runner, "/usr/bin/sudo", "/usr/sbin/chown", owner, trashDir)
	}

	dest, err := uniqueTrashDestination(trashDir, filepath.Base(appPath))
	if err != nil {
		return err
	}
	if expectedIdentity != "" && cleanPathIdentity(appPath) != expectedIdentity {
		return errors.New("app bundle changed during uninstall")
	}
	out := runInteractive(ctx, runner, "/usr/bin/sudo", "/bin/mv", "-n", appPath, dest)
	if out.Err != nil {
		return fmt.Errorf("sudo Trash move failed: %w", out.Err)
	}
	if _, err := os.Lstat(appPath); err == nil {
		return fmt.Errorf("source still exists after admin Trash move: %s", appPath)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("could not verify app bundle removal: %w", err)
	}
	if _, err := os.Lstat(dest); err != nil {
		return fmt.Errorf("Trash destination missing after admin move: %w", err)
	}
	_ = runInteractive(ctx, runner, "/usr/bin/sudo", "/usr/sbin/chown", "-R", owner, dest)
	return nil
}

// movePathToTrashStubborn moves p to Trash, retrying after clearing common
// macOS flags and write bits. It deliberately never falls back to permanent
// deletion; paths that macOS refuses to trash are reported to the caller.
func movePathToTrashStubborn(ctx context.Context, runner Runner, p string) error {
	return movePathToTrashStubbornWithIdentity(ctx, runner, p, "")
}

func movePathToTrashStubbornWithIdentity(ctx context.Context, runner Runner, p, expectedIdentity string) error {
	return movePathToTrashStubbornGuarded(ctx, runner, p, expectedIdentity, nil)
}

var errTrashMoveStopped = errors.New("Trash move stopped by its guard")

// movePathToTrashStubbornGuarded asks allowed, when set, before each step
// that touches p: both move attempts and the flag and permission repairs
// between them. Once it reports false, the move stops with
// errTrashMoveStopped and leaves p as it is.
func movePathToTrashStubbornGuarded(ctx context.Context, runner Runner, p, expectedIdentity string, allowed func() bool) error {
	if item, ok := protectedUninstallData(p); ok {
		return fmt.Errorf("refusing to move %s: %s", item.Path, item.Reason)
	}
	stopped := func() bool { return allowed != nil && !allowed() }
	if stopped() {
		return errTrashMoveStopped
	}
	err := movePathToTrashWithIdentity(ctx, runner, p, expectedIdentity)
	if err == nil {
		return nil
	}
	if expectedIdentity != "" && cleanPathIdentity(p) != expectedIdentity {
		return errors.New("app bundle changed during uninstall")
	}
	// The repairs walk the whole tree. Inside another app's container that
	// walk raises macOS's data-access prompt without Full Disk Access and
	// waits on it, and no flag or mode change lifts a privacy refusal.
	if readWouldAskForAppData(p) {
		return fmt.Errorf("could not move to Trash: %w", err)
	}
	if stopped() {
		return errTrashMoveStopped
	}
	_ = runner.Run(ctx, "/usr/bin/chflags", "-R", "nouchg,noschg,nouappnd", p)
	if expectedIdentity != "" && cleanPathIdentity(p) != expectedIdentity {
		return errors.New("app bundle changed during uninstall")
	}
	if stopped() {
		return errTrashMoveStopped
	}
	_ = runner.Run(ctx, "/bin/chmod", "-R", "u+w", p)
	if stopped() {
		return errTrashMoveStopped
	}
	if err = movePathToTrashWithIdentity(ctx, runner, p, expectedIdentity); err == nil {
		return nil
	}
	return fmt.Errorf("could not move to Trash: %w", err)
}

// trashMoveRefusedByMacOS reports whether the rename into the Trash failed
// with EPERM, the refusal of privacy protection, System Integrity
// Protection, and an immutable flag on the item, its folder, or the Trash.
// An unwritable folder fails with EACCES instead, and a Trash that is
// missing, a symlink, or not a folder fails before the rename.
func trashMoveRefusedByMacOS(err error) bool {
	var linkErr *os.LinkError
	return errors.As(err, &linkErr) && linkErr.Op == "rename" && errors.Is(linkErr.Err, syscall.EPERM)
}

const pathSizeProbeTimeout = 10 * time.Second

// unmeasuredSizeKB stands for a planned path Bloom did not measure. It adds
// nothing to a total and is logged as an unknown size.
const unmeasuredSizeKB = -1

// plannedPathSizeKB measures a path for an uninstall plan. Without Full Disk
// Access a path inside another app's container stays unmeasured, because du
// would raise macOS's data-access prompt and wait on it.
func plannedPathSizeKB(ctx context.Context, p string) int64 {
	if readWouldAskForAppData(p) {
		return unmeasuredSizeKB
	}
	size, _ := pathSizeKB(ctx, OSRunner{}, p)
	return size
}

func pathSizeKB(ctx context.Context, runner Runner, p string) (int64, error) {
	return pathSizeKBWithTimeout(ctx, runner, p, pathSizeProbeTimeout)
}

func pathSizeKBWithTimeout(ctx context.Context, runner Runner, p string, timeout time.Duration) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	info, err := os.Lstat(p)
	if err != nil {
		return 0, err
	}
	if runner == nil {
		runner = OSRunner{}
	}
	if timeout <= 0 {
		timeout = time.Second
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	trimmed := strings.TrimRight(p, string(os.PathSeparator))
	if info.IsDir() && strings.EqualFold(filepath.Ext(trimmed), ".app") {
		metadataCtx, metadataCancel := context.WithTimeout(probeCtx, 2*time.Second)
		out := runner.Run(metadataCtx, "/usr/bin/mdls", "-name", "kMDItemPhysicalSize", "-raw", p)
		metadataErr := metadataCtx.Err()
		metadataCancel()
		if out.Err == nil && metadataErr == nil {
			if bytes, parseErr := parseNonNegativeInt(strings.TrimSpace(out.Stdout)); parseErr == nil && bytes > 0 {
				return (bytes + 1023) / 1024, nil
			}
		}
	}

	if info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Blocks >= 0 {
			return (int64(stat.Blocks) + 1) / 2, nil
		}
	}

	out := runner.Run(probeCtx, "/usr/bin/du", "-skP", p)
	if probeCtx.Err() != nil {
		return 0, fmt.Errorf("disk usage probe timed out: %w", probeCtx.Err())
	}
	if out.Err != nil {
		return 0, fmt.Errorf("disk usage probe failed: %w", out.Err)
	}
	size, err := parseDiskUsageKB(out.Stdout)
	if err != nil {
		return 0, err
	}
	return size, nil
}

func parseDiskUsageKB(output string) (int64, error) {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) != 1 {
		return 0, errors.New("invalid disk usage output")
	}
	fields := strings.Fields(lines[0])
	if len(fields) < 2 {
		return 0, errors.New("invalid disk usage output")
	}
	size, err := parseNonNegativeInt(fields[0])
	if err != nil {
		return 0, errors.New("invalid disk usage output")
	}
	return size, nil
}

func parseNonNegativeInt(value string) (int64, error) {
	if value == "" {
		return 0, errors.New("empty number")
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return 0, errors.New("not a non-negative integer")
		}
	}
	return strconv.ParseInt(value, 10, 64)
}

// FormatBytes returns a short human readable size from KB. A value that
// rounds up to 1024.0 of a unit reads as 1.0 of the next one.
func FormatBytes(kb int64) string {
	bytes := kb * 1024
	if bytes < 1<<10 {
		return fmt.Sprintf("%dB", bytes)
	}
	value := float64(bytes) / float64(1<<10)
	units := []string{"K", "M", "G"}
	unit := 0
	for value >= 1024 || strconv.FormatFloat(value, 'f', 1, 64) == "1024.0" {
		if unit == len(units)-1 {
			break
		}
		value /= 1024
		unit++
	}
	return strconv.FormatFloat(value, 'f', 1, 64) + units[unit]
}

// PrintAppList writes a TSV listing of installed apps:
// path, user-facing name, bundleID, sizeKB, lastUsedEpoch, nameDisplayWidth.
// nameDisplayWidth is the rendered width (CJK/fullwidth = 2) so callers can
// pad localized names without miscounting bytes vs terminal columns.
func PrintAppList(out io.Writer, apps []AppEntry) {
	for _, app := range apps {
		name := app.displayName()
		fmt.Fprintf(out, "%s\t%s\t%s\t%d\t%d\t%d\n",
			app.Path, name, app.BundleID, app.SizeKB, app.LastUsedEpoch,
			DisplayWidth(name))
	}
}

// DisplayWidth returns the rendered width of s in monospaced cells.
// CJK ideographs, Hangul, Hiragana/Katakana, fullwidth Latin, and most
// emoji are counted as width 2. ASCII control characters are skipped.
func DisplayWidth(s string) int {
	width := 0
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			continue
		}
		if isWideRune(r) {
			width += 2
		} else {
			width++
		}
	}
	return width
}

// isWideRune reports whether r occupies two columns when rendered in a
// typical monospaced terminal. Ranges follow Unicode East Asian Width.
func isWideRune(r rune) bool {
	switch {
	case r >= 0x1100 && r <= 0x115F, // Hangul Jamo
		r >= 0x2E80 && r <= 0x303E,   // CJK Radicals, Kangxi
		r >= 0x3041 && r <= 0x33FF,   // Hiragana / Katakana / CJK Symbols
		r >= 0x3400 && r <= 0x4DBF,   // CJK Ext A
		r >= 0x4E00 && r <= 0x9FFF,   // CJK Unified
		r >= 0xA000 && r <= 0xA4CF,   // Yi Syllables
		r >= 0xAC00 && r <= 0xD7A3,   // Hangul Syllables
		r >= 0xF900 && r <= 0xFAFF,   // CJK Compatibility Ideographs
		r >= 0xFE30 && r <= 0xFE4F,   // CJK Compatibility Forms
		r >= 0xFF00 && r <= 0xFF60,   // Fullwidth Forms
		r >= 0xFFE0 && r <= 0xFFE6,   // Fullwidth Signs
		r >= 0x1F300 && r <= 0x1FAFF, // Emoji + Pictographs
		r >= 0x20000 && r <= 0x2FFFD, // CJK Ext B-F
		r >= 0x30000 && r <= 0x3FFFD: // CJK Ext G
		return true
	}
	return false
}
