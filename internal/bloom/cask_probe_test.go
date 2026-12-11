package bloom

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const (
	codexDownloadURL  = "https://github.com/openai/codex/releases/download/rust-v0.176.0/codex-package-aarch64-apple-darwin.tar.gz"
	wechatDownloadURL = "https://dldir1.qq.com/weixin/Universal/Mac/xWeChatMac_universal_4.2.1.98_270690.dmg"
	codexWechatInfo   = `{"formulae":[],"casks":[` +
		`{"token":"codex","full_token":"codex","url":"` + codexDownloadURL + `","sha256":"a6b1c1d8e1f8b8c0d6f2e7a1b4c3d2e1f0a9b8c7d6e5f4a3b2c1d0e9f8a7b6c5"},` +
		`{"token":"wechat","full_token":"wechat","url":"` + wechatDownloadURL + `","sha256":"fff298c92a460bb3cdc2a2695f04b1aeab7228167f51f47a3333c226252de92a"}]}`

	// Lines as curl 8.7.1 wrote them: a server that answered, and one whose
	// connect timeout ran out before any connection.
	answered    = "0 0 302 0.099773 0.150210 ip=140.82.113.4\n"
	neverWechat = "1 28 000 0.000000 0.000000 ip=\n"
)

// caskProbeCall spells the probe's command line, so a test pins every
// option, the write-out format included.
func caskProbeCall(urls ...string) string {
	parts := []string{"/usr/bin/env", "-u", "NO_PROXY", "/usr/bin/curl", "--disable", "--globoff", "--silent", "--head",
		"--connect-timeout", "15", "--max-time", "30", "--parallel",
		"--write-out", `%{urlnum} %{exitcode} %{http_code} %{time_connect} %{time_pretransfer} ip=%{remote_ip}\n`}
	for _, url := range urls {
		parts = append(parts, "--output", "/dev/null", url)
	}
	return strings.Join(parts, " ")
}

// emptyBrewCache returns a Homebrew cache with an empty downloads folder, as
// `brew --cache` prints it.
func emptyBrewCache(t *testing.T) (string, CommandOutput) {
	t.Helper()
	cache := t.TempDir()
	if err := os.Mkdir(filepath.Join(cache, "downloads"), 0o755); err != nil {
		t.Fatal(err)
	}
	return cache, CommandOutput{Stdout: cache + "\n"}
}

