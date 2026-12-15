package cmd

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/alireza0/s-ui/database"
)

func newDBMigrateFlagSet(name string, args *[]string) (*flag.FlagSet, *database.MigrationOptions, *string) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	opts := &database.MigrationOptions{}
	var sourceDSNEnv, targetDSNEnv string
	var sourceType, sourcePath, targetType, targetPath string
	var exclude, safetyDir, stateDir string
	var confirm string
	fs.StringVar(&sourceType, "source-type", "auto", "source type: auto, sqlite, backup, postgres")
	fs.StringVar(&sourcePath, "source", "", "source SQLite .db or .suibak path")
	fs.StringVar(&sourceDSNEnv, "source-dsn-env", "SUI_MIGRATE_SOURCE_DSN", "environment variable holding the source PostgreSQL DSN")
	fs.StringVar(&targetType, "target-type", "", "target type: sqlite or postgres")
	fs.StringVar(&targetPath, "target", "", "target SQLite file path")
	fs.StringVar(&targetDSNEnv, "target-dsn-env", "SUI_MIGRATE_TARGET_DSN", "environment variable holding the target PostgreSQL DSN")
	fs.StringVar(&exclude, "exclude", "", "comma-separated tables to exclude (controlled migration supports only stats)")
	fs.StringVar(&safetyDir, "safety-dir", "", "directory for safety backup of an existing target")
	fs.StringVar(&stateDir, "state-dir", "", "directory for short-lived one-time confirmation state (default SUI_MIGRATE_STATE_DIR)")
	fs.StringVar(&confirm, "confirm", "", "preflight confirmation token (run subcommand)")
	if err := fs.Parse(*args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return nil, nil, nil
	}
	opts.Source.Type = sourceType
	opts.Source.Path = sourcePath
	opts.Target.Type = targetType
	opts.Target.Path = targetPath
	opts.Exclude = exclude
	opts.SafetyDir = safetyDir
	opts.StateDir = stateDir
	if strings.EqualFold(sourceType, "postgres") || strings.EqualFold(sourceType, "pg") {
		opts.Source.DSN = os.Getenv(sourceDSNEnv)
	}
	if strings.EqualFold(targetType, "postgres") || strings.EqualFold(targetType, "pg") {
		opts.Target.DSN = os.Getenv(targetDSNEnv)
	}
	return fs, opts, &confirm
}

func runDBMigrate(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: dbmigrate preflight|run [flags]")
		return 2
	}
	action := args[0]
	rest := args[1:]
	fs, opts, confirm := newDBMigrateFlagSet("dbmigrate "+action, &rest)
	if fs == nil {
		return 2
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	encode := func(value any) int {
		if err := enc.Encode(value); err != nil {
			fmt.Fprintln(stderr, "migration JSON output failed:", err)
			return 1
		}
		return 0
	}
	switch action {
	case "preflight":
		report, err := database.PreflightMigration(*opts)
		if err != nil {
			fmt.Fprintln(stderr, "migration preflight failed:", err)
			if report != nil {
				if code := encode(report); code != 0 {
					return code
				}
			}
			return 1
		}
		if code := encode(report); code != 0 {
			return code
		}
		if !report.Valid {
			return 1
		}
		return 0
	case "run":
		if opts != nil && *confirm == "" {
			fmt.Fprintln(stderr, "migration run requires --confirm <token from preflight>")
			return 2
		}
		result, err := database.RunMigration(*opts, *confirm)
		if err != nil {
			fmt.Fprintln(stderr, "migration failed:", err)
			return 1
		}
		return encode(result)
	default:
		fmt.Fprintf(stderr, "unknown dbmigrate action %q (want preflight or run)\n", action)
		return 2
	}
}
