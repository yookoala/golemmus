package db

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const backupPrefix = "golemmus-"

type BackupOptions struct {
	Directory string
	Keep      int
}

// Backup creates a consistent SQLite snapshot and retains the requested number
// of most-recent completed snapshots.
func (db *DB) Backup(options BackupOptions) (backupPath string, err error) {
	if db == nil || db.DB == nil {
		return "", fmt.Errorf("backup database: database is not initialized")
	}
	if options.Directory == "" {
		return "", fmt.Errorf("backup database: backup directory is required")
	}
	if options.Keep < 1 {
		return "", fmt.Errorf("backup database: retention count must be positive")
	}
	if err := os.MkdirAll(options.Directory, 0700); err != nil {
		return "", fmt.Errorf("create backup directory: %w", err)
	}

	name := backupPrefix + time.Now().UTC().Format("20060102T150405.000000000Z") + "-" + uuid.NewString() + ".db"
	backupPath = filepath.Join(options.Directory, name)
	temporaryPath := backupPath + ".tmp"
	defer func() {
		if err != nil {
			_ = os.Remove(temporaryPath)
		}
	}()

	if err := db.Exec("VACUUM INTO " + sqliteString(temporaryPath)).Error; err != nil {
		return "", fmt.Errorf("create SQLite backup: %w", err)
	}
	if err := validateBackup(temporaryPath); err != nil {
		return "", err
	}
	if err := os.Chmod(temporaryPath, 0600); err != nil {
		return "", fmt.Errorf("set backup permissions: %w", err)
	}
	if err := os.Rename(temporaryPath, backupPath); err != nil {
		return "", fmt.Errorf("publish backup: %w", err)
	}
	if err := pruneBackups(options.Directory, options.Keep); err != nil {
		return "", err
	}
	return backupPath, nil
}

func sqliteString(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func validateBackup(path string) error {
	backup, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		return fmt.Errorf("open generated backup: %w", err)
	}
	sqlDB, err := backup.DB()
	if err != nil {
		return fmt.Errorf("access generated backup: %w", err)
	}
	defer sqlDB.Close()

	var check string
	if err := backup.Raw("PRAGMA quick_check").Scan(&check).Error; err != nil {
		return fmt.Errorf("validate generated backup: %w", err)
	}
	if check != "ok" {
		return fmt.Errorf("validate generated backup: %s", check)
	}
	return nil
}

func pruneBackups(directory string, keep int) error {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return fmt.Errorf("list backups: %w", err)
	}

	var backups []string
	for _, entry := range entries {
		if entry.Type().IsRegular() && strings.HasPrefix(entry.Name(), backupPrefix) && strings.HasSuffix(entry.Name(), ".db") {
			backups = append(backups, entry.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(backups)))
	if len(backups) <= keep {
		return nil
	}
	for _, name := range backups[keep:] {
		full := filepath.Join(directory, name)
		if err := os.Remove(full); err != nil {
			return fmt.Errorf("remove expired backup %s: %w", name, err)
		}
		for _, suffix := range []string{"-wal", "-shm"} {
			if err := os.Remove(full + suffix); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("remove expired backup sidecar %s%s: %w", name, suffix, err)
			}
		}
	}
	return nil
}
