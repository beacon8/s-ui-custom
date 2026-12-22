package cmd

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime/debug"

	"github.com/alireza0/s-ui/cmd/migration"
	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/service"
)

func ParseCmd() {
	var showVersion bool
	flag.BoolVar(&showVersion, "v", false, "show version")

	adminCmd := flag.NewFlagSet("admin", flag.ExitOnError)
	settingCmd := flag.NewFlagSet("setting", flag.ExitOnError)
	backupCmd := flag.NewFlagSet("backup", flag.ExitOnError)
	restoreCmd := flag.NewFlagSet("restore", flag.ExitOnError)

	var username string
	var password string
	var fresh bool
	var port int
	var path string
	var subPort int
	var subPath string
	var reset bool
	var assumeYes bool
	var show bool
	var output string
	var exclude string
	var restoreInput string
	var restoreYes bool
	backupCmd.StringVar(&output, "output", "", "backup output file path (use - for stdout)")
	backupCmd.StringVar(&exclude, "exclude", "", "comma-separated tables to exclude: changes,stats")
	restoreCmd.StringVar(&restoreInput, "input", "", "backup file to restore (.suibak)")
	restoreCmd.BoolVar(&restoreYes, "yes", false, "skip the confirmation prompt")
	settingCmd.BoolVar(&reset, "reset", false, "reset all settings")
	settingCmd.BoolVar(&show, "show", false, "show current settings")
	settingCmd.IntVar(&port, "port", 0, "set panel port")
	settingCmd.StringVar(&path, "path", "", "set panel path")
	settingCmd.IntVar(&subPort, "subPort", 0, "set sub port")
	settingCmd.StringVar(&subPath, "subPath", "", "set sub path")

	adminCmd.BoolVar(&show, "show", false, "show first admin credentials")
	adminCmd.BoolVar(&fresh, "fresh", false, "exit 0 if the database has no admin user yet, 1 if it has one, 2 on connection error")
	adminCmd.BoolVar(&reset, "reset", false, "reset first admin credentials")
	adminCmd.BoolVar(&assumeYes, "yes", false, "skip the confirmation prompt for -reset")
	adminCmd.StringVar(&username, "username", "", "set login username")
	adminCmd.StringVar(&password, "password", "", "set login password")

	oldUsage := flag.Usage
	flag.Usage = func() {
		oldUsage()
		fmt.Println()
		fmt.Println("Commands:")
		fmt.Println("    admin          set/reset/show first admin credentials")
		fmt.Println("    uri            Show panel URI")
		fmt.Println("    migrate        migrate form older version")
		fmt.Println("    dbmigrate      preflight/run controlled cross-database migration")
		fmt.Println("    setting        set/reset/show settings")
		fmt.Println("    healthcheck    exit 0 if the panel is listening on its configured port")
		fmt.Println("    backup         create a database backup (.suibak)")
		fmt.Println("    dbtype         print the configured database backend (sqlite or postgres)")
		fmt.Println("    restore        restore a database backup (.suibak)")
		fmt.Println("    agent          connect this server to a hub panel as a managed node")
		fmt.Println()
		adminCmd.Usage()
		fmt.Println()
		settingCmd.Usage()
		fmt.Println()
		backupCmd.Usage()
		fmt.Println()
		restoreCmd.Usage()
	}

	flag.Parse()
	if showVersion {
		fmt.Println("S-UI Panel\t", config.GetVersion())
		info, ok := debug.ReadBuildInfo()
		if ok {
			for _, dep := range info.Deps {
				if dep.Path == "github.com/sagernet/sing-box" {
					fmt.Println("Sing-Box\t", dep.Version)
					break
				}
			}
		}
		return
	}

	switch os.Args[1] {
	case "admin":
		err := adminCmd.Parse(os.Args[2:])
		if err != nil {
			fmt.Println(err)
			return
		}
		switch {
		case fresh:
			checkFresh()
		case show:
			showAdmin()
		case reset:
			resetAdmin(assumeYes)
		default:
			updateAndShowAdmin(username, password)
		}

	case "uri":
		if proceed, code := parseNoFlagCommand("uri", uriCommandUsage, os.Args[2:]); !proceed {
			if code != 0 {
				os.Exit(code)
			}
			return
		}
		getPanelURI()

	case "dbtype":
		dbType, err := config.GetDBType()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		fmt.Println(dbType)

	case "healthcheck":
		if proceed, code := parseNoFlagCommand("healthcheck", healthcheckCommandUsage, os.Args[2:]); !proceed {
			if code != 0 {
				os.Exit(code)
			}
			return
		}
		healthCheck()

	case "dbmigrate":
		code := runDBMigrateLocked(os.Args[2:], os.Stdout, os.Stderr)
		if code != 0 {
			os.Exit(code)
		}

	case "migrate":
		if proceed, code := parseNoFlagCommand("migrate", migrateCommandUsage, os.Args[2:]); !proceed {
			if code != 0 {
				os.Exit(code)
			}
			return
		}
		if err := migrateCommand(); err != nil {
			fmt.Println("Migration failed:", err)
			os.Exit(1)
		}

	case "setting":
		err := settingCmd.Parse(os.Args[2:])
		if err != nil {
			fmt.Println(err)
			return
		}
		switch {
		case show:
			showSetting()
		case reset:
			resetSetting()
		default:
			updateAndShowSetting(port, path, subPort, subPath)
		}

	case "backup":
		err := backupCmd.Parse(os.Args[2:])
		if err != nil {
			fmt.Println(err)
			return
		}
		if err := backupDb(output, exclude); err != nil {
			fmt.Fprintln(os.Stderr, "backup failed:", err)
			os.Exit(1)
		}

	case "restore":
		err := restoreCmd.Parse(os.Args[2:])
		if err != nil {
			fmt.Println(err)
			return
		}
		restoreDb(restoreInput, restoreYes)
	case "agent":
		if code := runAgentCommand(os.Args[2:]); code != 0 {
			os.Exit(code)
		}
	default:
		fmt.Println("Invalid subcommands")
		flag.Usage()
	}
}

