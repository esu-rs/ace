package main

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"gioui.org/app"

	"github.com/esu-rs/ace/internal/config"
	"github.com/esu-rs/ace/internal/engine"
	"github.com/esu-rs/ace/internal/provider"
	"github.com/esu-rs/ace/internal/session"
	"github.com/esu-rs/ace/internal/shell"
	"github.com/esu-rs/ace/internal/ui"
)

func main() {
	var (
		modelSlug      string
		effort         string
		reviewerModel  string
		reviewerEffort string
		workDir        string
	)

	flag.StringVar(&modelSlug, "model", "", "Main OpenRouter model slug (required)")
	flag.StringVar(&effort, "effort", "", "Main reasoning effort: none, minimal, low, medium, high, xhigh, max (required)")
	flag.StringVar(&reviewerModel, "reviewer-model", "", "Automated reviewer OpenRouter model slug (required)")
	flag.StringVar(&reviewerEffort, "reviewer-effort", "", "Reviewer reasoning effort: none, minimal, low, medium, high, xhigh, max (required)")
	flag.StringVar(&workDir, "dir", "", "Workspace directory (defaults to current working directory)")
	flag.Parse()

	if err := validateStartupFlags(modelSlug, effort, reviewerModel, reviewerEffort, flag.Args()); err != nil {
		fmt.Fprintf(os.Stderr, "ace: %v\n\nUsage:\n  ace --model <slug> --effort <level> --reviewer-model <slug> --reviewer-effort <level> [--dir <path>]\n", err)
		os.Exit(2)
	}

	harnessDir, err := config.HarnessDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "ace: %v\n", err)
		os.Exit(1)
	}
	if _, err := os.Stat(harnessDir); errors.Is(err, fs.ErrNotExist) {
		// First run: create the harness directory with owner-only access so
		// the config file the user adds next starts out private.
		if err := config.EnsureHarnessDir(harnessDir); err != nil {
			fmt.Fprintf(os.Stderr, "ace: %v\n", err)
			os.Exit(1)
		}
	}
	if err := config.CheckPrivate(harnessDir); err != nil {
		fmt.Fprintf(os.Stderr, "ace: refusing to start because the harness holds your API key and session logs.\n%v\n", err)
		os.Exit(1)
	}
	workDir, err = resolveWorkspaceDir(workDir, harnessDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ace: %v\n", err)
		os.Exit(1)
	}
	cfg, err := config.Load(harnessDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ace: %v\n", err)
		os.Exit(1)
	}

	store, err := session.Create(harnessDir, "")
	if err != nil {
		fmt.Fprintf(os.Stderr, "ace: initialize session store: %v\n", err)
		os.Exit(1)
	}

	var engPtr atomic.Pointer[engine.Engine]
	client, err := provider.NewOpenRouterClient(provider.Options{
		BaseURL: cfg.BaseURL,
		APIKey:  cfg.APIKey,
		OnTLSVerified: func(st provider.TLSStatus) {
			if e := engPtr.Load(); e != nil {
				e.UpdateTLSStatus(st)
			}
		},
		OnServerToolBlocked: func(toolType string) {
			if e := engPtr.Load(); e != nil {
				e.NoteServerToolBlocked(toolType)
			}
		},
		OnLateUsage: func(u provider.Usage) {
			if e := engPtr.Load(); e != nil {
				e.RecordLateUsage(u)
			}
		},
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "ace: initialize provider client: %v\n", err)
		os.Exit(1)
	}

	mainModel := strings.TrimSpace(modelSlug)
	mainEffort := strings.ToLower(strings.TrimSpace(effort))
	revModel := strings.TrimSpace(reviewerModel)
	revEffort := strings.ToLower(strings.TrimSpace(reviewerEffort))

	runner := shell.NewRunner(workDir, store.WriteSpill)
	eng, err := engine.New(engine.Config{
		WorkspaceDir:   workDir,
		HarnessDir:     harnessDir,
		MainModel:      mainModel,
		MainEffort:     mainEffort,
		ReviewerModel:  revModel,
		ReviewerEffort: revEffort,
		Client:         client,
		Store:          store,
		Runner:         runner,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "ace: initialize core engine: %v\n", err)
		os.Exit(1)
	}
	engPtr.Store(eng)

	env := runner.Env()
	fmt.Fprintf(os.Stderr, "ace session %s\n", store.SessionID())
	fmt.Fprintf(os.Stderr, "  workspace : %s\n", workDir)
	fmt.Fprintf(os.Stderr, "  shell     : %s (%s)\n", env.ShellName, env.ShellPath)
	if env.Warning != "" {
		fmt.Fprintf(os.Stderr, "  warning   : %s\n", env.Warning)
	}
	fmt.Fprintf(os.Stderr, "  main      : %s [%s]\n", mainModel, mainEffort)
	fmt.Fprintf(os.Stderr, "  reviewer  : %s [%s]\n", revModel, revEffort)
	fmt.Fprintf(os.Stderr, "  endpoint  : %s (ZDR enforced for inference, TLS 1.3 + PQC required)\n", cfg.BaseURL)
	fmt.Fprintf(os.Stderr, "  web tools : search and fetch via Exa (outside ZDR), date and time\n")
	fmt.Fprintf(os.Stderr, "  log dir   : %s\n", store.Dir())

	// Keep terminal attached in foreground; clean Ctrl+C shutdown cancels active
	// work and waits briefly for process-tree teardown and log flushing.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		sig := <-sigCh
		fmt.Fprintln(os.Stderr, "\nace: interrupt received, canceling active work and exiting...")
		eng.Shutdown()
		eng.WaitIdle(3 * time.Second)
		os.Exit(signalExitCode(sig))
	}()

	gui := ui.NewApp(eng)
	go func() {
		w := new(app.Window)
		err := gui.Run(w)
		eng.Shutdown()
		eng.WaitIdle(3 * time.Second)
		if err != nil {
			fmt.Fprintf(os.Stderr, "ace: window error: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}()

	// Runs Gio's OS main loop in the foreground (never backgrounds).
	app.Main()
}

// signalExitCode follows the shell convention of 128 + signal number:
// 130 for an interrupt (Ctrl+C) and 143 for SIGTERM.
func signalExitCode(sig os.Signal) int {
	if sig == syscall.SIGTERM {
		return 143
	}
	return 130
}

func validateStartupFlags(modelSlug, effort, reviewerModel, reviewerEffort string, extraArgs []string) error {
	if len(extraArgs) > 0 {
		return fmt.Errorf("unexpected positional argument(s) %q (use --dir <path> to specify workspace)", strings.Join(extraArgs, " "))
	}
	if strings.TrimSpace(modelSlug) == "" {
		return fmt.Errorf("--model is required")
	}
	if err := validateEffort("--effort", effort); err != nil {
		return err
	}
	if strings.TrimSpace(reviewerModel) == "" {
		return fmt.Errorf("--reviewer-model is required")
	}
	if err := validateEffort("--reviewer-effort", reviewerEffort); err != nil {
		return err
	}
	return nil
}

func resolveWorkspaceDir(rawDir, harnessDir string) (string, error) {
	var resolved string
	if strings.TrimSpace(rawDir) == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("resolve working directory: %w", err)
		}
		resolved = wd
	} else {
		abs, err := filepath.Abs(rawDir)
		if err != nil {
			return "", fmt.Errorf("resolve --dir %q: %w", rawDir, err)
		}
		resolved = abs
	}
	st, err := os.Stat(resolved)
	if err != nil || !st.IsDir() {
		return "", fmt.Errorf("workspace directory %q is not an accessible directory", resolved)
	}
	if strings.TrimSpace(harnessDir) != "" && config.IsInsideHarnessDir(harnessDir, resolved) {
		return "", fmt.Errorf("workspace directory %q must not reside inside protected harness directory %q", resolved, harnessDir)
	}
	return resolved, nil
}

func validateEffort(flagName, val string) error {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "none", "minimal", "low", "medium", "high", "xhigh", "max":
		return nil
	case "":
		return fmt.Errorf("%s is required", flagName)
	default:
		return fmt.Errorf("invalid %s %q (expected none, minimal, low, medium, high, xhigh, or max)", flagName, val)
	}
}
