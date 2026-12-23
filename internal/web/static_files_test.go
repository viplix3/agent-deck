package web

import (
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func TestIndexCacheControl(t *testing.T) {
	s := NewServer(Config{Token: "test-token"})
	req := newLocalRequest(http.MethodGet, "/?token=test-token", nil)
	w := httptest.NewRecorder()
	s.handleIndex(w, req)
	if w.Code != 200 {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	cc := w.Header().Get("Cache-Control")
	if !strings.Contains(cc, "no-cache") {
		t.Errorf("Cache-Control missing no-cache: %q", cc)
	}
}

func TestIndexImportMap(t *testing.T) {
	s := NewServer(Config{Token: "test-token"})
	req := newLocalRequest(http.MethodGet, "/?token=test-token", nil)
	w := httptest.NewRecorder()
	s.handleIndex(w, req)
	body := w.Body.String()
	for _, want := range []string{
		`"preact"`,
		`"preact/hooks"`,
		`"htm/preact"`,
		`"@preact/signals"`,
		`"@xterm/xterm"`,
		`"@xterm/addon-fit"`,
		`"@xterm/addon-webgl"`,
		`<script type="importmap">`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("index.html missing %q", want)
		}
	}
}

func TestIndexThemeInit(t *testing.T) {
	s := NewServer(Config{Token: "test-token"})
	req := newLocalRequest(http.MethodGet, "/?token=test-token", nil)
	w := httptest.NewRecorder()
	s.handleIndex(w, req)
	body := w.Body.String()
	if !strings.Contains(body, "localStorage.getItem('theme')") {
		t.Error("index.html missing theme init script")
	}
	// theme init must appear before importmap
	themeIdx := strings.Index(body, "localStorage.getItem('theme')")
	importIdx := strings.Index(body, `<script type="importmap">`)
	if themeIdx > importIdx {
		t.Error("theme init script must appear before importmap")
	}
}

func TestIndexNoCDN(t *testing.T) {
	s := NewServer(Config{Token: "test-token"})
	req := newLocalRequest(http.MethodGet, "/?token=test-token", nil)
	w := httptest.NewRecorder()
	s.handleIndex(w, req)
	body := w.Body.String()
	if strings.Contains(body, "cdn.jsdelivr.net") {
		t.Error("index.html must not reference CDN URLs")
	}
}

func TestVendorFilesServed(t *testing.T) {
	s := NewServer(Config{})
	mux := http.NewServeMux()
	mux.Handle("/static/", http.StripPrefix("/static/", s.staticFileServer()))
	for _, path := range []string{
		"/static/vendor/preact.mjs",
		// vendor/tailwind.js was deleted in Phase 1 / Plan 03 (PERF-01).
		// The Tailwind Play CDN runtime is replaced by build-time compiled
		// /static/styles.css (see internal/web/static_files.go //go:generate).
		"/static/vendor/xterm.mjs",
		"/static/vendor/xterm.css",
		"/static/vendor/addon-fit.mjs",
		"/static/vendor/addon-webgl.mjs",
		// vendor/addon-canvas.js was deleted in Phase 8 / Plan 03 (PERF-C).
		// xterm v6 does not reference the canvas renderer anywhere in the
		// first-party code. The TerminalPanel.js fallback path still has a
		// `typeof window.CanvasAddon !== 'undefined'` guard which is now
		// always false, making the canvas fallback inert. See the 404 gate
		// in TestAddonCanvasDeleted below.
	} {
		req := newLocalRequest(http.MethodGet, path, nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Errorf("GET %s: expected 200, got %d", path, w.Code)
		}
		if w.Body.Len() == 0 {
			t.Errorf("GET %s: empty body", path)
		}
	}
}

// TestAuthTokenIsNeverPersistedToWebStorage guards the browser half of the
// bearer-token threat boundary. main.js reads the token from the URL, holds it
// in authTokenSignal, and strips it from the address bar; persisting it to Web
// Storage or a cookie would survive that strip and leave the credential
// readable by anything that later runs on the origin (an XSS, a shared kiosk
// browser profile, a synced cookie jar).
//
// The app legitimately persists theme, sidebar and toast state, so this cannot
// ban the storage APIs outright. Instead it scans every served app script for
// a line that mentions both a persistence sink and an auth-token identifier —
// the shape any regression here would take.
func TestAuthTokenIsNeverPersistedToWebStorage(t *testing.T) {
	sinks := []string{"localStorage", "sessionStorage", "indexedDB", "document.cookie"}
	tokenIdents := []string{"authTokenSignal", "webToken", "authToken", "bearer"}

	var scripts []string
	err := fs.WalkDir(embeddedStaticFiles, "static/app", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(path, ".js") {
			scripts = append(scripts, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk app scripts: %v", err)
	}
	if len(scripts) == 0 {
		t.Fatal("no app scripts found; the guard would pass vacuously")
	}

	// main.js is where the token is read, so it must be in the scanned set.
	if !slices.Contains(scripts, "static/app/main.js") {
		t.Fatalf("static/app/main.js missing from scanned scripts: %v", scripts)
	}

	for _, path := range scripts {
		body, err := embeddedStaticFiles.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		for i, line := range strings.Split(string(body), "\n") {
			lower := strings.ToLower(line)
			sink := ""
			for _, s := range sinks {
				if strings.Contains(lower, strings.ToLower(s)) {
					sink = s
					break
				}
			}
			if sink == "" {
				continue
			}
			for _, ident := range tokenIdents {
				if strings.Contains(lower, strings.ToLower(ident)) {
					t.Errorf("%s:%d writes the bearer token to %s (%q); the token must stay in memory only",
						path, i+1, sink, strings.TrimSpace(line))
				}
			}
		}
	}
}

// TestAppScriptsUseTheSharedAuthenticatedFetch is the regression gate for the
// MCP pane breaking against an authenticated server.
//
// The bearer token exists only in authTokenSignal, so a call site that
// hand-rolls fetch() silently omits Authorization and 401s the moment the
// server runs with --token or --token-file. McpPane.js shipped exactly that:
// a private copy of the fetch helper that never grew the header, which made
// the whole MCP pane unusable through the UI while every server-side test
// passed. AppShell.js and SettingsPanel.js carried the same shape.
//
// Rule: inside static/app, only api.js may call fetch() without authHeaders().
// The check reads the whole balanced call expression rather than one line,
// because the call that actually broke was `fetch(path, {` — a variable URL
// spread over several lines, which a line-oriented or URL-matching check walks
// straight past. (sw.js is a service worker outside static/app; it proxies
// requests it did not originate and is correctly out of scope.)
func TestAppScriptsUseTheSharedAuthenticatedFetch(t *testing.T) {
	var scripts []string
	err := fs.WalkDir(embeddedStaticFiles, "static/app", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(path, ".js") {
			scripts = append(scripts, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk app scripts: %v", err)
	}
	if len(scripts) == 0 {
		t.Fatal("no app scripts found; the guard would pass vacuously")
	}

	checked := 0
	for _, path := range scripts {
		// api.js is the shared helper itself: the one place allowed to call
		// fetch() directly, because it is what adds the header.
		if path == "static/app/api.js" {
			continue
		}
		body, err := embeddedStaticFiles.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		src := string(body)
		for _, call := range fetchCallExpressions(src) {
			checked++
			if !strings.Contains(call.args, "authHeaders") {
				t.Errorf("%s:%d calls fetch() without authHeaders(); it will 401 against a "+
					"server started with --token/--token-file:\n\t%s",
					path, 1+strings.Count(src[:call.offset], "\n"), strings.TrimSpace(call.args))
			}
		}
	}
	if checked == 0 {
		t.Fatal("no fetch() call sites found outside api.js; the guard has gone stale")
	}
}

type fetchCall struct {
	offset int
	args   string
}

// fetchCallExpressions returns the balanced argument text of every fetch(...)
// call in src, skipping `apiFetch(`/`jsonFetch(`-style wrappers whose name
// merely ends in "fetch".
func fetchCallExpressions(src string) []fetchCall {
	var out []fetchCall
	for i := 0; i+6 <= len(src); i++ {
		if src[i:i+6] != "fetch(" {
			continue
		}
		// Require a non-identifier character before "fetch" so apiFetch( and
		// jsonFetch( (which do carry the header, or are the helper itself)
		// are not double-counted.
		if i > 0 && isJSIdentByte(src[i-1]) {
			continue
		}
		depth, j := 0, i+5
		for ; j < len(src); j++ {
			switch src[j] {
			case '(':
				depth++
			case ')':
				depth--
			}
			if depth == 0 {
				break
			}
		}
		if j >= len(src) {
			break
		}
		out = append(out, fetchCall{offset: i, args: src[i : j+1]})
		i = j
	}
	return out
}

func isJSIdentByte(b byte) bool {
	return b == '_' || b == '$' ||
		(b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// TestAddonCanvasDeleted is the regression gate for Phase 8 / Plan 03
// (PERF-C). xterm v6 never references the canvas renderer, so the 94 KB
// vendor file was dead weight. This test ensures the file stays deleted:
//  1. /static/vendor/addon-canvas.js returns 404 via the static file server
//  2. index.html does not <script src> the file
func TestAddonCanvasDeleted(t *testing.T) {
	s := NewServer(Config{Token: "test-token"})

	// Index must not reference addon-canvas.js
	req := newLocalRequest(http.MethodGet, "/?token=test-token", nil)
	w := httptest.NewRecorder()
	s.handleIndex(w, req)
	body := w.Body.String()
	if strings.Contains(body, "/static/vendor/addon-canvas.js") {
		t.Error("index.html must NOT reference /static/vendor/addon-canvas.js (deleted in plan 08-03)")
	}

	// Static file server must 404 on the deleted path
	mux := http.NewServeMux()
	mux.Handle("/static/", http.StripPrefix("/static/", s.staticFileServer()))
	req2 := newLocalRequest(http.MethodGet, "/static/vendor/addon-canvas.js", nil)
	w2 := httptest.NewRecorder()
	mux.ServeHTTP(w2, req2)
	if w2.Code != 404 {
		t.Errorf("GET /static/vendor/addon-canvas.js: expected 404, got %d", w2.Code)
	}
}

func TestIndexXtermCSS(t *testing.T) {
	s := NewServer(Config{Token: "test-token"})
	req := newLocalRequest(http.MethodGet, "/?token=test-token", nil)
	w := httptest.NewRecorder()
	s.handleIndex(w, req)
	body := w.Body.String()
	if !strings.Contains(body, `href="/static/vendor/xterm.css"`) {
		t.Error("index.html missing xterm.css stylesheet link")
	}
}

func TestIndexAppRoot(t *testing.T) {
	s := NewServer(Config{Token: "test-token"})
	req := newLocalRequest(http.MethodGet, "/?token=test-token", nil)
	w := httptest.NewRecorder()
	s.handleIndex(w, req)
	body := w.Body.String()
	if !strings.Contains(body, `id="app-root"`) {
		t.Error("index.html missing app-root mount point")
	}
}

// Issue #2372: Claude Code sessions capture the mouse, so a plain drag goes to
// the app. On macOS xterm only forces a native selection for Option-drag when
// macOptionClickForcesSelection is on, and it defaults off, so without it there
// is no way to select text in those sessions from the web UI on a Mac.
// Copy-on-select must skip an empty selection, or a stray click would replace
// the clipboard with nothing.
func TestTerminalPanelSelectsAndCopiesPastMouseCapture(t *testing.T) {
	data, err := embeddedStaticFiles.ReadFile("static/app/TerminalPanel.js")
	if err != nil {
		t.Fatalf("read TerminalPanel.js: %v", err)
	}
	body := string(data)

	for _, want := range []string{
		"macOptionClickForcesSelection: true",
		"terminal.onSelectionChange(",
		"if (text && navigator.clipboard?.writeText)",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("TerminalPanel.js missing %q", want)
		}
	}
}

// createSessionDialogSources returns the dialog plus modelCatalog.js, where
// its model and effort tables live since #2388.
func createSessionDialogSources(t *testing.T) string {
	t.Helper()
	var body strings.Builder
	for _, name := range []string{"static/app/CreateSessionDialog.js", "static/app/modelCatalog.js"} {
		data, err := embeddedStaticFiles.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		body.Write(data)
	}
	return body.String()
}

func TestCreateSessionDialogUsesModelIDCatalog(t *testing.T) {
	body := createSessionDialogSources(t)

	for _, want := range []string{
		"MODEL_ID_CATALOG",
		"<label>MODEL ID</label>",
		`<option value="">Tool default</option>`,
		"gpt-6-astra",
		"gpt-6-sol",
		"gpt-6-luna",
		"gpt-5.6-sol",
		"gpt-5.6-terra",
		"gpt-5.6-luna",
		"gpt-5.5",
		"gpt-5.4",
		"gpt-5.4-mini",
		"gpt-5.3-codex",
		"o3-pro",
		"claude-opus-5-5",
		"claude-opus-5",
		"claude-sonnet-5",
		"claude-fable-5",
		"claude-sonnet-4-6",
		"claude-opus-4-8",
		"claude-opus-4-7",
		"claude-haiku-4-5-20251001",
		"gemini-3.1-pro-preview",
		"gemini-3-flash-preview",
		"gemini-2.5-flash-lite",
		"openai/gpt-5.5",
		"anthropic/claude-opus-5-5",
		"anthropic/claude-opus-5",
		"anthropic/claude-sonnet-5",
		"anthropic/claude-fable-5",
		"anthropic/claude-sonnet-4-6",
		"anthropic/claude-opus-4-8",
		"Custom model ID",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("CreateSessionDialog.js + modelCatalog.js missing %q", want)
		}
	}
	if strings.Contains(body, "<label>VERSION</label>") {
		t.Fatal("web session creation should use model IDs directly, not a separate version selector")
	}
}

func TestCreateSessionDialogUsesToolSpecificReasoningEffortCatalog(t *testing.T) {
	source := createSessionDialogSources(t)
	for _, want := range []string{
		"REASONING EFFORT",
		"reasoningEffort",
		"minimal",
		"xhigh",
		"max",
		"ultra",
	} {
		if !strings.Contains(source, want) {
			t.Fatalf("CreateSessionDialog.js + modelCatalog.js missing expected content %q", want)
		}
	}
}

// TestCreateSessionDialogKeepsPathSuggestionsAndDirectoryCreation guards the
// merge of #2659 (working-directory suggestions) with #2660 (opt-in creation of
// missing folders): the WORKING DIR field must use PathInput, still render the
// DirectoryCreationOption, and a path edit (typed or an accepted suggestion)
// must clear any earlier create-folder consent.
func TestCreateSessionDialogKeepsPathSuggestionsAndDirectoryCreation(t *testing.T) {
	data, err := embeddedStaticFiles.ReadFile("static/app/CreateSessionDialog.js")
	if err != nil {
		t.Fatalf("read CreateSessionDialog.js: %v", err)
	}
	body := string(data)
	for _, want := range []string{
		"import { PathInput } from './PathInput.js'",
		"import { DirectoryCreationOption } from './DirectoryCreationOption.js'",
		"<${PathInput} value=${path} onInput=${e => { setPath(e.target.value); setDirectoryCreation(null) }}/>",
		"<${DirectoryCreationOption} key=${ctx.groupPath} path=${path}",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("CreateSessionDialog.js missing %q", want)
		}
	}
}

// TestNoTailwindPlayCDN is the regression gate for Phase 1 / Plan 03 (PERF-01).
// The Tailwind Play CDN runtime (vendor/tailwind.js, 397 KB) was deleted in
// favor of a build-time compiled /static/styles.css file (~8 KB gzipped).
// This test ensures:
//  1. internal/web/static/index.html does NOT load /static/vendor/tailwind.js
//  2. internal/web/static/index.html does NOT carry an inline tailwind.config block
//  3. The static file server does NOT serve /static/vendor/tailwind.js (404 expected)
//  4. The compiled /static/styles.css IS linked from index.html
//
// If any of these fail, someone has either re-introduced the Play CDN or
// regressed the cascade swap. See .planning/research/PITFALLS.md Pitfall #2.
func TestNoTailwindPlayCDN(t *testing.T) {
	s := NewServer(Config{Token: "test-token"})
	req := newLocalRequest(http.MethodGet, "/?token=test-token", nil)
	w := httptest.NewRecorder()
	s.handleIndex(w, req)
	body := w.Body.String()
	if strings.Contains(body, `/static/vendor/tailwind.js`) {
		t.Error("index.html must NOT reference /static/vendor/tailwind.js (Play CDN was deleted in plan 03)")
	}
	if strings.Contains(body, `tailwind.config = {`) {
		t.Error("index.html must NOT contain inline tailwind.config (palette is now in styles.src.css @theme)")
	}
	if !strings.Contains(body, `href="/static/styles.css"`) {
		t.Error("index.html missing compiled /static/styles.css link")
	}

	// The static file server should now 404 on /static/vendor/tailwind.js.
	mux := http.NewServeMux()
	mux.Handle("/static/", http.StripPrefix("/static/", s.staticFileServer()))
	req2 := newLocalRequest(http.MethodGet, "/static/vendor/tailwind.js", nil)
	w2 := httptest.NewRecorder()
	mux.ServeHTTP(w2, req2)
	if w2.Code != 404 {
		t.Errorf("GET /static/vendor/tailwind.js: expected 404, got %d", w2.Code)
	}
}

// TestIndexServesGroupRoute pins that /g/{path} serves the SPA shell rather
// than 404ing, so a selected group is linkable and survives a reload.
func TestIndexServesGroupRoute(t *testing.T) {
	srv := NewServer(Config{ListenAddr: "127.0.0.1:0"})

	for _, path := range []string{"/g/work", "/g/work%2Finnotrade"} {
		req := newLocalRequest(http.MethodGet, path, nil)
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want %d", path, rr.Code, http.StatusOK)
		}
		if !strings.Contains(rr.Body.String(), "<!doctype html") &&
			!strings.Contains(rr.Body.String(), "<!DOCTYPE html") {
			t.Errorf("GET %s did not serve the SPA shell", path)
		}
	}
}

// TestIndexReportsPhoneView pins that [web] phone_view reaches the page itself,
// so a phone knows the layout at first paint without asking /api/settings.
func TestIndexReportsPhoneView(t *testing.T) {
	for _, on := range []bool{false, true} {
		srv := NewServer(Config{ListenAddr: "127.0.0.1:0", PhoneView: on})
		req := newLocalRequest(http.MethodGet, "/", nil)
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, req)

		want := fmt.Sprintf(`<meta name="agentdeck-phone-view" content="%t" />`, on)
		if !strings.Contains(rr.Body.String(), want) {
			t.Errorf("PhoneView %v: index does not contain %s", on, want)
		}
	}
}

func TestTerminalNerdFontServedAndWired(t *testing.T) {
	s := NewServer(Config{})
	mux := http.NewServeMux()
	mux.Handle("/static/", http.StripPrefix("/static/", s.staticFileServer()))

	req := newLocalRequest(http.MethodGet, "/static/fonts/MesloLGS-NF-Regular.woff2", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /static/fonts/MesloLGS-NF-Regular.woff2: expected 200, got %d", w.Code)
	}
	if w.Body.Len() < 4 || string(w.Body.Bytes()[:4]) != "wOF2" {
		t.Fatalf("expected WOFF2 magic header wOF2, got %q", w.Body.Bytes()[:min(4, w.Body.Len())])
	}

	tokens, err := embeddedStaticFiles.ReadFile("static/app/design-tokens.css")
	if err != nil {
		t.Fatalf("read design-tokens.css: %v", err)
	}
	for _, want := range []string{
		`font-family: 'MesloLGS NF'`,
		`/static/fonts/MesloLGS-NF-Regular.woff2`,
	} {
		if !strings.Contains(string(tokens), want) {
			t.Errorf("design-tokens.css missing %q", want)
		}
	}

	tp, err := embeddedStaticFiles.ReadFile("static/app/TerminalPanel.js")
	if err != nil {
		t.Fatalf("read TerminalPanel.js: %v", err)
	}
	for _, want := range []string{
		`'MesloLGS NF', 'JetBrains Mono', 'IBM Plex Mono', Menlo, Consolas, monospace`,
		`document.fonts.load('13px "MesloLGS NF"', '\ue0b0')`,
		`document.fonts.load('bold 13px "MesloLGS NF"', '\ue0b0')`,
		`Promise.allSettled`,
		`clearTextureAtlas`,
		`terminal.refresh`,
		`wakeTerminalConnection`,
		`clearTerminalPongTimer`,
		`window.addEventListener('online', wakeTerminalWS, { signal: controller.signal })`,
		`window.addEventListener('pageshow', onTerminalPageShow, { signal: controller.signal })`,
		`document.addEventListener('visibilitychange', onTerminalVisibilityChange, { signal: controller.signal })`,
	} {
		if !strings.Contains(string(tp), want) {
			t.Errorf("TerminalPanel.js missing %q", want)
		}
	}
}

func TestServiceWorker_BypassesStreamingRoutesAndExecutesCleanly(t *testing.T) {
	swBytes, err := embeddedStaticFiles.ReadFile("static/sw.js")
	if err != nil {
		t.Fatalf("read sw.js: %v", err)
	}
	sw := string(swBytes)
	if strings.Contains(sw, `"/static/index.html"`) {
		t.Errorf("sw.js APP_SHELL_URLS must not pre-cache redirecting /static/index.html")
	}
	if !strings.Contains(sw, `"/static/app/boot.js"`) {
		t.Errorf("sw.js APP_SHELL_URLS must pre-cache /static/app/boot.js for offline reloads")
	}
	if strings.Contains(sw, `if (pathname.startsWith("/events/"))`) {
		t.Errorf("sw.js handleRuntimeRequest still has unreachable /events/ branch")
	}

	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	script := `
const fs = require('node:fs');
const vm = require('node:vm');
const assert = require('node:assert/strict');
const swSource = fs.readFileSync(process.argv[1], 'utf8').replace('{{SW_BUILD_ID}}', 'test-v2-abcdef0123456789');

const listeners = {};
const stored = new Map();
let skipWaitingCalls = 0;
let addAllCalls = [];
let resolveAddAll;
const addAllPending = new Promise((r) => { resolveAddAll = r; });
function cacheKey(req, opts) {
  const raw = typeof req === 'string' ? req : req.url;
  const u = new URL(raw, 'https://hub.example');
  return opts && opts.ignoreSearch ? u.origin + u.pathname : u.href;
}
const fakeCache = {
  addAll: async (urls) => {
    addAllCalls.push(...urls);
    await addAllPending;
    for (const u of urls) stored.set(cacheKey(u), new FakeResponse('cached:' + u, { status: 200 }));
  },
  match: async (req, opts) => {
    const key = cacheKey(req, opts);
    if (stored.has(key)) return stored.get(key);
    if (opts && opts.ignoreSearch) {
      for (const [k, v] of stored.entries()) {
        if (cacheKey(k, { ignoreSearch: true }) === key) return v;
      }
    }
    return undefined;
  },
  put: async (req, res) => { stored.set(cacheKey(req), res); },
};
const caches = {
  open: async () => fakeCache,
  keys: async () => ['agentdeck-shell-old', 'agentdeck-shell-test-v2-abcdef0123456789'],
  delete: async () => true,
};
class FakeResponse {
  constructor(body, init = {}) {
    this.body = body;
    this.status = init.status ?? 200;
    this.ok = this.status >= 200 && this.status < 300;
    this.redirected = !!init.redirected;
    this.headers = init.headers || {};
  }
  clone() { return new FakeResponse(this.body, { status: this.status, redirected: this.redirected, headers: this.headers }); }
}
let nextFetch = async () => new FakeResponse('ok', { status: 200 });
const self = {
  location: { origin: 'https://hub.example' },
  addEventListener: (type, fn) => { listeners[type] = fn; },
  skipWaiting: async () => { skipWaitingCalls += 1; },
  clients: { claim: async () => {} },
};
vm.runInNewContext(swSource, {
  self,
  clients: self.clients,
  caches,
  URL,
  JSON,
  Response: FakeResponse,
  fetch: (...args) => nextFetch(...args),
  console,
});

(async () => {
  // 1. skipWaiting must wait for cache.addAll to finish
  const installWaits = [];
  listeners.install({ waitUntil: (p) => installWaits.push(p) });
  await Promise.resolve();
  await Promise.resolve();
  assert.equal(skipWaitingCalls, 0, 'skipWaiting must not run before cache.addAll resolves');
  resolveAddAll();
  await Promise.all(installWaits);
  assert.equal(skipWaitingCalls, 1, 'install must call skipWaiting after addAll');
  assert.ok(!addAllCalls.includes('/static/index.html'), 'must not pre-cache /static/index.html');
  assert.ok(addAllCalls.includes('/static/app/boot.js'), 'must pre-cache /static/app/boot.js');

  // 2. /events/* and /ws/* MUST bypass respondWith
  for (const path of ['/events/menu', '/events/command-center', '/ws/session/abc', '/ws/remotes/pc1/sessions/abc']) {
    let responded = false;
    listeners.fetch({
      request: { method: 'GET', url: 'https://hub.example' + path, mode: 'cors' },
      respondWith: () => { responded = true; },
    });
    assert.equal(responded, false, 'sw.js must not intercept ' + path);
  }

  // 3. Offline /static/app/boot.js?v=abcdef0123456789 hits precached /static/app/boot.js
  nextFetch = async () => { throw new Error('offline'); };
  let bootPromise = null;
  listeners.fetch({
    request: { method: 'GET', url: 'https://hub.example/static/app/boot.js?v=abcdef0123456789', mode: 'cors' },
    respondWith: (p) => { bootPromise = p; },
  });
  const bootRes = await bootPromise;
  assert.equal(bootRes.body, 'cached:/static/app/boot.js', 'offline versioned boot.js must match precached boot.js');

  // 4. /api/* offline still returns structured 503 JSON SERVER_UNAVAILABLE
  let apiPromise = null;
  listeners.fetch({
    request: { method: 'GET', url: 'https://hub.example/api/menu', mode: 'cors' },
    respondWith: (p) => { apiPromise = p; },
  });
  assert.ok(apiPromise, '/api/menu must be intercepted for offline JSON fallback');
  const apiRes = await apiPromise;
  assert.equal(apiRes.status, 503);
  assert.equal(JSON.parse(apiRes.body).error.code, 'SERVER_UNAVAILABLE');

  // 5. handleShellAsset skips 206 and redirected responses, caches 200
  nextFetch = async () => new FakeResponse('partial', { status: 206 });
  let p206 = null;
  listeners.fetch({
    request: { method: 'GET', url: 'https://hub.example/static/fonts/partial.woff2', mode: 'cors' },
    respondWith: (p) => { p206 = p; },
  });
  await p206;
  assert.equal(stored.has('https://hub.example/static/fonts/partial.woff2'), false, 'must not cache 206');

  nextFetch = async () => new FakeResponse('redir', { status: 200, redirected: true });
  let pRedir = null;
  listeners.fetch({
    request: { method: 'GET', url: 'https://hub.example/static/redir.js', mode: 'cors' },
    respondWith: (p) => { pRedir = p; },
  });
  await pRedir;
  assert.equal(stored.has('https://hub.example/static/redir.js'), false, 'must not cache redirected response');

  nextFetch = async () => new FakeResponse('fontbytes', { status: 200 });
  let p200 = null;
  listeners.fetch({
    request: { method: 'GET', url: 'https://hub.example/static/fonts/MesloLGS-NF-Regular.woff2', mode: 'cors' },
    respondWith: (p) => { p200 = p; },
  });
  await p200;
  assert.equal(stored.has('https://hub.example/static/fonts/MesloLGS-NF-Regular.woff2'), true, 'must cache 200 font');
})().catch((err) => { console.error(err); process.exit(1); });
`
	cmd := exec.Command(nodePath, "-e", script, "static/sw.js")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sw.js behavior test failed: %v\n%s", err, string(out))
	}
}

func TestIndexUsesVersionedBootModuleInDevMode(t *testing.T) {
	srv := NewServer(Config{ListenAddr: "127.0.0.1:0"})
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, newLocalRequest(http.MethodGet, "/", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /: status %d", rr.Code)
	}
	treeHash, err := srv.staticTreeHash()
	if err != nil {
		t.Fatalf("staticTreeHash: %v", err)
	}
	wantTag := staticTreeTag(treeHash)
	swCacheName := serviceWorkerCacheVersion(buildVersion(), treeHash)
	if !strings.Contains(swCacheName, wantTag) {
		t.Fatalf("serviceWorkerCacheVersion %q must include staticTreeTag %q", swCacheName, wantTag)
	}
	wantSrc := fmt.Sprintf(`src="/static/app/boot.js?v=%s"`, wantTag)
	if !strings.Contains(rr.Body.String(), wantSrc) {
		t.Errorf("handleIndex body missing %s (needed to break stale v1 SW caches)", wantSrc)
	}

	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	script := `
import assert from 'node:assert/strict';
import fs from 'node:fs';

const loadESM = (p) => import('data:text/javascript;base64,' + Buffer.from(fs.readFileSync(p, 'utf8')).toString('base64'));
const bootMod = await loadESM(process.argv[1]);
const sseMod = await loadESM(process.argv[2]);

function makeEnv({ keys = [], controller = {}, storedTag = null, onLine = true, emitChange = false } = {}) {
  const deleted = [];
  const storage = new Map();
  if (storedTag !== null) storage.set('agentdeck.swBuildReload', storedTag);
  let reloads = 0;
  let updates = 0;
  const listeners = new Set();
  const sw = {
    controller,
    addEventListener: (t, fn) => { if (t === 'controllerchange') listeners.add(fn); },
    removeEventListener: (t, fn) => { if (t === 'controllerchange') listeners.delete(fn); },
    register: async () => ({
      update: async () => {
        updates += 1;
        if (emitChange) {
          for (const fn of [...listeners]) { listeners.delete(fn); fn(); }
        }
      },
    }),
  };
  return {
    env: {
      buildTag: 'abcdef0123456789',
      nav: { onLine, serviceWorker: sw },
      cacheStorage: { keys: async () => keys, delete: async (k) => { deleted.push(k); return true; } },
      storage: { getItem: (k) => storage.get(k) ?? null, setItem: (k, v) => storage.set(k, v) },
      loc: { reload: () => { reloads += 1; } },
      timeoutMs: 30,
    },
    stats: () => ({ deleted, reloads, updates, saved: storage.get('agentdeck.swBuildReload') ?? null }),
  };
}

// 1. Stale cache on first visit -> evicts stale cache, stores tag, reloads exactly once
{
  const { env, stats } = makeEnv({ keys: ['agentdeck-shell-old-1111111111111111'] });
  assert.equal(await bootMod.upgradeStaleServiceWorker(env), true);
  const s = stats();
  assert.deepEqual(s.deleted, ['agentdeck-shell-old-1111111111111111']);
  assert.equal(s.reloads, 1);
  assert.equal(s.saved, 'abcdef0123456789');
}
// 2. Stored tag already matches -> NO reload (prevents infinite reload loop)
{
  const { env, stats } = makeEnv({ keys: ['agentdeck-shell-old-1111111111111111'], storedTag: 'abcdef0123456789' });
  assert.equal(await bootMod.upgradeStaleServiceWorker(env), false);
  assert.equal(stats().reloads, 0);
  assert.deepEqual(stats().deleted, []);
}
// 3. Only current cache present -> NO reload, keeps cache
{
  const { env, stats } = makeEnv({ keys: ['agentdeck-shell-1.16.46-abcdef0123456789'] });
  assert.equal(await bootMod.upgradeStaleServiceWorker(env), false);
  assert.equal(stats().reloads, 0);
  assert.deepEqual(stats().deleted, []);
}
// 4. No controller -> NO reload
{
  const { env, stats } = makeEnv({ keys: ['agentdeck-shell-old-1111111111111111'], controller: null });
  assert.equal(await bootMod.upgradeStaleServiceWorker(env), false);
  assert.equal(stats().reloads, 0);
}
// 5. Fast controllerchange -> reloads once and stores tag
{
  const { env, stats } = makeEnv({ keys: ['agentdeck-shell-old-1111111111111111'], emitChange: true });
  assert.equal(await bootMod.upgradeStaleServiceWorker(env), true);
  assert.equal(stats().reloads, 1);
  assert.equal(stats().saved, 'abcdef0123456789');
}
// 6. Offline -> NO cache deletion, NO reload
{
  const { env, stats } = makeEnv({ keys: ['agentdeck-shell-old-1111111111111111'], onLine: false });
  assert.equal(await bootMod.upgradeStaleServiceWorker(env), false);
  assert.equal(stats().reloads, 0);
  assert.deepEqual(stats().deleted, []);
}

// SSE wake decisions (sseWake.js)
assert.equal(sseMod.shouldRecycleSSESource({ readyState: 0 }, { kind: 'menu', connectionState: 'connected' }), true);
assert.equal(sseMod.shouldRecycleSSESource({ readyState: 1 }, { kind: 'menu', connectionState: 'disconnected' }), true);
assert.equal(sseMod.shouldRecycleSSESource({ readyState: 1 }, { kind: 'menu', connectionState: 'connected', force: false }), false);
assert.equal(sseMod.shouldRecycleSSESource({ readyState: 1 }, { kind: 'menu', connectionState: 'connected', force: true }), true);
assert.equal(sseMod.shouldRecycleSSESource({ readyState: 2 }, { kind: 'menu', connectionState: 'disconnected', force: true }), false);
assert.equal(sseMod.isHiddenHideStale(15000, true), true);
assert.equal(sseMod.isHiddenHideStale(15000, false), false);
assert.equal(sseMod.isHiddenHideStale(120000, false), true);
`
	cmd := exec.Command(nodePath, "--input-type=module", "-e", script, "static/app/boot.js", "static/app/sseWake.js")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("boot.js / sseWake.js behavioral test failed: %v\n%s", err, string(out))
	}
}

