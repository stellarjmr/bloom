package bloom

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// A cask whose download server never answers holds up every cask in the same
// `brew upgrade`. Homebrew's curl runs without a connect timeout, so each
// attempt waits until macOS gives up on the connection (75s); `--retry 3`
// repeats that, the HEAD request and the download each pay for it, and the
// download queue tries the whole fetch twice before anything installs. That is
// about twenty minutes of a spinner, as WeChat showed when Tencent's CDN handed
// out a node that dropped every connection. So before the upgrade Bloom
// connects to each outdated cask's download server once, under a timeout, and
// leaves out only the casks whose server it never reached and whose new
// download Homebrew does not already hold.
//
// The check fails open: a skip is the exceptional action. Any HTTP answer, a
// TLS or other curl error, a reused connection, a missing line, a cask that
// Homebrew does not fetch with plain curl over http(s), a cached download, a
// failed `brew info` or `brew --cache`, or a Homebrew setting or curl of its
// own that may send downloads another way all leave the cask in the upgrade
// exactly as before.
const (
	// Homebrew passes the same connect timeout when a download has mirrors.
	caskProbeConnectTimeoutSeconds = 15
	caskProbeMaxTimeSeconds        = 30
	caskProbeBrewTimeout           = 30 * time.Second
	caskProbeRunTimeout            = 60 * time.Second
)

// caskProbeWriteOut is curl's --write-out format: one line per URL, keyed by
// its position on the command line. The remote address goes last behind a
// label, because it is empty when curl never connected.
const caskProbeWriteOut = `%{urlnum} %{exitcode} %{http_code} %{time_connect} %{time_pretransfer} ip=%{remote_ip}\n`

// homebrewDownloadSetting names a Homebrew setting, or a curl of Homebrew's
// own, that can send cask downloads along another network path than the
// probe's curl, or returns "" when there is none. Tests pin it.
var homebrewDownloadSetting = func(brewPath string) string {
	prefixes := brewPrefixes(brewPath)
	if curl := brewedCurl(prefixes); curl != "" {
		return curl
	}
	return homebrewDownloadSettingIn(os.Getenv, brewEnvSystemFiles(prefixes))
}

// homebrewDownloadVariables change where or how Homebrew's curl downloads a
// cask: a mirror prefix, a curl config file, or another curl binary.
var homebrewDownloadVariables = []string{
	"HOMEBREW_ARTIFACT_DOMAIN",
	"HOMEBREW_CURLRC",
	"HOMEBREW_CURL_PATH",
	"HOMEBREW_FORCE_BREWED_CURL",
}

// brewEnvExportLine matches the brew.env lines bin/brew exports.
var brewEnvExportLine = regexp.MustCompile(`^(HOMEBREW_|SUDO_ASKPASS=|(all|no|ftp|https?)_proxy=)`)

// brewEnvDownloadLine matches an exported line that changes the download path:
// one of homebrewDownloadVariables or a proxy. Proxies set in the shell need
// no check: brew passes them to its curl, and the probe's curl inherits them.
var brewEnvDownloadLine = regexp.MustCompile(`^(HOMEBREW_ARTIFACT_DOMAIN|HOMEBREW_CURLRC|HOMEBREW_CURL_PATH|HOMEBREW_FORCE_BREWED_CURL|(?:all|no|ftp|https?)_proxy)=`)

// homebrewDownloadSettingIn checks the environment, then the brew.env files
// bin/brew loads before the user file, then the user file wherever they put
// it: a HOMEBREW_XDG_CONFIG_HOME line in an earlier file moves it.
func homebrewDownloadSettingIn(getenv func(string) string, systemFiles []string) string {
	for _, name := range homebrewDownloadVariables {
		if getenv(name) != "" {
			return name
		}
	}
	configHomes := []string{getenv("HOMEBREW_XDG_CONFIG_HOME")}
	for _, file := range systemFiles {
		lines, err := brewEnvExports(file)
		if err != nil {
			return file
		}
		if setting := brewEnvDownloadSetting(file, lines); setting != "" {
			return setting
		}
		for _, line := range lines {
			if home, ok := strings.CutPrefix(line, "HOMEBREW_XDG_CONFIG_HOME="); ok {
				configHomes = append(configHomes, home)
			}
		}
	}
	for _, file := range brewEnvUserFiles(getenv, configHomes) {
		lines, err := brewEnvExports(file)
		if err != nil {
			return file
		}
		if setting := brewEnvDownloadSetting(file, lines); setting != "" {
			return setting
		}
	}
	return ""
}

