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

// dbSetting reads key from the environment first, then from the database env
// file. The file is optional: a plain SQLite install has none.
func dbSetting(key string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	path := os.Getenv("SUI_DB_ENV_FILE")
	if path == "" {
		path = DatabaseEnvFile
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(name) != key {
			continue
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' && value[len(value)-1] == '"' || value[0] == '\'' && value[len(value)-1] == '\'') {
			value = value[1 : len(value)-1]
		}
		return value
	}
	return ""
}

// GetDBType returns the configured database backend. Unset means SQLite.
func GetDBType() (string, error) {
	dbType := strings.ToLower(strings.TrimSpace(dbSetting("SUI_DB_TYPE")))
	switch dbType {
	case "", DBSQLite:
		return DBSQLite, nil
	case DBPostgres:
		return DBPostgres, nil
	}
	return "", fmt.Errorf("unsupported SUI_DB_TYPE %q: want sqlite or postgres", dbType)
}

func GetDBDSN() string {
	return dbSetting("SUI_DB_DSN")
}
