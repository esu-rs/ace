package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	HarnessDirName = ".ace_harness"
	ConfigFileName = "config.json"
	DefaultBaseURL = "https://openrouter.ai/api/v1"
	openRouterHost = "openrouter.ai"
)

// Config holds the minimal persistent ace configuration stored in
// ~/.ace_harness/config.json. Model slugs and reasoning efforts are never
// stored persistently and must be supplied at startup via CLI flags.
type Config struct {
	APIKey  string `json:"api_key"`
	BaseURL string `json:"base_url"`
}

// HarnessDir returns the canonical ~/.ace_harness directory path.
func HarnessDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home directory: %w", err)
	}
	return filepath.Join(home, HarnessDirName), nil
}

// EnsureHarnessDir creates dir (and parents) with owner-only permissions.
func EnsureHarnessDir(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return errors.New("harness directory path must not be empty")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create harness directory %q: %w", dir, err)
	}
	if err := restrictPrivatePath(dir, true); err != nil {
		return fmt.Errorf("restrict harness directory %q: %w", dir, err)
	}
	return nil
}

// Load reads and strictly validates <harnessDir>/config.json.
// API keys are never read from environment variables.
func Load(harnessDir string) (Config, error) {
	if strings.TrimSpace(harnessDir) == "" {
		return Config{}, errors.New("harness directory path must not be empty")
	}
	cfgPath := filepath.Join(harnessDir, ConfigFileName)
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Config{}, fmt.Errorf(
				"missing config file %q; create it, readable only by you (on Linux or macOS, chmod 600), containing:\n{\n\t\"api_key\": \"<openrouter-api-key>\",\n\t\"base_url\": %q\n}",
				cfgPath,
				DefaultBaseURL,
			)
		}
		return Config{}, fmt.Errorf("read config %q: %w", cfgPath, err)
	}

	// Tolerate an optional UTF-8 BOM produced by Windows editors or PowerShell 5.1.
	raw = bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))

	var cfg Config
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("parse config %q: %w", cfgPath, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("parse config %q: unexpected trailing content", cfgPath)
	}

	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	if cfg.APIKey == "" {
		return Config{}, fmt.Errorf("invalid config %q: api_key must be non-empty", cfgPath)
	}

	if strings.TrimSpace(cfg.BaseURL) == "" {
		cfg.BaseURL = DefaultBaseURL
	} else {
		norm, err := ValidateOpenRouterBaseURL(cfg.BaseURL)
		if err != nil {
			return Config{}, fmt.Errorf("invalid config %q: %w", cfgPath, err)
		}
		cfg.BaseURL = norm
	}

	return cfg, nil
}