func brewEnvDownloadSetting(file string, lines []string) string {
	for _, line := range lines {
		if match := brewEnvDownloadLine.FindStringSubmatch(line); match != nil {
			return match[1] + " in " + file
		}
	}
	return ""
}

// brewEnvExports returns the lines bin/brew exports from a brew.env file,
// trimmed as its `read -r` trims them. A missing file has none; a file Bloom
// cannot read might set anything, so that is an error.
func brewEnvExports(file string) ([]string, error) {
	info, err := os.Stat(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", file)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var lines []string
	for _, line := range strings.Split(string(data), "\n") {
		if line = strings.TrimSpace(line); brewEnvExportLine.MatchString(line) {
			lines = append(lines, line)
		}
	}
	return lines, nil
}

// brewPrefixes lists the Homebrew prefixes whose files can change how the brew
// on PATH downloads: its own, derived the way bin/brew derives it, and both
// standard prefixes, which can only turn the probe off.
func brewPrefixes(brewPath string) []string {
	prefixes := []string{"/opt/homebrew", "/usr/local"}
	if brewPath != "" {
		dir := filepath.Dir(brewPath)
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			dir = resolved
		}
		prefixes = append(prefixes, filepath.Dir(dir))
	}
	return uniqueStrings(prefixes)
}

// brewedCurl names a curl installed by Homebrew that Homebrew may download
// with. Homebrew picks the newer of <prefix>/opt/curl/bin/curl and
// /usr/bin/curl by itself, the brewed one on a tie, so anything at that path,
// or a path Bloom cannot check, turns the probe off.
func brewedCurl(prefixes []string) string {
	for _, prefix := range prefixes {
		curl := filepath.Join(prefix, "opt", "curl", "bin", "curl")
		if _, err := os.Lstat(curl); !errors.Is(err, fs.ErrNotExist) {
			return "Homebrew's curl at " + curl
		}
	}
	return ""
}

// brewEnvSystemFiles lists the brew.env files bin/brew loads before the user
// file: the system file and each prefix file.
func brewEnvSystemFiles(prefixes []string) []string {
	files := []string{"/etc/homebrew/brew.env"}
	for _, prefix := range prefixes {
		files = append(files, filepath.Join(prefix, "etc", "homebrew", "brew.env"))
	}
	return files
}

// brewEnvUserFiles lists the user brew.env files bin/brew may load: the one
// under XDG_CONFIG_HOME when that is set, otherwise the one under each
// HOMEBREW_XDG_CONFIG_HOME value seen, or under ~/.homebrew for an empty
// value. Listing a file bin/brew skips can only turn the probe off.
func brewEnvUserFiles(getenv func(string) string, configHomes []string) []string {
	if xdg := getenv("XDG_CONFIG_HOME"); xdg != "" {
		return []string{filepath.Join(xdg, "homebrew", "brew.env")}
	}
	var files []string
	for _, home := range configHomes {
		if home == "" {
			files = append(files, filepath.Join(getenv("HOME"), ".homebrew", "brew.env"))
		} else {
			files = append(files, filepath.Join(home, "homebrew", "brew.env"))
		}
	}
	return uniqueStrings(files)
}

// unreachableCasks returns the casks to leave out of the upgrade, each with
// the host of the download server the probe never reached.
func unreachableCasks(ctx context.Context, r Runner, casks []string) map[string]string {
	brewPath, _ := r.LookPath("brew")
	if homebrewDownloadSetting(brewPath) != "" {
		return nil
	}
	downloads := caskDownloads(ctx, r, casks)
	if len(downloads) == 0 {
		return nil
	}
	unreachable := probeCaskServers(ctx, r, casks, downloads)
	if len(unreachable) == 0 {
		return nil
	}
	return dropCachedCasks(ctx, r, unreachable, downloads)
}

// caskDownload is the download `brew info` describes for this Mac.
type caskDownload struct {
	url    string
	sha256 string
	// namesStrategy is set when the cask's url stanza picks its own download
	// strategy with `using:`.
	namesStrategy bool
}