// cacheDownload files a download in the cache the way Homebrew names it.
func cacheDownload(t *testing.T, cache, url, name string) {
	t.Helper()
	sum := sha256.Sum256([]byte(url))
	path := filepath.Join(cache, "downloads", hex.EncodeToString(sum[:])+"--"+name)
	if err := os.WriteFile(path, []byte("dmg"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRunBrewCasksLeavesOutACaskWhoseServerNeverAnswers(t *testing.T) {
	_, cacheOut := emptyBrewCache(t)
	r := &recordingRunner{
		paths: map[string]bool{"brew": true},
		outputs: map[string]CommandOutput{
			"brew outdated --quiet --cask --greedy":   {Stdout: "codex\nwechat\n"},
			"brew info --json=v2 --cask codex wechat": {Stdout: codexWechatInfo},
			// Parallel transfers report in the order they finish, and curl
			// exits with the failed transfer's status.
			caskProbeCall(codexDownloadURL, wechatDownloadURL): {Stdout: answered + neverWechat, Err: errors.New("exit status 28")},
			"brew --cache": cacheOut,
		},
	}

	res := runBrewCasks(context.Background(), r, UpdateOptions{Config: DefaultConfig()})
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	wantCalls := []string{
		"brew update --force",
		"brew outdated --quiet --cask --greedy",
		"brew info --json=v2 --cask codex wechat",
		caskProbeCall(codexDownloadURL, wechatDownloadURL),
		"brew --cache",
		"brew upgrade --cask --greedy codex",
	}
	if !reflect.DeepEqual(r.calls, wantCalls) {
		t.Fatalf("calls = %#v, want %#v", r.calls, wantCalls)
	}
	if !reflect.DeepEqual(res.Summary, []string{"codex"}) || res.Message != "1 changed" {
		t.Fatalf("summary = %#v, message = %q, want only codex upgraded", res.Summary, res.Message)
	}
	wantNote := "skipped wechat: could not reach its download server dldir1.qq.com; try again later"
	if res.Output != wantNote {
		t.Fatalf("output = %q, want %q", res.Output, wantNote)
	}
}

func TestRunBrewCasksUpgradesNothingWhenNoServerAnswers(t *testing.T) {
	_, cacheOut := emptyBrewCache(t)
	r := &recordingRunner{
		paths: map[string]bool{"brew": true},
		outputs: map[string]CommandOutput{
			"brew outdated --quiet --cask --greedy": {Stdout: "wechat\n"},
			"brew info --json=v2 --cask wechat":     {Stdout: codexWechatInfo},
			caskProbeCall(wechatDownloadURL):        {Stdout: "0 7 000 0.000000 0.000000 ip=\n", Err: errors.New("exit status 7")},
			"brew --cache":                          cacheOut,
		},
	}

	res := runBrewCasks(context.Background(), r, UpdateOptions{Config: DefaultConfig()})
	if res.Err != nil || res.Status != StatusOK {
		t.Fatalf("result = %#v, want ok", res)
	}
	for _, call := range r.calls {
		if strings.HasPrefix(call, "brew upgrade") {
			t.Fatalf("ran %q for a cask whose server never answered", call)
		}
	}
	if len(res.Summary) != 0 || res.Message != "" {
		t.Fatalf("summary = %#v, message = %q, want nothing upgraded", res.Summary, res.Message)
	}
	if !strings.Contains(res.Output, "skipped wechat") || !strings.Contains(res.Output, "dldir1.qq.com") {
		t.Fatalf("output = %q, want a note naming wechat and its server", res.Output)
	}
}

func TestRunBrewCasksKeepsCasksTheProbeCannotJudge(t *testing.T) {
	for _, tc := range []struct {
		name  string
		probe CommandOutput
	}{
		{"http error", CommandOutput{Stdout: "0 0 404 0.120000 0.170000 ip=203.0.113.9\n"}},
		{"timeout after connecting", CommandOutput{Stdout: "0 28 000 0.000224 0.000241 ip=203.0.113.9\n"}},
		// Measured through a local HTTP proxy that held the second request:
		// a reused connection reports no connect time.
		{"reused connection that stalls", CommandOutput{Stdout: "0 28 000 0.000000 0.000017 ip=127.0.0.1\n"}},
		{"address without times", CommandOutput{Stdout: "0 7 000 0.000000 0.000000 ip=203.0.113.9\n"}},
		{"tls error", CommandOutput{Stdout: "0 35 000 0.120000 0.000000 ip=203.0.113.9\n"}},
		{"connected but http code lost", CommandOutput{Stdout: "0 28 200 0.000000 0.000000 ip=\n"}},
		{"unparsable time", CommandOutput{Stdout: "0 7 000 n/a 0.000000 ip=\n"}},
		{"unlabeled address", CommandOutput{Stdout: "0 7 000 0.000000 0.000000 -\n"}},
		{"line for another url", CommandOutput{Stdout: "1 7 000 0.000000 0.000000 ip=\n"}},
		{"line without the address", CommandOutput{Stdout: "0 28 000 0.000000 0.000000\n"}},
		{"no output", CommandOutput{Err: errors.New("exec: no such file")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &recordingRunner{
				paths: map[string]bool{"brew": true},
				outputs: map[string]CommandOutput{
					"brew outdated --quiet --cask --greedy": {Stdout: "wechat\n"},
					"brew info --json=v2 --cask wechat":     {Stdout: codexWechatInfo},
					caskProbeCall(wechatDownloadURL):        tc.probe,
				},
			}
			res := runBrewCasks(context.Background(), r, UpdateOptions{Config: DefaultConfig()})
			if res.Err != nil {
				t.Fatal(res.Err)
			}
			if last := r.calls[len(r.calls)-1]; last != "brew upgrade --cask --greedy wechat" {
				t.Fatalf("last call = %q, want the upgrade to keep wechat", last)
			}
			if res.Output != "" {
				t.Fatalf("output = %q, want no skip note", res.Output)
			}
		})
	}
}

func TestRunBrewCasksUpgradesACaskWhoseDownloadIsCached(t *testing.T) {
	cache, cacheOut := emptyBrewCache(t)
	// The download an interrupted upgrade left behind: Homebrew verifies it
	// against the checksum and installs it without the server.
	cacheDownload(t, cache, wechatDownloadURL, "xWeChatMac_universal_4.2.1.98_270690.dmg")
	// A partial download beside it does not count against it.
	cacheDownload(t, cache, wechatDownloadURL, "WeChat.dmg.incomplete")
	r := &recordingRunner{
		paths: map[string]bool{"brew": true},
		outputs: map[string]CommandOutput{
			"brew outdated --quiet --cask --greedy": {Stdout: "wechat\n"},
			"brew info --json=v2 --cask wechat":     {Stdout: codexWechatInfo},
			caskProbeCall(wechatDownloadURL):        {Stdout: "0 28 000 0.000000 0.000000 ip=\n"},
			"brew --cache":                          cacheOut,
		},
	}

	res := runBrewCasks(context.Background(), r, UpdateOptions{Config: DefaultConfig()})
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	wantCalls := []string{
		"brew update --force",
		"brew outdated --quiet --cask --greedy",
		"brew info --json=v2 --cask wechat",
		caskProbeCall(wechatDownloadURL),
		"brew --cache",
		"brew upgrade --cask --greedy wechat",
	}
	if !reflect.DeepEqual(r.calls, wantCalls) {
		t.Fatalf("calls = %#v, want %#v", r.calls, wantCalls)
	}
	if res.Output != "" {
		t.Fatalf("output = %q, want no skip note", res.Output)
	}
}

func TestRunBrewCasksSkipsACaskHomebrewMustDownloadAgain(t *testing.T) {
	for _, tc := range []struct {
		name   string
		info   string
		cached func(t *testing.T, cache string)
	}{
		{"partial download", codexWechatInfo, func(t *testing.T, cache string) {
			cacheDownload(t, cache, wechatDownloadURL, "xWeChatMac_universal_4.2.1.98_270690.dmg.incomplete")
		}},
		{"older version's download", codexWechatInfo, func(t *testing.T, cache string) {
			cacheDownload(t, cache, strings.Replace(wechatDownloadURL, "4.2.1.98_270690", "4.2.1.96_270688", 1), "xWeChatMac_universal_4.2.1.96_270688.dmg")
		}},
		{"no checksum to verify it", `{"casks":[{"token":"wechat","url":"` + wechatDownloadURL + `","sha256":"no_check"}]}`, func(t *testing.T, cache string) {
			cacheDownload(t, cache, wechatDownloadURL, "xWeChatMac_universal_4.2.1.98_270690.dmg")
		}},
		{"two finished downloads under the url", codexWechatInfo, func(t *testing.T, cache string) {
			cacheDownload(t, cache, wechatDownloadURL, "xWeChatMac_universal_4.2.1.98_270690.dmg")
			cacheDownload(t, cache, wechatDownloadURL, "WeChat.dmg")
		}},
		{"folder under the url", codexWechatInfo, func(t *testing.T, cache string) {
			sum := sha256.Sum256([]byte(wechatDownloadURL))
			if err := os.Mkdir(filepath.Join(cache, "downloads", hex.EncodeToString(sum[:])+"--WeChat.dmg"), 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		{"no downloads folder", codexWechatInfo, func(t *testing.T, cache string) {
			if err := os.Remove(filepath.Join(cache, "downloads")); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache, cacheOut := emptyBrewCache(t)
			tc.cached(t, cache)
			r := &recordingRunner{
				paths: map[string]bool{"brew": true},
				outputs: map[string]CommandOutput{
					"brew outdated --quiet --cask --greedy": {Stdout: "wechat\n"},
					"brew info --json=v2 --cask wechat":     {Stdout: tc.info},
					caskProbeCall(wechatDownloadURL):        {Stdout: "0 28 000 0.000000 0.000000 ip=\n"},
					"brew --cache":                          cacheOut,
				},
			}
			res := runBrewCasks(context.Background(), r, UpdateOptions{Config: DefaultConfig()})
			if res.Err != nil {
				t.Fatal(res.Err)
			}
			for _, call := range r.calls {
				if strings.HasPrefix(call, "brew upgrade") {
					t.Fatalf("ran %q, want wechat skipped", call)
				}
			}
			if !strings.Contains(res.Output, "skipped wechat") {
				t.Fatalf("output = %q, want a skip note", res.Output)
			}
		})
	}
}

func TestRunBrewCasksKeepsEveryCaskWhenTheCacheIsUnknown(t *testing.T) {
	notDir := filepath.Join(t.TempDir(), "cache")
	if err := os.WriteFile(notDir, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, cacheOut := range []CommandOutput{
		{Err: errors.New("exit status 1"), Stderr: "Error: something broke"},
		{Stdout: "\n"},
		{Stdout: "Library/Caches/Homebrew\n"},
		{Stdout: notDir + "\n"},
	} {
		r := &recordingRunner{
			paths: map[string]bool{"brew": true},
			outputs: map[string]CommandOutput{
				"brew outdated --quiet --cask --greedy": {Stdout: "wechat\n"},
				"brew info --json=v2 --cask wechat":     {Stdout: codexWechatInfo},
				caskProbeCall(wechatDownloadURL):        {Stdout: "0 28 000 0.000000 0.000000 ip=\n"},
				"brew --cache":                          cacheOut,
			},
		}
		res := runBrewCasks(context.Background(), r, UpdateOptions{Config: DefaultConfig()})
		if res.Err != nil {
			t.Fatal(res.Err)
		}
		if last := r.calls[len(r.calls)-1]; last != "brew upgrade --cask --greedy wechat" {
			t.Fatalf("brew --cache %#v: calls = %#v, want wechat kept", cacheOut, r.calls)
		}
	}
}

func TestRunBrewCasksUpgradesAllWhenBrewInfoFails(t *testing.T) {
	for _, info := range []CommandOutput{
		{Err: errors.New("exit status 1"), Stderr: "Error: Cask 'wechat' is unavailable"},
		{Stdout: "not json"},
		{Stdout: `{"casks":[{"token":"wechat","url":""}]}`},
		{Stdout: `{"casks":[{"token":"wechat","url":"git://example.com/wechat.git"}]}`},
	} {
		r := &recordingRunner{
			paths: map[string]bool{"brew": true},
			outputs: map[string]CommandOutput{
				"brew outdated --quiet --cask --greedy": {Stdout: "wechat\n"},
				"brew info --json=v2 --cask wechat":     info,
			},
		}
		res := runBrewCasks(context.Background(), r, UpdateOptions{Config: DefaultConfig()})
		if res.Err != nil {
			t.Fatal(res.Err)
		}
		want := []string{
			"brew update --force",
			"brew outdated --quiet --cask --greedy",
			"brew info --json=v2 --cask wechat",
			"brew upgrade --cask --greedy wechat",
		}
		if !reflect.DeepEqual(r.calls, want) {
			t.Fatalf("brew info %#v: calls = %#v, want %#v", info, r.calls, want)
		}
	}
}

func TestRunBrewCasksDoesNotProbeWhenHomebrewDownloadsAnotherWay(t *testing.T) {
	old := homebrewDownloadSetting
	t.Cleanup(func() { homebrewDownloadSetting = old })
	var gotPath string
	homebrewDownloadSetting = func(brewPath string) string {
		gotPath = brewPath
		return "https_proxy in /opt/homebrew/etc/homebrew/brew.env"
	}
	r := &recordingRunner{
		paths: map[string]bool{"brew": true},
		outputs: map[string]CommandOutput{
			"brew outdated --quiet --cask --greedy": {Stdout: "wechat\n"},
		},
	}

	res := runBrewCasks(context.Background(), r, UpdateOptions{Config: DefaultConfig()})
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	want := []string{
		"brew update --force",
		"brew outdated --quiet --cask --greedy",
		"brew upgrade --cask --greedy wechat",
	}
	if !reflect.DeepEqual(r.calls, want) {
		t.Fatalf("calls = %#v, want %#v", r.calls, want)
	}
	if gotPath != "/bin/brew" {
		t.Fatalf("setting check got brew path %q, want the brew on PATH", gotPath)
	}
}

func TestRunBrewCasksProbesOnlyPlainCurlDownloadsAndMatchesFullTokens(t *testing.T) {
	_, cacheOut := emptyBrewCache(t)
	// Homebrew fetches all but the tap cask some other way: from a local
	// file, with git (as for font-source-code-pro), with a strategy the cask
	// names, or through Apache's mirror chooser.
	info := `{"casks":[` +
		`{"token":"local","full_token":"local","url":"file:///tmp/local.dmg"},` +
		`{"token":"font-source-code-pro","full_token":"font-source-code-pro","url":"https://github.com/google/fonts.git","url_specs":{"branch":"main","only_path":"ofl/sourcecodepro"},"sha256":"no_check"},` +
		`{"token":"posted","full_token":"posted","url":"https://posted.example.com/get","url_specs":{"using":"post","data":{"id":"1"}}},` +
		`{"token":"mirrored","full_token":"mirrored","url":"https://www.apache.org/dyn/closer.lua?path=tool/tool.dmg"},` +
		`{"token":"tool","full_token":"someone/tap/tool","url":"http://downloads.example.com/tool.zip","sha256":"no_check"}]}`
	r := &recordingRunner{
		paths: map[string]bool{"brew": true},
		outputs: map[string]CommandOutput{
			"brew outdated --quiet --cask --greedy":                                                  {Stdout: "local\nfont-source-code-pro\nposted\nmirrored\nsomeone/tap/tool\n"},
			"brew info --json=v2 --cask local font-source-code-pro posted mirrored someone/tap/tool": {Stdout: info},
			caskProbeCall("http://downloads.example.com/tool.zip"):                                   {Stdout: "0 6 000 0.000000 0.000000 ip=\n"},
			"brew --cache": cacheOut,
		},
	}

	res := runBrewCasks(context.Background(), r, UpdateOptions{Config: DefaultConfig()})
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	if last := r.calls[len(r.calls)-1]; last != "brew upgrade --cask --greedy local font-source-code-pro posted mirrored" {
		t.Fatalf("calls = %#v, want every cask but the tap cask upgraded", r.calls)
	}
	if !strings.Contains(res.Output, "skipped someone/tap/tool") || !strings.Contains(res.Output, "downloads.example.com") {
		t.Fatalf("output = %q, want a note for the tap cask", res.Output)
	}
}

func TestRunBrewCasksChecksEachServerOnce(t *testing.T) {
	const ghosttyURL = "https://GitHub.com:443/ghostty-org/ghostty/releases/download/v1.3.0/Ghostty.dmg"
	info := `{"casks":[` +
		`{"token":"codex","full_token":"codex","url":"` + codexDownloadURL + `"},` +
		`{"token":"ghostty","full_token":"ghostty","url":"` + ghosttyURL + `"},` +
		`{"token":"wechat","full_token":"wechat","url":"` + wechatDownloadURL + `"}]}`
	for _, tc := range []struct {
		name        string
		probe       string
		wantUpgrade string
		wantSkipped []string
	}{
		{"wechat's server down", answered + neverWechat, "brew upgrade --cask --greedy codex ghostty", []string{"wechat"}},
		{"github down", "1 0 200 1.200000 1.260000 ip=58.251.60.29\n0 7 000 0.000000 0.000000 ip=\n", "brew upgrade --cask --greedy wechat", []string{"codex", "ghostty"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, cacheOut := emptyBrewCache(t)
			r := &recordingRunner{
				paths: map[string]bool{"brew": true},
				outputs: map[string]CommandOutput{
					"brew outdated --quiet --cask --greedy":           {Stdout: "codex\nghostty\nwechat\n"},
					"brew info --json=v2 --cask codex ghostty wechat": {Stdout: info},
					// ghostty's server is codex's, so it gets no request of its own.
					caskProbeCall(codexDownloadURL, wechatDownloadURL): {Stdout: tc.probe},
					"brew --cache": cacheOut,
				},
			}
			res := runBrewCasks(context.Background(), r, UpdateOptions{Config: DefaultConfig()})
			if res.Err != nil {
				t.Fatal(res.Err)
			}
			if last := r.calls[len(r.calls)-1]; last != tc.wantUpgrade {
				t.Fatalf("calls = %#v, want last %q", r.calls, tc.wantUpgrade)
			}
			if got := strings.Count(res.Output, "skipped "); got != len(tc.wantSkipped) {
				t.Fatalf("output = %q, want %d notes", res.Output, len(tc.wantSkipped))
			}
			for _, name := range tc.wantSkipped {
				if !strings.Contains(res.Output, "skipped "+name+":") {
					t.Fatalf("output = %q, want a note for %s", res.Output, name)
				}
			}
		})
	}
}

func TestRunBrewCasksKeepsSkipNotesWhenTheUpgradeFails(t *testing.T) {
	_, cacheOut := emptyBrewCache(t)
	r := &recordingRunner{
		paths: map[string]bool{"brew": true},
		outputs: map[string]CommandOutput{
			"brew outdated --quiet --cask --greedy":            {Stdout: "codex\nwechat\n"},
			"brew info --json=v2 --cask codex wechat":          {Stdout: codexWechatInfo},
			caskProbeCall(codexDownloadURL, wechatDownloadURL): {Stdout: answered + neverWechat},
			"brew --cache":                       cacheOut,
			"brew upgrade --cask --greedy codex": {Err: errors.New("exit status 1"), Stderr: "Error: codex: Download failed"},
		},
	}

	res := runBrewCasks(context.Background(), r, UpdateOptions{Config: DefaultConfig()})
	if res.Err == nil {
		t.Fatal("want the failed upgrade reported")
	}
	if !strings.Contains(res.Output, "skipped wechat") || !strings.Contains(res.Output, "Error: codex: Download failed") {
		t.Fatalf("output = %q, want the skip note and brew's error", res.Output)
	}
}

func TestRunBrewCasksDryRunDoesNotProbe(t *testing.T) {
	r := &recordingRunner{
		paths: map[string]bool{"brew": true},
		outputs: map[string]CommandOutput{
			"brew outdated --quiet --cask --greedy": {Stdout: "wechat\n"},
		},
	}
	res := runBrewCasks(context.Background(), r, UpdateOptions{DryRun: true, Config: DefaultConfig()})
	if res.Status != StatusDryRun {
		t.Fatalf("status = %q, want dry run", res.Status)
	}
	if want := []string{"brew outdated --quiet --cask --greedy"}; !reflect.DeepEqual(r.calls, want) {
		t.Fatalf("calls = %#v, want %#v", r.calls, want)
	}
}

func TestRunUpdatePrintsTheSkippedCask(t *testing.T) {
	cfg := DefaultConfig()
	cfg.TaskOrder = []string{"cask"}
	cfg.ProgressWidth = 8
	cfg.Color = false
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := SaveConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	_, cacheOut := emptyBrewCache(t)
	r := &recordingRunner{
		paths: map[string]bool{"brew": true},
		outputs: map[string]CommandOutput{
			"brew outdated --quiet --cask --greedy": {Stdout: "codex\nwechat\n"},
			"brew info --json=v2 --cask wechat":     {Stdout: codexWechatInfo},
			caskProbeCall(wechatDownloadURL):        {Stdout: "0 28 000 0.000000 0.000000 ip=\n", Err: errors.New("exit status 28")},
			"brew --cache":                          cacheOut,
		},
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	app := &App{Out: &stdout, Err: &stderr, Runner: r}

	// The Check menu updates one package this way.
	code := app.Run([]string{"update", "--config", path, "--package", "cask:wechat"})
	if code != 0 {
		t.Fatalf("code = %d, stderr = %q", code, stderr.String())
	}
	wantErr := "cask: skipped wechat: could not reach its download server dldir1.qq.com; try again later\n"
	if stderr.String() != wantErr {
		t.Fatalf("stderr = %q, want %q", stderr.String(), wantErr)
	}
	if strings.Contains(stdout.String(), "└── wechat") {
		t.Fatalf("stdout = %q, listed the skipped cask as upgraded", stdout.String())
	}
	for _, call := range r.calls {
		if strings.HasPrefix(call, "brew upgrade") {
			t.Fatalf("ran %q", call)
		}
	}
}

func TestCurlNeverConnected(t *testing.T) {
	for _, tc := range []struct {
		exit, code, connect, pretransfer, ip string
		want                                 bool
	}{
		{"6", "000", "0.000000", "0.000000", "", true},
		{"7", "000", "0.000000", "0.000000", "", true},
		{"28", "000", "0.000000", "0.000000", "", true},
		{"28", "000", "0.000000", "0.000017", "127.0.0.1", false},
		{"28", "000", "0.000000", "0.000017", "", false},
		{"28", "000", "0.000000", "0.000000", "127.0.0.1", false},
		{"28", "000", "0.250000", "0.000000", "", false},
		{"28", "200", "0.000000", "0.000000", "", false},
		{"0", "200", "0.100000", "0.150000", "140.82.113.4", false},
		{"0", "000", "0.000000", "0.000000", "", false},
		{"35", "000", "0.000000", "0.000000", "", false},
		{"56", "000", "0.000000", "0.000000", "", false},
		{"7", "000", "", "0.000000", "", false},
		{"7", "000", "0.000000", "", "", false},
	} {
		if got := curlNeverConnected(tc.exit, tc.code, tc.connect, tc.pretransfer, tc.ip); got != tc.want {
			t.Errorf("curlNeverConnected(%q, %q, %q, %q, %q) = %v, want %v", tc.exit, tc.code, tc.connect, tc.pretransfer, tc.ip, got, tc.want)
		}
	}
}

func TestHomebrewDownloadSettingInReadsEnvironmentAndBrewEnv(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	write := func(path, text string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	env := func(values map[string]string) func(string) string {
		values["HOME"] = home
		return func(name string) string { return values[name] }
	}
	missing := filepath.Join(dir, "missing.env")
	quiet := write(filepath.Join(dir, "quiet.env"), "HOMEBREW_NO_ANALYTICS=1\nexport https_proxy=http://127.0.0.1:7890\nHTTPS_PROXY=http://127.0.0.1:7890\n# https_proxy=x\n")
	proxy := write(filepath.Join(dir, "proxy.env"), "HOMEBREW_NO_ANALYTICS=1\n  https_proxy=http://127.0.0.1:7890\n")
	curlrc := write(filepath.Join(dir, "curlrc.env"), "HOMEBREW_CURLRC=/Users/me/.curlrc")
	mirror := write(filepath.Join(dir, "mirror.env"), "HOMEBREW_ARTIFACT_DOMAIN=https://mirror.example.com\n")
	unreadable := filepath.Join(dir, "dir.env")
	if err := os.Mkdir(unreadable, 0o755); err != nil {
		t.Fatal(err)
	}
	// A prefix file that moves the user file, which sets a proxy there.
	moved := write(filepath.Join(dir, "moved.env"), "HOMEBREW_XDG_CONFIG_HOME="+filepath.Join(dir, "elsewhere")+"\n")
	movedUser := write(filepath.Join(dir, "elsewhere", "homebrew", "brew.env"), "all_proxy=socks5h://127.0.0.1:1080\n")
	defaultUser := filepath.Join(home, ".homebrew", "brew.env")

	for _, tc := range []struct {
		name   string
		getenv func(string) string
		files  []string
		want   string
	}{
		{"nothing set", env(map[string]string{}), []string{missing, quiet}, ""},
		{"curlrc in the environment", env(map[string]string{"HOMEBREW_CURLRC": "1"}), nil, "HOMEBREW_CURLRC"},
		{"brewed curl in the environment", env(map[string]string{"HOMEBREW_FORCE_BREWED_CURL": "1"}), nil, "HOMEBREW_FORCE_BREWED_CURL"},
		{"proxy in a system file", env(map[string]string{}), []string{missing, quiet, proxy}, "https_proxy in " + proxy},
		{"curlrc in a system file", env(map[string]string{}), []string{curlrc}, "HOMEBREW_CURLRC in " + curlrc},
		{"mirror in a system file", env(map[string]string{}), []string{mirror}, "HOMEBREW_ARTIFACT_DOMAIN in " + mirror},
		{"unreadable system file", env(map[string]string{}), []string{unreadable}, unreadable},
		{"user file moved by a prefix file", env(map[string]string{}), []string{moved}, "all_proxy in " + movedUser},
		{"user file moved by the environment", env(map[string]string{"HOMEBREW_XDG_CONFIG_HOME": filepath.Join(dir, "elsewhere")}), nil, "all_proxy in " + movedUser},
		{"XDG_CONFIG_HOME wins over the move", env(map[string]string{"XDG_CONFIG_HOME": filepath.Join(dir, "xdg")}), []string{moved}, ""},
	} {
		if got := homebrewDownloadSettingIn(tc.getenv, tc.files); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}

	write(defaultUser, "https_proxy=http://127.0.0.1:7890\n")
	if got, want := homebrewDownloadSettingIn(env(map[string]string{}), []string{quiet}), "https_proxy in "+defaultUser; got != want {
		t.Errorf("default user file: got %q, want %q", got, want)
	}
}

func TestBrewPrefixesFollowBinBrew(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "custom", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "custom", "bin"), filepath.Join(root, "linkedbin")); err != nil {
		t.Fatal(err)
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}

	prefixes := brewPrefixes(filepath.Join(root, "linkedbin", "brew"))
	wantPrefixes := []string{"/opt/homebrew", "/usr/local", filepath.Join(realRoot, "custom")}
	if !reflect.DeepEqual(prefixes, wantPrefixes) {
		t.Fatalf("prefixes = %#v, want %#v", prefixes, wantPrefixes)
	}
	files := brewEnvSystemFiles(prefixes)
	wantFiles := []string{
		"/etc/homebrew/brew.env",
		"/opt/homebrew/etc/homebrew/brew.env",
		"/usr/local/etc/homebrew/brew.env",
		filepath.Join(realRoot, "custom", "etc", "homebrew", "brew.env"),
	}
	if !reflect.DeepEqual(files, wantFiles) {
		t.Fatalf("files = %#v, want %#v", files, wantFiles)
	}
	if got := brewPrefixes("/opt/homebrew/bin/brew"); len(got) != 2 {
		t.Fatalf("prefixes = %#v, want the standard prefixes listed once", got)
	}
}

func TestBrewedCurlTurnsTheProbeOff(t *testing.T) {
	root := t.TempDir()
	bare := filepath.Join(root, "bare")
	if err := os.MkdirAll(filepath.Join(bare, "opt"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The curl formula installed: opt/curl links to its keg.
	brewed := filepath.Join(root, "brewed")
	keg := filepath.Join(brewed, "Cellar", "curl", "8.17.0")
	if err := os.MkdirAll(filepath.Join(keg, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keg, "bin", "curl"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(brewed, "opt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(keg, filepath.Join(brewed, "opt", "curl")); err != nil {
		t.Fatal(err)
	}
	// An uninstalled keg leaves no curl Homebrew could pick.
	dangling := filepath.Join(root, "dangling")
	if err := os.MkdirAll(filepath.Join(dangling, "opt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dangling, "Cellar", "curl", "8.17.0"), filepath.Join(dangling, "opt", "curl")); err != nil {
		t.Fatal(err)
	}

	if got := brewedCurl([]string{bare, dangling, filepath.Join(root, "missing")}); got != "" {
		t.Fatalf("brewedCurl = %q, want none", got)
	}
	want := "Homebrew's curl at " + filepath.Join(brewed, "opt", "curl", "bin", "curl")
	if got := brewedCurl([]string{bare, brewed}); got != want {
		t.Fatalf("brewedCurl = %q, want %q", got, want)
	}
}

func TestHomebrewCurlServerFollowsTheDownloadStrategy(t *testing.T) {
	for _, tc := range []struct {
		url           string
		namesStrategy bool
		wantOrigin    string
	}{
		{"https://dldir1.qq.com/weixin/WeChat.dmg", false, "https://dldir1.qq.com:443"},
		{"http://Downloads.Example.com:8080/tool.zip", false, "http://downloads.example.com:8080"},
		{"https://example.com/tool.git?ref=main", false, "https://example.com:443"},
		{"https://example.com/tool.dmg", true, ""},
		{"https://github.com/google/fonts.git", false, ""},
		{"https://example.com/repo.git", false, ""},
		{"https://git.sr.ht/~someone/tool", false, ""},
		{"https://tangled.sh/someone/tool", false, ""},
		{"https://www.apache.org/dyn/closer.cgi?path=tool.dmg", false, ""},
		{"https://files.pythonhosted.org/packages/tool.tar.gz", false, ""},
		{"https://svn.example.com/tool", false, ""},
		{"https://downloads.sourceforge.net/svnroot/tool", false, ""},
		{"https://ghcr.io/v2/someone/tool/blobs/sha256:00", false, ""},
		{"ftp://example.com/tool.dmg", false, ""},
		{"https:///tool.dmg", false, ""},
	} {
		origin, _, ok := homebrewCurlServer(caskDownload{url: tc.url, namesStrategy: tc.namesStrategy})
		if origin != tc.wantOrigin || ok != (tc.wantOrigin != "") {
			t.Errorf("homebrewCurlServer(%q, using %v) = %q, %v, want %q", tc.url, tc.namesStrategy, origin, ok, tc.wantOrigin)
		}
	}
}

func TestBrewEnvUserFilesFollowsBinBrew(t *testing.T) {
	env := func(values map[string]string) func(string) string {
		return func(name string) string { return values[name] }
	}
	for _, tc := range []struct {
		name        string
		getenv      func(string) string
		configHomes []string
		want        []string
	}{
		{"default", env(map[string]string{"HOME": "/Users/me"}), []string{""}, []string{"/Users/me/.homebrew/brew.env"}},
		{"XDG_CONFIG_HOME", env(map[string]string{"HOME": "/Users/me", "XDG_CONFIG_HOME": "/Users/me/.config"}), []string{"/elsewhere"}, []string{"/Users/me/.config/homebrew/brew.env"}},
		{"moved", env(map[string]string{"HOME": "/Users/me"}), []string{"/elsewhere"}, []string{"/elsewhere/homebrew/brew.env"}},
		{"moved by a file", env(map[string]string{"HOME": "/Users/me"}), []string{"", "/elsewhere"}, []string{"/Users/me/.homebrew/brew.env", "/elsewhere/homebrew/brew.env"}},
	} {
		if got := brewEnvUserFiles(tc.getenv, tc.configHomes); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: files = %#v, want %#v", tc.name, got, tc.want)
		}
	}
}
