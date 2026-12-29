package www

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestEmbeddedBundleIntegrity(t *testing.T) {
	t.Parallel()

	// Go source files, Node test files, and retired legacy multi-page assets must never be embedded into www.FS.
	for _, excluded := range []string{
		"embed.go",
		"embed_test.go",
		"app_test.mjs",
		"stream.html",
		"player.js",
		"playback.html",
		"playback.js",
	} {
		if _, err := fs.Stat(FS, excluded); err == nil {
			t.Fatalf("%s must not be embedded in www.FS", excluded)
		}
	}

	// All expected text assets exist, are valid UTF-8, have no BOM, and use LF line endings.
	textAssets := []string{
		"index.html",
		"app.css",
		"app.js",
		"capture.js",
		"live_view.js",
		"playback_view.js",
		"login.html",
		"manifest.webmanifest",
		"icon.svg",
	}
	contents := make(map[string]string, len(textAssets))
	for _, name := range textAssets {
		data, err := fs.ReadFile(FS, name)
		if err != nil {
			t.Fatalf("read embedded %s: %v", name, err)
		}
		if len(data) == 0 {
			t.Errorf("%s is empty", name)
		}
		if !utf8.Valid(data) {
			t.Errorf("%s is not valid UTF-8", name)
		}
		if bytes.HasPrefix(data, []byte{0xEF, 0xBB, 0xBF}) {
			t.Errorf("%s contains UTF-8 BOM", name)
		}
		if bytes.Contains(data, []byte("\r\n")) {
			t.Errorf("%s contains CRLF line endings", name)
		}
		contents[name] = string(data)
	}

	// Binary PWA icons exist and are non-empty.
	for _, icon := range []string{"icon-180.png", "icon-192.png", "icon-512.png"} {
		data, err := fs.ReadFile(FS, icon)
		if err != nil {
			t.Fatalf("read embedded %s: %v", icon, err)
		}
		if len(data) == 0 {
			t.Errorf("%s is empty", icon)
		}
	}

	// Validate manifest.webmanifest schema & relative paths.
	var manifest struct {
		Display  string `json:"display"`
		StartURL string `json:"start_url"`
		Scope    string `json:"scope"`
		Icons    []struct {
			Src string `json:"src"`
		} `json:"icons"`
	}
	if err := json.Unmarshal([]byte(contents["manifest.webmanifest"]), &manifest); err != nil {
		t.Fatalf("manifest.webmanifest invalid JSON: %v", err)
	}
	if manifest.Display != "standalone" || manifest.StartURL != "./" || manifest.Scope != "./" {
		t.Errorf("unexpected manifest fields: %+v", manifest)
	}
	for _, ic := range manifest.Icons {
		if strings.HasPrefix(ic.Src, "/") {
			t.Errorf("manifest icon src %q must be relative", ic.Src)
		}
		if _, err := fs.Stat(FS, ic.Src); err != nil {
			t.Errorf("manifest icon %q missing from www.FS: %v", ic.Src, err)
		}
	}

	// Verify consistent subpath-safe relative API and page references across HTML/JS/CSS files.
	expectedSnippets := map[string][]string{
		"index.html": {
			`href="app.css"`,
			`src="app.js"`,
			`id="app-root"`,
			"摄像头列表",
		},
		"app.css": {
			"[hidden]",
			".view-home",
			".view-live",
			".view-playback",
			".view-message",
		},
		"app.js": {
			"export function parseRoute",
			"export function sanitizeSavedHash",
			"export function createAppController",
			"api/streams",
			"api/webrtc/ice",
			"./live_view.js",
			"./playback_view.js",
			"摄像头列表",
			"查看",
			"对讲",
			"回放",
			"无权限访问",
		},
		"live_view.js": {
			"export function mountLiveView",
			"createElementNS",
			"api/streams",
			"api/ptz",
			"api/ws?src=",
			"声音已开",
			"无权限访问",
		},
		"playback_view.js": {
			"export function mountPlaybackView",
			"api/streams",
			"api/playback/dates?src=",
			"api/playback/events?src=",
			"api/playback/ws?src=",
			"playback/play",
			"playback/pause",
			"playback/state",
			"倍速播放无声音",
			"无权限访问",
		},
	}
	subpathBlocklist := []string{
		"'/api/", `"/api/`,
		"'/login", `"/login`,
		"'/logout", `"/logout`,
		"'/app.css", `"/app.css`,
		"'/app.js", `"/app.js`,
		"'/capture.js", `"/capture.js`,
		"'/live_view.js", `"/live_view.js`,
		"'/playback_view.js", `"/playback_view.js`,
		`href="/`, `src="/`,
		"href='/", "src='/",
	}
	for file, snippets := range expectedSnippets {
		src := contents[file]
		for _, want := range snippets {
			if !strings.Contains(src, want) {
				t.Errorf("%s missing expected reference %q", file, want)
			}
		}
	}
	// Guard against root-absolute URLs that would break reverse-proxy subpaths across all SPA assets.
	for _, file := range []string{"index.html", "app.css", "app.js", "capture.js", "live_view.js", "playback_view.js"} {
		src := contents[file]
		for _, bad := range subpathBlocklist {
			if strings.Contains(src, bad) {
				t.Errorf("%s contains non-subpath-safe absolute path %q", file, bad)
			}
		}
	}

	// Enforce XSS-safe DOM construction across all SPA JavaScript modules.
	for _, spaJS := range []string{"app.js", "capture.js", "live_view.js", "playback_view.js"} {
		src := contents[spaJS]
		for _, forbidden := range []string{
			".innerHTML",
			".outerHTML",
			"insertAdjacentHTML",
			"document.write",
		} {
			if strings.Contains(src, forbidden) {
				t.Errorf("%s contains disallowed pattern %q", spaJS, forbidden)
			}
		}
	}

	// Enforce SPA scoping and hash-only back navigation in modular view scripts.
	for _, viewJS := range []string{"live_view.js", "playback_view.js"} {
		src := contents[viewJS]
		for _, forbidden := range []string{
			`href="./"`,
			"href='./'",
			`href = "./"`,
			`href = './'`,
			"document.getElementById",
			"document.querySelectorAll",
		} {
			if strings.Contains(src, forbidden) {
				t.Errorf("%s contains disallowed pattern %q", viewJS, forbidden)
			}
		}
	}

	// LoginTemplate must execute cleanly.
	var rendered bytes.Buffer
	if err := LoginTemplate().Execute(&rendered, struct{ Next, Error string }{Next: "./", Error: ""}); err != nil {
		t.Fatalf("LoginTemplate().Execute: %v", err)
	}
	if !strings.Contains(rendered.String(), "login") {
		t.Errorf("rendered login template looks unexpected: %q", rendered.String())
	}
}
