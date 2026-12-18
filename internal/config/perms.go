package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// PermissionError reports a harness path that accounts other than the current
// user can access. The harness holds the API key and every session log, so
// ace refuses to start until access is restricted.
type PermissionError struct {
	Path     string
	Problems []string
	// Fix lists commands (as argument vectors) that restrict access.
	Fix [][]string
}

func (e *PermissionError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s is accessible to other accounts: %s.", e.Path, strings.Join(e.Problems, "; "))
	if len(e.Fix) > 0 {
		b.WriteString(" To restrict it, run:")
		for _, argv := range e.Fix {
			b.WriteString("\n  ")
			b.WriteString(formatCommand(argv))
		}
	}
	return b.String()
}

// CheckPrivate verifies that harnessDir and its config file (when present)
// are owned by and accessible only to the current user. On Windows, SYSTEM and
// the Administrators group may also have access, as they do on a user's home
// directory by default. Missing paths are not an error.
func CheckPrivate(harnessDir string) error {
	if strings.TrimSpace(harnessDir) == "" {
		return errors.New("harness directory path must not be empty")
	}
	harnessDir = filepath.Clean(harnessDir)
	var errs []error
	for _, p := range []struct {
		path  string
		isDir bool
	}{
		{harnessDir, true},
		{filepath.Join(harnessDir, ConfigFileName), false},
	} {
		if _, err := os.Stat(p.path); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err := checkPrivatePath(p.path, p.isDir); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// formatCommand renders argv for display in the platform's usual shell.
func formatCommand(argv []string) string {
	quoted := make([]string, len(argv))
	for i, a := range argv {
		quoted[i] = quoteArg(a)
	}
	return strings.Join(quoted, " ")
}

func quoteArg(a string) string {
	if a != "" && !strings.ContainsAny(a, " \t\r\n\"'$`&|;<>()*?[]{}!#~%^,") {
		return a
	}
	if runtime.GOOS == "windows" {
		// PowerShell expands $, backtick, and nested double quotes inside "...",
		// and treats % literally inside single quotes (in cmd.exe, neither quote
		// form suppresses %VAR%). Use PowerShell single-quoting whenever any of
		// those appear so printed fix commands stay literal in PowerShell.
		if strings.ContainsAny(a, "\"$`%\r\n") {
			return "'" + strings.ReplaceAll(a, "'", "''") + "'"
		}
		// Double any trailing backslashes so CommandLineToArgvW does not treat
		// them as escaping the closing quote.
		trailing := 0
		for trailing < len(a) && a[len(a)-1-trailing] == '\\' {
			trailing++
		}
		return `"` + a + strings.Repeat(`\`, trailing) + `"`
	}
	return "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
}
