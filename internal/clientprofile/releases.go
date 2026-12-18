package clientprofile

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/mod/semver"
)

// Releases shares a release cache between the scheduler, the console and one
// gateway's requests. Only an explicit or scheduled refresh does network I/O.
type Releases struct {
	Transport http.RoundTripper
	Store     interface {
		PutSettings(context.Context, map[string]string) error
	}
	Logger *slog.Logger

	scheduleMu sync.Mutex
	stop       func()

	mu        sync.Mutex
	cache     map[string]Release // keyed by URL, shared by CLI and TUI
	running   chan struct{}
	reference string
}

// Release records both the latest attempt and the last successful fetch. A
// failed refresh keeps the previous version visible with its original date.
type Release struct {
	Source    string `json:"source"`
	Version   string `json:"version,omitempty"`
	CheckedAt string `json:"checked_at,omitempty"`
	FetchedAt string `json:"fetched_at,omitempty"`
	Error     string `json:"error,omitempty"`
}

type releaseSource struct {
	url   string
	parse func([]byte) string
}

func npm(name string) releaseSource {
	return releaseSource{"https://registry.npmjs.org/" + name + "/latest", jsonVersion}
}

func github(repo string) releaseSource {
	return releaseSource{"https://api.github.com/repos/" + repo + "/releases/latest", githubVersion}
}

func extension(publisher, name string) releaseSource {
	return releaseSource{"https://" + publisher + ".gallery.vsassets.io/_apis/public/gallery/publisher/" + publisher + "/extension/" + name + "/latest/assetbyname/Microsoft.VisualStudio.Code.Manifest", jsonVersion}
}

// URLs are fixed here. Never follow links (including download links) from a
// response, or accept a destination, credentials or headers from the console.
var releaseSources = map[string]releaseSource{
	"claude-code":       npm("@anthropic-ai/claude-code"),
	"codex":             npm("@openai/codex"),
	"codex-tui":         npm("@openai/codex"),
	"codex-desktop":     {"https://persistent.oaistatic.com/codex-app-prod/appcast.xml", appcastVersion},
	"codex-desktop-win": {"https://persistent.oaistatic.com/codex-app-prod/windows-store-update.json", windowsDesktopVersion},
	"codex-vscode":      extension("openai", "chatgpt"),
	"openclaw":          npm("openclaw"),
	"pi":                npm("@earendil-works/pi-coding-agent"),
	"omp":               npm("@oh-my-pi/pi-coding-agent"),
	"opencode":          npm("@opencode/cli"),
	"ohmyopencode":      npm("oh-my-opencode"),
	"kilo-code":         npm("@kilocode/cli"),
	"roocode":           github("RooCodeInc/Roo-Code"),
	"cline":             github("cline/cline"),
	"crush":             github("charmbracelet/crush"),
	"droid":             npm("@factory/cli"),
	"qwencode":          npm("@qwen-code/qwen-code"),
	"hermes":            github("NousResearch/hermes-agent"),
	"zcode":             github("zai-org/ZCode"),
	"qoder":             npm("@qoder-ai/qodercli"),
	"kimi-code":         npm("@moonshot-ai/kimi-code"),
	"craft-agent":       github("craft-ai-agents/craft-agents-oss"),
	"trae":              {"https://api.trae.ai/icube/api/v1/native/version/trae/latest", traeVersion},
	"github-copilot":    extension("github", "copilot-chat"),
	"workbuddy":         {"https://api.github.com/repos/microsoft/winget-pkgs/contents/manifests/t/Tencent/WorkBuddy", wingetVersion},
	"cursor":            {"https://cursor.com/api/download?platform=win32-x64-user&releaseTrack=stable", jsonVersion},
	"deepseek-harness":  npm("@deepseek-ai/dsh"),
	"mimo-code":         github("XiaomiMiMo/MiMo-Code"),
	"grok-cli":          {"https://x.ai/cli/stable", func(data []byte) string { return string(data) }},
}

func jsonVersion(data []byte) string {
	var pkg struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(data, &pkg) != nil {
		return ""
	}
	return pkg.Version
}

func githubVersion(data []byte) string {
	var release struct {
		Tag string `json:"tag_name"`
	}
	if json.Unmarshal(data, &release) != nil {
		return ""
	}
	return release.Tag
}

func appcastVersion(data []byte) string {
	var feed struct {
		Versions []string `xml:"channel>item>shortVersionString"`
	}
	if xml.Unmarshal(data, &feed) != nil || len(feed.Versions) == 0 {
		return ""
	}
	return feed.Versions[0]
}