// caskDownloads maps each cask to its download, or returns nil when brew info
// fails.
func caskDownloads(ctx context.Context, r Runner, casks []string) map[string]caskDownload {
	infoCtx, cancel := context.WithTimeout(ctx, caskProbeBrewTimeout)
	defer cancel()
	out := r.Run(infoCtx, "brew", append([]string{"info", "--json=v2", "--cask"}, casks...)...)
	if out.Err != nil || infoCtx.Err() != nil {
		return nil
	}
	var info struct {
		Casks []struct {
			Token     string                     `json:"token"`
			FullToken string                     `json:"full_token"`
			URL       string                     `json:"url"`
			URLSpecs  map[string]json.RawMessage `json:"url_specs"`
			SHA256    string                     `json:"sha256"`
		} `json:"casks"`
	}
	if err := json.Unmarshal([]byte(out.Stdout), &info); err != nil {
		return nil
	}
	downloads := map[string]caskDownload{}
	for _, cask := range info.Casks {
		_, namesStrategy := cask.URLSpecs["using"]
		download := caskDownload{url: cask.URL, sha256: cask.SHA256, namesStrategy: namesStrategy}
		for _, name := range []string{cask.Token, cask.FullToken} {
			if name != "" {
				downloads[name] = download
			}
		}
	}
	return downloads
}

// homebrewOtherStrategyURL matches the http(s) URLs that Homebrew's
// DownloadStrategyDetector.detect_from_url hands to a strategy other than
// plain curl: GitHub Packages, Git (its github.com form included), Apache's
// mirror chooser, PyPI, Subversion, and Mercurial. Git follows its own proxy
// and URL rewrites, and the others ask another server first or download
// another way, so a HEAD to the URL's server proves nothing about them.
var homebrewOtherStrategyURL = []*regexp.Regexp{
	regexp.MustCompile(`(?:https://ghcr\.io/v2/|docker://ghcr\.io/)[\w-]+/[\w-]+`),
	regexp.MustCompile(`^https?://.+\.git$`),
	regexp.MustCompile(`^https?://git\.sr\.ht/[^/]+/[^/]+$`),
	regexp.MustCompile(`^https?://tangled\.sh/[^/]+/[^/]+$`),
	regexp.MustCompile(`^https?://www\.apache\.org/dyn/closer\.(?:cgi|lua)`),
	regexp.MustCompile(`^https?://files\.pythonhosted\.org/packages/`),
	regexp.MustCompile(`^https?://svn\.`),
	regexp.MustCompile(`^https?://(?:[A-Za-z0-9\-.]+\.)?sourceforge\.net/(?:svnroot|hgweb)/`),
}

// homebrewCurlServer returns the server Homebrew's plain curl download of a
// cask connects to, as an origin key and a host to name, or ok false when
// Homebrew fetches the cask some other way.
func homebrewCurlServer(download caskDownload) (origin, host string, ok bool) {
	if download.namesStrategy {
		return "", "", false
	}
	for _, pattern := range homebrewOtherStrategyURL {
		if pattern.MatchString(download.url) {
			return "", "", false
		}
	}
	parsed, err := url.Parse(download.url)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
		return "", "", false
	}
	port := parsed.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[parsed.Scheme]
	}
	return parsed.Scheme + "://" + strings.ToLower(parsed.Hostname()) + ":" + port, parsed.Hostname(), true
}

// caskServer is one download server and the casks that download from it.
type caskServer struct {
	url   string
	host  string
	casks []string
}

