package config

import (
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

//go:embed version
var version string

//go:embed name
var name string

type LogLevel string

const (
	Debug LogLevel = "debug"
	Info  LogLevel = "info"
	Warn  LogLevel = "warn"
	Error LogLevel = "error"
)

func GetVersion() string {
	return strings.TrimSpace(version)
}

func GetName() string {
	return strings.TrimSpace(name)
}

func GetLogLevel() LogLevel {
	if IsDebug() {
		return Debug
	}
	logLevel := os.Getenv("SUI_LOG_LEVEL")
	if logLevel == "" {
		return Info
	}
	return LogLevel(logLevel)
}

func IsDebug() bool {
	return os.Getenv("SUI_DEBUG") == "true"
}

func GetDBFolderPath() string {
	dbFolderPath := os.Getenv("SUI_DB_FOLDER")
	if dbFolderPath == "" {
		dir, err := filepath.Abs(filepath.Dir(os.Args[0]))
		if err != nil {
			// Cross-platform fallback path
			if runtime.GOOS == "windows" {
				return "C:\\Program Files\\s-ui\\db"
			}
			return "/usr/local/s-ui/db"
		}
		dbFolderPath = filepath.Join(dir, "db")
	}
	return dbFolderPath
}

func GetDBPath() string {
	return fmt.Sprintf("%s/%s.db", GetDBFolderPath(), GetName())
}

const (
	DBSQLite   = "sqlite"
	DBPostgres = "postgres"
)

// DatabaseEnvFile holds the database connection written by install.sh so the
// service, the CLI and the panel open the same backend. An explicit environment
// variable always wins over the file.
const DatabaseEnvFile = "/etc/s-ui/database.env"

type dbFileConfig struct {
	dbType string
	dsn    string
}

func databaseEnvPath() string {
	if path := os.Getenv("SUI_DB_ENV_FILE"); path != "" {
		return path
	}
	return DatabaseEnvFile
}

// readDatabaseEnvFile loads the shared database configuration. A missing file
// is normal (plain SQLite install); any other read error (permissions, a
// directory, I/O) is returned so a configured PostgreSQL install cannot
// silently fall back to SQLite.
func readDatabaseEnvFile() (dbFileConfig, error) {
	var cfg dbFileConfig
	path := databaseEnvPath()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return cfg, fmt.Errorf("unable to read database configuration %s: %w", path, err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' && value[len(value)-1] == '"' || value[0] == '\'' && value[len(value)-1] == '\'') {
			value = value[1 : len(value)-1]
		}
		switch strings.TrimSpace(name) {
		case "SUI_DB_TYPE":
			cfg.dbType = value
		case "SUI_DB_DSN":
			cfg.dsn = value
		}
	}
	return cfg, nil
}

func normalizeDBType(value string) (string, error) {
	dbType := strings.ToLower(strings.TrimSpace(value))
	switch dbType {
	case "", DBSQLite:
		return DBSQLite, nil
	case DBPostgres:
		return DBPostgres, nil
	}
	return "", fmt.Errorf("unsupported SUI_DB_TYPE %q: want sqlite or postgres", value)
}

// GetDBType returns the configured database backend. Unset means SQLite. An
// explicit environment variable takes priority over the database env file;
// unreadable configuration is an error, never a silent SQLite fallback.
func GetDBType() (string, error) {
	if value := os.Getenv("SUI_DB_TYPE"); value != "" {
		return normalizeDBType(value)
	}
	cfg, err := readDatabaseEnvFile()
	if err != nil {
		return "", err
	}
	return normalizeDBType(cfg.dbType)
}

// GetDBDSN returns the PostgreSQL connection string, or "" for SQLite.
func GetDBDSN() (string, error) {
	if value := os.Getenv("SUI_DB_DSN"); value != "" {
		return value, nil
	}
	cfg, err := readDatabaseEnvFile()
	if err != nil {
		return "", err
	}
	return cfg.dsn, nil
}