func TestMainJS_RecoversStalledMobileSSE(t *testing.T) {
	mainBytes, err := embeddedStaticFiles.ReadFile("static/app/main.js")
	if err != nil {
		t.Fatalf("read static/app/main.js: %v", err)
	}
	src := string(mainBytes)
	for _, want := range []string{
		`source.addEventListener('open'`,
		`window.addEventListener('pageshow'`,
		`shouldRecycleSSESource`,
		`isHiddenHideStale`,
	} {
		if !strings.Contains(src, want) {
			t.Errorf("main.js missing mobile SSE recovery piece %q", want)
		}
	}
}

func TestTerminalWakeConnectionBehavior(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	script := `
import assert from 'node:assert/strict';
import fs from 'node:fs';

// Load terminalReconnect.js without needing @preact/signals installed by evaluating
// its exported wake functions directly via a tiny import-stripped module copy.
const raw = fs.readFileSync(process.argv[1], 'utf8')
  .replace(/import\s+\{[^}]*\}\s+from\s+'@preact\/signals'\s*\n?/, 'const signal = (v) => ({ value: v });\n');
const mod = await import('data:text/javascript;base64,' + Buffer.from(raw).toString('base64'));

// 1. Null ws with pending backoff -> cancels timer, resets attempt, calls connectWS(true)
{
  let connected = 0;
  let timerFired = false;
  const ctx = {
    ws: null,
    wsReconnectEnabled: true,
    reconnectAttempt: 5,
    reconnectTimer: setTimeout(() => { timerFired = true; }, 200),
    pongTimer: null,
  };
  const action = mod.wakeTerminalConnection(ctx, (reconnecting) => {
    assert.equal(reconnecting, true);
    connected += 1;
  });
  assert.equal(action, 'reconnecting');
  assert.equal(ctx.reconnectTimer, null);
  assert.equal(ctx.reconnectAttempt, 0);
  assert.equal(connected, 1);
  await new Promise((r) => setTimeout(r, 250));
  assert.equal(timerFired, false, 'stale backoff timer must be cleared');
}

// 2. Open healthy ws -> sends ping, stays open when pong clears timer
{
  const sent = [];
  let closed = 0;
  const ws = { readyState: 1, send: (m) => sent.push(m), close: () => { closed += 1; } };
  const ctx = { ws, wsReconnectEnabled: true, reconnectTimer: null, pongTimer: null };
  assert.equal(mod.wakeTerminalConnection(ctx, () => {}, { timeoutMs: 40 }), 'pinged');
  assert.deepEqual(sent, [JSON.stringify({ type: 'ping' })]);
  mod.clearTerminalPongTimer(ctx);
  await new Promise((r) => setTimeout(r, 70));
  assert.equal(closed, 0, 'healthy ws that answered pong must stay open');
}

// 3. Half-open dead ws (OPEN but no pong) -> closes after pong deadline so reconnect runs
{
  let closed = 0;
  const ws = { readyState: 1, send: () => {}, close: () => { closed += 1; } };
  const ctx = { ws, wsReconnectEnabled: true, reconnectTimer: null, pongTimer: null };
  assert.equal(mod.wakeTerminalConnection(ctx, () => {}, { timeoutMs: 30 }), 'pinged');
  await new Promise((r) => setTimeout(r, 60));
  assert.equal(closed, 1, 'half-open dead ws must close when pong deadline expires');
}

// 4. Disabled reconnect (fatal banner) -> ignored
{
  let connected = 0;
  const ctx = { ws: null, wsReconnectEnabled: false, reconnectTimer: null, pongTimer: null };
  assert.equal(mod.wakeTerminalConnection(ctx, () => { connected += 1; }), 'ignored');
  assert.equal(connected, 0);
}
`
	cmd := exec.Command(nodePath, "--input-type=module", "-e", script, "static/app/terminalReconnect.js")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("terminalReconnect wake test failed: %v\n%s", err, string(out))
	}
}