// Save writes cfg to <harnessDir>/config.json with owner-only permissions.
func Save(harnessDir string, cfg Config) error {
	if err := EnsureHarnessDir(harnessDir); err != nil {
		return err
	}
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	if cfg.APIKey == "" {
		return errors.New("api_key must be non-empty")
	}
	if strings.TrimSpace(cfg.BaseURL) == "" {
		cfg.BaseURL = DefaultBaseURL
	} else {
		norm, err := ValidateOpenRouterBaseURL(cfg.BaseURL)
		if err != nil {
			return err
		}
		cfg.BaseURL = norm
	}

	data, err := json.MarshalIndent(cfg, "", "\t")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	data = append(data, '\n')

	cfgPath := filepath.Join(harnessDir, ConfigFileName)
	tmpFile, err := os.CreateTemp(harnessDir, ConfigFileName+".*.tmp")
	if err != nil {
		return fmt.Errorf("create temp config: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}
	if err := restrictPrivatePath(tmpPath, false); err != nil {
		cleanupTmp()
		return fmt.Errorf("restrict temp config: %w", err)
	}
	if _, err := tmpFile.Write(data); err != nil {
		cleanupTmp()
		return fmt.Errorf("write temp config: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		cleanupTmp()
		return fmt.Errorf("sync temp config: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close temp config: %w", err)
	}
	if err := os.Rename(tmpPath, cfgPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("commit config %q: %w", cfgPath, err)
	}
	return nil
}

// ValidateOpenRouterBaseURL verifies that raw targets OpenRouter over HTTPS
// and returns a normalized URL without a trailing slash.
func ValidateOpenRouterBaseURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("base_url must be non-empty")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("parse base_url: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", fmt.Errorf("base_url must use https scheme, got %q", u.Scheme)
	}
	if u.User != nil {
		return "", errors.New("base_url must not contain userinfo")
	}
	if !strings.EqualFold(u.Host, openRouterHost) {
		return "", fmt.Errorf("only OpenRouter (%s) is supported as base_url, got %q", openRouterHost, u.Host)
	}
	if u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("base_url must not contain query parameters or fragments")
	}
	cleanPath := strings.TrimRight(u.Path, "/")
	if cleanPath != "/api/v1" {
		return "", fmt.Errorf("base_url path must be /api/v1, got %q", u.Path)
	}
	return "https://" + openRouterHost + cleanPath, nil
}

// normalizeWindowsPath canonicalizes Windows extended-length/device prefixes
// (\\?\C:\..., \\.\C:\..., \\?\UNC\server\share\...) and strips Win32 trailing
// dots and spaces from path segments so lexical comparisons cannot be bypassed.
func normalizeWindowsPath(p string) string {
	if runtime.GOOS != "windows" || p == "" {
		return p
	}
	norm := strings.ReplaceAll(p, "/", `\`)
	hadExtended := false
	switch {
	case strings.HasPrefix(strings.ToUpper(norm), `\\?\UNC\`):
		norm = `\\` + norm[len(`\\?\UNC\`):]
		hadExtended = true
	case strings.HasPrefix(norm, `\\?\`) || strings.HasPrefix(norm, `\\.\`):
		rest := norm[4:]
		if len(rest) >= 2 && rest[1] == ':' {
			norm = rest
			hadExtended = true
		}
	}
	norm = filepath.Clean(norm)
	if hadExtended {
		return norm
	}
	vol := filepath.VolumeName(norm)
	rem := norm[len(vol):]
	leadingSep := strings.HasPrefix(rem, `\`)
	parts := strings.Split(strings.TrimPrefix(rem, `\`), `\`)
	changed := false
	for i, part := range parts {
		if part == "" || part == "." || part == ".." {
			continue
		}
		trimmed := strings.TrimRight(part, ". ")
		if trimmed != "" && trimmed != part {
			parts[i] = trimmed
			changed = true
		}
	}
	if !changed {
		return norm
	}
	rebuilt := strings.Join(parts, `\`)
	if leadingSep {
		return filepath.Clean(vol + `\` + rebuilt)
	}
	return filepath.Clean(vol + rebuilt)
}

// resolveRealPath evaluates symlinks on the deepest existing ancestor of p
// and rejoins any non-existent trailing path components. This handles Windows
// 8.3 short paths, extended-length prefixes, and symlinks cleanly even for
// paths that do not exist yet.
func resolveRealPath(p string) string {
	p = normalizeWindowsPath(p)
	abs, err := filepath.Abs(p)
	if err != nil {
		return normalizeWindowsPath(filepath.Clean(p))
	}
	abs = normalizeWindowsPath(abs)
	if eval, err := filepath.EvalSymlinks(abs); err == nil {
		return normalizeWindowsPath(filepath.Clean(eval))
	}
	var tail []string
	cur := abs
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return normalizeWindowsPath(filepath.Clean(abs))
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if eval, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, normalizeWindowsPath(eval))
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return normalizeWindowsPath(filepath.Clean(filepath.Join(parts...)))
		}
	}
}

// IsInsideHarnessDir reports whether targetPath resolves inside (or equal to)
// harnessDir, or aliases a file or directory inside it. Detected aliases:
// symlinks; on Windows, junctions and mounted folders (via the handle's final
// path), \\?\ prefixes, and trailing-dot/space names; case differences on
// Windows and macOS; a bind mount of harnessDir itself; and hard links to any
// file under harnessDir. A regular file with a single link whose resolved path
// is outside harnessDir is accepted without walking the harness tree.
func IsInsideHarnessDir(harnessDir, targetPath string) bool {
	if strings.TrimSpace(harnessDir) == "" || strings.TrimSpace(targetPath) == "" {
		return false
	}

	hInfo, hErr := os.Stat(harnessDir)
	if hErr == nil {
		if pathOrAncestorMatchesDir(targetPath, hInfo) {
			return true
		}
	}

	hClean := resolveRealPath(harnessDir)
	tClean := resolveRealPath(targetPath)

	if hErr == nil && pathOrAncestorMatchesDir(tClean, hInfo) {
		return true
	}

	hCmp, tCmp := hClean, tClean
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		hCmp = strings.ToLower(hCmp)
		tCmp = strings.ToLower(tCmp)
	}
	if tCmp == hCmp {
		return true
	}
	sep := string(filepath.Separator)
	if !strings.HasSuffix(hCmp, sep) {
		hCmp += sep
	}
	if strings.HasPrefix(tCmp, hCmp) {
		return true
	}
	if hErr != nil {
		return false
	}
	if finalPathInside(harnessDir, targetPath) {
		return true
	}

	// Hardlink / file-identity check across the entire harness directory tree
	// (protects config.json, temp files, session events.jsonl, and spilled
	// logs). A file with one link whose resolved path was found outside above
	// cannot be one of them, so the walk is skipped.
	if canSkipIdentityWalk(targetPath) {
		return false
	}
	if tInfo, err := os.Stat(targetPath); err == nil && ReferencesHarnessFile(harnessDir, tInfo) {
		return true
	}
	return false
}

// ReferencesHarnessFile reports whether targetInfo shares OS file identity
// (device + inode / Windows volume + file index) with harnessDir or any entry
// inside harnessDir. Pass f.Stat() from an already-opened *os.File to defeat
// both hardlinks and post-approval TOCTOU symlink swaps across all files in
// ~/.ace_harness. Fails closed if an existing harnessDir cannot be traversed.
// The walk starts from harnessDir with a trailing separator so that a
// symlinked or junctioned harness root is followed rather than skipped.
func ReferencesHarnessFile(harnessDir string, targetInfo os.FileInfo) bool {
	if strings.TrimSpace(harnessDir) == "" || targetInfo == nil {
		return false
	}
	hInfo, err := os.Stat(harnessDir)
	if err != nil {
		return false
	}
	if os.SameFile(hInfo, targetInfo) {
		return true
	}
	matched := false
	root := filepath.Clean(harnessDir)
	if !strings.HasSuffix(root, string(filepath.Separator)) {
		root += string(filepath.Separator)
	}
	walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			if errors.Is(infoErr, os.ErrNotExist) {
				return nil
			}
			return infoErr
		}
		if os.SameFile(info, targetInfo) {
			matched = true
			return fs.SkipAll
		}
		return nil
	})
	if walkErr != nil {
		return true
	}
	return matched
}

func pathOrAncestorMatchesDir(p string, dirInfo os.FileInfo) bool {
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = filepath.Clean(p)
	}
	cur := abs
	for {
		if info, err := os.Stat(cur); err == nil && os.SameFile(dirInfo, info) {
			return true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
		cur = parent
	}
}