// windowsDesktopVersion reads the application version published for the
// Windows desktop app. The manifest's buildVersion is deliberately ignored: it
// is the four-part MSIX package number, not the three-part releaseVersion the
// app reports in its client handshake and User-Agent.
func windowsDesktopVersion(data []byte) string {
	var release struct {
		ReleaseVersion string `json:"releaseVersion"`
	}
	if json.Unmarshal(data, &release) != nil {
		return ""
	}
	return release.ReleaseVersion
}

func traeVersion(data []byte) string {
	var result struct {
		Data struct {
			Manifest map[string]struct {
				Versions []struct{ Arch, Region, Version string }
			}
		}
	}
	if json.Unmarshal(data, &result) != nil {
		return ""
	}
	for _, item := range result.Data.Manifest["win32"].Versions {
		if item.Arch == "x64" && item.Region == "cn" {
			return item.Version
		}
	}
	return ""
}

func wingetVersion(data []byte) string {
	var entries []struct{ Type, Name string }
	if json.Unmarshal(data, &entries) != nil {
		return ""
	}
	var best string
	for _, entry := range entries {
		v := "v" + entry.Name
		if entry.Type == "dir" && semver.IsValid(v) && semver.Prerelease(v) == "" && semver.Compare(v, best) > 0 {
			best = v
		}
	}
	return best
}

// ReleaseIDs lists only the channels backed by a fixed public release source.
func ReleaseIDs() []string {
	ids := make([]string, 0, len(releaseSources))
	for _, profile := range profiles {
		if _, ok := releaseSources[profile.ID]; ok {
			ids = append(ids, profile.ID)
		}
	}
	return ids
}

// Snapshot returns a copy indexed by the stable profile IDs. Source metadata is
// available even before the first check.
func (r *Releases) Snapshot() map[string]Release {
	versions, _ := r.snapshot()
	return versions
}

// Take the reference and the release records under one lock so a refresh cannot
// change the version between the console's table and its header preview.
func (r *Releases) snapshot() (map[string]Release, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	result := make(map[string]Release, len(releaseSources))
	for id, source := range releaseSources {
		info := r.cache[source.url]
		info.Source = source.url
		result[id] = info
	}
	return result, r.reference
}

// Refresh joins concurrent checks and limits how often a console can hit the
// public registries. The lock is never held across network I/O.
func (r *Releases) Refresh(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	r.mu.Lock()
	if done := r.running; done != nil {
		r.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
		}
		return
	}
	r.running = make(chan struct{})
	if r.cache == nil {
		r.cache = make(map[string]Release)
	}
	now := time.Now()
	pending := make(map[string]releaseSource)
	for _, source := range releaseSources {
		info := r.cache[source.url]
		ttl := 15 * time.Minute
		if info.Error != "" {
			ttl = time.Minute
		}
		if checked, err := time.Parse(time.RFC3339, info.CheckedAt); err != nil || checked.After(now) || now.Sub(checked) >= ttl {
			pending[source.url] = source
		}
	}
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		close(r.running)
		r.running = nil
		r.mu.Unlock()
	}()

	if len(pending) == 0 {
		return
	}
	bounded, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	client := &http.Client{
		Transport: r.Transport, Timeout: 8 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	var wg sync.WaitGroup
	slots := make(chan struct{}, 6)
	for _, source := range pending {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-slots }()
			version, failure := fetchRelease(bounded, client, source)
			if ctx.Err() != nil {
				return
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			info := r.cache[source.url]
			info.CheckedAt = time.Now().UTC().Format(time.RFC3339)
			info.Error = failure
			if failure == "" {
				info.Version, info.FetchedAt = version, info.CheckedAt
			}
			r.cache[source.url] = info
		}()
	}
	wg.Wait()
	if r.Store != nil && ctx.Err() == nil {
		if err := r.save(ctx); err != nil && r.Logger != nil {
			r.Logger.Warn("client_release_cache_write_failed", "error", err)
		}
	}
}

func fetchRelease(ctx context.Context, client *http.Client, source releaseSource) (string, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source.url, nil)
	if err != nil {
		return "", "invalid_source"
	}
	req.Header.Set("User-Agent", "Fluxgate-release-check")
	resp, err := client.Do(req)
	if err != nil {
		return "", "unreachable"
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	const maxBytes = 512 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil || len(data) > maxBytes {
		return "", "invalid_response"
	}
	version := strings.TrimPrefix(strings.TrimSpace(source.parse(data)), "v")
	if !validReleaseVersion(version) {
		return "", "invalid_version"
	}
	return version, ""
}

func validReleaseVersion(version string) bool {
	return len(version) <= 64 && semver.IsValid("v"+version) && strings.Count(version, ".") >= 2
}