// runDBMigrateLocked takes the shared maintenance lock for the whole CLI
// dbmigrate invocation. There is no interactive wait inside the command, so
// holding the lock for its execution does not block others while waiting for
// a human.
func runDBMigrateLocked(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return runDBMigrate(args, stdout, stderr)
	}
	action := args[0]
	if action != "preflight" && action != "run" {
		return runDBMigrate(args, stdout, stderr)
	}
	// Parse flags before taking the maintenance lock so help, invalid flags and
	// missing-confirm usage errors never acquire a lock; valid invocations are
	// parsed again by runDBMigrate inside the lock (no side effects there).
	rest := append([]string(nil), args[1:]...)
	fs, _, confirm := newDBMigrateFlagSet("dbmigrate "+action, &rest)
	if fs == nil {
		return 2
	}
	if action == "run" && (confirm == nil || *confirm == "") {
		return runDBMigrate(args, stdout, stderr)
	}
	code := 2
	err := service.WithDatabaseOperation(func() error {
		if err := checkOperationIntent(); err != nil {
			return err
		}
		code = runDBMigrate(args, stdout, stderr)
		return nil
	})
	if err != nil {
		fmt.Fprintln(stderr, "dbmigrate failed:", err)
		return 1
	}
	return code
}

func migrateCommand() error {
	return runMaintenanceGuarded(func() error {
		dbType, typeErr := config.GetDBType()
		if typeErr != nil {
			return typeErr
		}
		if dbType == config.DBPostgres {
			// PostgreSQL has no legacy schema chain; InitDB applies the current
			// schema and records the version, and is safe to run repeatedly.
			return database.InitDB(config.GetDBPath())
		}
		return migration.MigrateDb()
	})
}

const (
	uriCommandUsage         = "Usage: s-ui uri\n\nShow the panel URI."
	migrateCommandUsage     = "Usage: s-ui migrate\n\nMigrate the database from an older version."
	healthcheckCommandUsage = "Usage: s-ui healthcheck\n\nExit 0 when the panel is listening on its configured port."
)

// parseNoFlagCommand validates arguments for the three no-option commands
// before any lock, intent, database, network, or public-IP work. It uses a
// standard FlagSet with no business flags, keeps help/parse errors free of
// arbitrary positional/flag text, and preserves normal no-argument behavior.
func parseNoFlagCommand(name, usage string, args []string) (proceed bool, exitCode int) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	err := fs.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, usage)
		return false, 0
	}
	if err != nil || fs.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "s-ui %s: invalid arguments\n", name)
		fmt.Fprintln(os.Stderr, usage)
		return false, 2
	}
	return true, 0
}
