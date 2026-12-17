package main

import (
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/nizamial09/ceph-declarative/internal/ui"
)

var version = "dev"

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	switch os.Args[1] {
	case "apply":
		if err := runApply(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
	case "plan":
		if err := runPlan(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
	case "status":
		if err := runStatus(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
	case workerSubcommand:
		// Hidden detached worker mode (invoked only by `apply`'s self-exec).
		if err := runWorker(os.Args[2:]); err != nil {
			os.Exit(1)
		}
	case "version", "--version":
		runVersion()
	default:
		fmt.Fprintf(os.Stderr, "Unknown subcommand: %q\n\n", os.Args[1])
		printUsage()
		os.Exit(1)
	}
}

func parseLogLevel(raw string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug, nil
	case "info", "":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("invalid --log-level %q (want debug, info, warn, or error)", raw)
	}
}

func parseLogFormat(raw string) (ui.Format, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "text", "":
		return ui.FormatText, nil
	case "json":
		return ui.FormatJSON, nil
	default:
		return "", fmt.Errorf("invalid --log-format %q (want text or json)", raw)
	}
}

func printUsage() {
	fmt.Fprintf(os.Stderr, "Usage:\n"+
		"  cephdecl apply -f <manifest.yaml|dir> [-f ...] [--fsid UUID] [--foreground]\n"+
		"                 [--state-dir DIR] [--min-osds -1] [--host-batch-size 25] [--timeout 15m]\n"+
		"                 [--log-level info] [--log-format text|json] [-v]\n"+
		"      -f is repeatable and accepts files or directories (directories are walked for\n"+
		"         .yaml/.yml, skipping hidden and non-YAML files like README.md). A Day-2 apply may\n"+
		"         omit ClusterSpec and target an existing cluster via --fsid or a `kind: ClusterRef`\n"+
		"         document; with neither, the single local cluster is auto-detected.\n"+
		"  cephdecl plan -f <manifest.yaml|dir> [-f ...] [--fsid UUID] [--json]\n"+
		"      Read-only dry-run preview of what apply would do (create/configure/noop/unknown).\n"+
		"      Makes no changes, spawns no worker, and writes no run state.\n"+
		"  cephdecl status [--fsid UUID | --manifest <manifest.yaml>] [--state-dir DIR]\n"+
		"                  [--watch|-w] [--json] [--services] [--events N] [-v]\n"+
		"                  [--logs [--tail N] [--follow|-f]]\n"+
		"  cephdecl version | --version\n")
}
