package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLoadValidAndDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ConfigFileName)
	if err := os.WriteFile(path, []byte(`{"api_key":"sk-or-test"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}
	if cfg.APIKey != "sk-or-test" {
		t.Fatalf("unexpected api_key: %q", cfg.APIKey)
	}
	if cfg.BaseURL != DefaultBaseURL {
		t.Fatalf("expected default base_url %q, got %q", DefaultBaseURL, cfg.BaseURL)
	}
}

func TestLoadRejectsUnknownFieldsAndBadURLs(t *testing.T) {
	cases := []struct {
		name    string
		content string
		wantErr string
	}{
		{
			name:    "unknown field",
			content: `{"api_key":"sk-or-test","model":"openai/gpt-5"}`,
			wantErr: "unknown field",
		},
		{
			name:    "empty api key",
			content: `{"api_key":"   ","base_url":"https://openrouter.ai/api/v1"}`,
			wantErr: "api_key must be non-empty",
		},
		{
			name:    "http scheme rejected",
			content: `{"api_key":"sk-or-test","base_url":"http://openrouter.ai/api/v1"}`,
			wantErr: "https scheme",
		},
		{
			name:    "non-openrouter host rejected",
			content: `{"api_key":"sk-or-test","base_url":"https://api.openai.com/v1"}`,
			wantErr: "only OpenRouter",
		},
		{
			name:    "bad path rejected",
			content: `{"api_key":"sk-or-test","base_url":"https://openrouter.ai/v2"}`,
			wantErr: "path must be /api/v1",
		},
		{
			name:    "userinfo rejected",
			content: `{"api_key":"sk-or-test","base_url":"https://user:pass@openrouter.ai/api/v1"}`,
			wantErr: "userinfo",
		},
		{
			name:    "trailing bare question mark rejected",
			content: `{"api_key":"sk-or-test","base_url":"https://openrouter.ai/api/v1?"}`,
			wantErr: "query parameters",
		},
		{
			name:    "trailing json rejected",
			content: `{"api_key":"sk-or-test"} {"extra":true}`,
			wantErr: "unexpected trailing content",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, ConfigFileName), []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(dir)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %q", tc.wantErr, err.Error())
			}
		})
	}
}

func TestLoadNormalizesTrailingSlashAndIgnoresEnv(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "sk-from-env-should-be-ignored")
	dir := t.TempDir()
	_, err := Load(dir)
	if err == nil || !strings.Contains(err.Error(), "missing config file") {
		t.Fatalf("expected missing config error even with env set, got: %v", err)
	}

	if err := os.WriteFile(
		filepath.Join(dir, ConfigFileName),
		[]byte(`{"api_key":"sk-from-disk","base_url":"https://OPENROUTER.AI/api/v1/"}`),
		0o600,
	); err != nil {
		t.Fatalf("write config failed: %v", err)
	}
	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.APIKey != "sk-from-disk" {
		t.Fatalf("expected disk key, got %q", cfg.APIKey)
	}
	if cfg.BaseURL != DefaultBaseURL {
		t.Fatalf("expected normalized base_url %q, got %q", DefaultBaseURL, cfg.BaseURL)
	}
}

func TestLoadAcceptsUTF8BOM(t *testing.T) {
	dir := t.TempDir()
	bomPayload := append([]byte("\xef\xbb\xbf"), []byte(`{"api_key":"sk-bom-ok"}`)...)
	if err := os.WriteFile(filepath.Join(dir, ConfigFileName), bomPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("Load rejected UTF-8 BOM config: %v", err)
	}
	if cfg.APIKey != "sk-bom-ok" {
		t.Fatalf("unexpected api_key: %q", cfg.APIKey)
	}
}

func TestIsInsideHarnessDir(t *testing.T) {
	root := t.TempDir()
	harness := filepath.Join(root, ".ace_harness")
	other := filepath.Join(root, ".ace_harness_other")
	sessDir := filepath.Join(harness, "sessions", "s1")
	if err := os.MkdirAll(sessDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}

	if !IsInsideHarnessDir(harness, harness) {
		t.Fatal("harness dir itself should be inside")
	}
	if !IsInsideHarnessDir(harness, filepath.Join(harness, "config.json")) {
		t.Fatal("config.json should be inside")
	}
	if !IsInsideHarnessDir(harness, filepath.Join(harness, "sessions", "abc", "..", "config.json")) {
		t.Fatal("traversal resolving inside should be inside")
	}
	if IsInsideHarnessDir(harness, filepath.Join(other, "file.txt")) {
		t.Fatal("sibling prefix dir must not match")
	}
	if IsInsideHarnessDir(harness, filepath.Join(harness, "..", "outside.txt")) {
		t.Fatal("parent escape must not match")
	}

	// Hardlinks from outside directory to BOTH config.json and session files must be blocked.
	cfgPath := filepath.Join(harness, ConfigFileName)
	if err := os.WriteFile(cfgPath, []byte(`{"api_key":"sk-secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	eventsPath := filepath.Join(sessDir, "events.jsonl")
	if err := os.WriteFile(eventsPath, []byte(`{"seq":1}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hardlinkCfg := filepath.Join(other, "linked-config.png")
	if err := os.Link(cfgPath, hardlinkCfg); err == nil {
		if !IsInsideHarnessDir(harness, hardlinkCfg) {
			t.Fatal("hardlink to protected config.json must be detected as inside harness")
		}
	}
	hardlinkEvents := filepath.Join(other, "linked-events.png")
	if err := os.Link(eventsPath, hardlinkEvents); err == nil {
		if !IsInsideHarnessDir(harness, hardlinkEvents) {
			t.Fatal("hardlink to protected session events.jsonl must be detected as inside harness")
		}
		f, err := os.Open(hardlinkEvents)
		if err != nil {
			t.Fatal(err)
		}
		info, err := f.Stat()
		_ = f.Close()
		if err != nil {
			t.Fatal(err)
		}
		if !ReferencesHarnessFile(harness, info) {
			t.Fatal("ReferencesHarnessFile must detect open FD pointing into session store")
		}
	}

	// Symlinks to subdirectories and files inside harness (when OS permits symlink creation).
	symDir := filepath.Join(other, "sym-sessions")
	if err := os.Symlink(filepath.Join(harness, "sessions"), symDir); err == nil {
		if !IsInsideHarnessDir(harness, filepath.Join(symDir, "nonexistent.png")) {
			t.Fatal("nonexistent child under symlinked harness subdir must be detected")
		}
	}
	symFile := filepath.Join(other, "sym-events.png")
	if err := os.Symlink(eventsPath, symFile); err == nil {
		if !IsInsideHarnessDir(harness, symFile) {
			t.Fatal("symlink to session events.jsonl must be detected")
		}
	}

	// Windows extended-length \\?\ and trailing-dot/space aliases, even when harnessDir does not exist yet.
	if runtime.GOOS == "windows" {
		uncreated := filepath.Join(root, ".ace_uncreated")
		if !IsInsideHarnessDir(uncreated, `\\?\`+filepath.Join(uncreated, "config.json")) {
			t.Fatal("Windows \\\\?\\ prefix must be detected even before harnessDir exists")
		}
		if !IsInsideHarnessDir(uncreated, filepath.Join(uncreated+".", "config.json")) {
			t.Fatal("Windows trailing-dot directory alias must be detected even before harnessDir exists")
		}
	}
}

func TestFastPathSkipsIdentityWalkForDirectoriesAndSingleLinkOpenFiles(t *testing.T) {
	root := t.TempDir()
	harness := filepath.Join(root, ".ace_harness")
	outside := filepath.Join(root, "outside")
	if err := os.MkdirAll(harness, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(harness, ConfigFileName)
	if err := os.WriteFile(secret, []byte(`{"api_key":"sk-secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(outside, "plain.png")
	if err := os.WriteFile(plain, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}

	walks := 0
	prevHook := onIdentityWalk
	onIdentityWalk = func() { walks++ }
	t.Cleanup(func() { onIdentityWalk = prevHook })

	// Normal outside directory must skip the harness identity walk.
	if IsInsideHarnessDir(harness, outside) {
		t.Fatal("outside directory reported inside harness")
	}
	if walks != 0 {
		t.Fatalf("expected 0 identity walks for outside directory, got %d", walks)
	}

	// Single-link outside open file must skip the walk on Windows and Linux.
	f, err := os.Open(plain)
	if err != nil {
		t.Fatal(err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	inside := ReferencesHarnessOpenFile(harness, f, info)
	_ = f.Close()
	if inside {
		t.Fatal("plain outside open file reported inside harness")
	}
	if (runtime.GOOS == "windows" || runtime.GOOS == "linux") && walks != 0 {
		t.Fatalf("expected 0 identity walks for single-link open file on %s, got %d", runtime.GOOS, walks)
	}

	// Open file actually inside harness must still be blocked immediately.
	sf, err := os.Open(secret)
	if err != nil {
		t.Fatal(err)
	}
	sInfo, err := sf.Stat()
	if err != nil {
		_ = sf.Close()
		t.Fatal(err)
	}
	inside = ReferencesHarnessOpenFile(harness, sf, sInfo)
	_ = sf.Close()
	if !inside {
		t.Fatal("open harness file must be detected by ReferencesHarnessOpenFile")
	}

	// Hardlink to a harness file must fall back to the walk and be blocked.
	linked := filepath.Join(outside, "linked.png")
	if err := os.Link(secret, linked); err == nil {
		lf, err := os.Open(linked)
		if err != nil {
			t.Fatal(err)
		}
		lInfo, err := lf.Stat()
		if err != nil {
			_ = lf.Close()
			t.Fatal(err)
		}
		inside = ReferencesHarnessOpenFile(harness, lf, lInfo)
		_ = lf.Close()
		if !inside {
			t.Fatal("hardlinked open harness file must be detected by ReferencesHarnessOpenFile")
		}
	}
}