// probeCaskServers sends one HEAD request to each download server, all in a
// single parallel curl run, with brew's own curl options and the environment
// brew gives it: bin/brew passes lowercase no_proxy but drops NO_PROXY.
// Redirects are not followed, so only the cask's own server counts, and casks
// on one server share its request.
func probeCaskServers(ctx context.Context, r Runner, casks []string, downloads map[string]caskDownload) map[string]string {
	var servers []caskServer
	byOrigin := map[string]int{}
	for _, name := range casks {
		origin, host, ok := homebrewCurlServer(downloads[name])
		if !ok {
			continue
		}
		if index, ok := byOrigin[origin]; ok {
			servers[index].casks = append(servers[index].casks, name)
			continue
		}
		byOrigin[origin] = len(servers)
		servers = append(servers, caskServer{url: downloads[name].url, host: host, casks: []string{name}})
	}
	if len(servers) == 0 {
		return nil
	}
	// --disable only works as curl's first option.
	args := []string{"-u", "NO_PROXY", "/usr/bin/curl", "--disable", "--globoff", "--silent", "--head",
		"--connect-timeout", strconv.Itoa(caskProbeConnectTimeoutSeconds),
		"--max-time", strconv.Itoa(caskProbeMaxTimeSeconds),
		"--parallel", "--write-out", caskProbeWriteOut}
	for _, server := range servers {
		args = append(args, "--output", "/dev/null", server.url)
	}
	runCtx, cancel := context.WithTimeout(ctx, caskProbeRunTimeout)
	defer cancel()
	// curl exits non-zero when any transfer failed; the lines tell which.
	out := r.Run(runCtx, "/usr/bin/env", args...)
	if runCtx.Err() != nil {
		return nil
	}
	unreachable := map[string]string{}
	for _, line := range nonEmptyLines(out.Stdout) {
		fields := strings.Fields(line)
		if len(fields) != 6 {
			continue
		}
		index, err := strconv.Atoi(fields[0])
		if err != nil || index < 0 || index >= len(servers) {
			continue
		}
		remoteIP, ok := strings.CutPrefix(fields[5], "ip=")
		if ok && curlNeverConnected(fields[1], fields[2], fields[3], fields[4], remoteIP) {
			for _, name := range servers[index].casks {
				unreachable[name] = servers[index].host
			}
		}
	}
	return unreachable
}

// curlNeverConnected reports a transfer that got no connection at all: the
// host did not resolve (6), the connection failed (7), or the connect timeout
// ran out (28), with no response, no connect or pretransfer time, and no
// remote address. A transfer on a reused connection, which a proxy shares
// between servers, reports no connect time either, but it keeps the address
// and a pretransfer time, so a server that is only slow to answer never
// counts.
func curlNeverConnected(exitCode, httpCode, connectTime, pretransferTime, remoteIP string) bool {
	if exitCode != "6" && exitCode != "7" && exitCode != "28" {
		return false
	}
	if httpCode != "000" || remoteIP != "" {
		return false
	}
	for _, value := range []string{connectTime, pretransferTime} {
		if seconds, err := strconv.ParseFloat(value, 64); err != nil || seconds != 0 {
			return false
		}
	}
	return true
}

// dropCachedCasks keeps in the upgrade each cask whose new download Homebrew
// already holds: with a checksum to verify it against, Homebrew installs a
// cached download without contacting the server. Homebrew files a download as
// downloads/<sha256 of its URL>--<name> under its cache, and uses it only when
// it is the one finished entry there (a name ending in .incomplete is a
// partial one) and a file; with several, it asks the server for the name.
// The checksum itself is left for Homebrew to verify. `brew --cache` with no
// arguments only prints the folder, while `brew --cache --cask` sends a HEAD
// request to name a file that is not there. When the cache cannot be read,
// every cask stays in the upgrade.
func dropCachedCasks(ctx context.Context, r Runner, unreachable map[string]string, downloads map[string]caskDownload) map[string]string {
	cacheCtx, cancel := context.WithTimeout(ctx, caskProbeBrewTimeout)
	defer cancel()
	out := r.Run(cacheCtx, "brew", "--cache")
	cache := strings.TrimSpace(out.Stdout)
	if out.Err != nil || cacheCtx.Err() != nil || !filepath.IsAbs(cache) {
		return nil
	}
	downloadsDir := filepath.Join(cache, "downloads")
	entries, err := os.ReadDir(downloadsDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	for name := range unreachable {
		download := downloads[name]
		if download.sha256 == "" || download.sha256 == "no_check" {
			continue
		}
		sum := sha256.Sum256([]byte(download.url))
		prefix := hex.EncodeToString(sum[:]) + "--"
		var finished []string
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), prefix) && !strings.HasSuffix(entry.Name(), ".incomplete") {
				finished = append(finished, entry.Name())
			}
		}
		if len(finished) != 1 {
			continue
		}
		if info, err := os.Stat(filepath.Join(downloadsDir, finished[0])); err == nil && info.Mode().IsRegular() {
			delete(unreachable, name)
		}
	}
	return unreachable
}

// caskSkipNote tells the user which cask was left out and why.
func caskSkipNote(name, host string) string {
	return fmt.Sprintf("skipped %s: could not reach its download server %s; try again later", name, host)
}
