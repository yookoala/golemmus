package db

import (
	"sync"
	"time"
)

type BackupScheduler struct {
	stopOnce sync.Once
	stop     chan struct{}
	done     chan struct{}
}

// StartBackupScheduler starts an asynchronous initial backup and repeats it at
// interval. A non-positive interval disables scheduling.
func StartBackupScheduler(database *DB, options BackupOptions, interval time.Duration, reportError func(error)) *BackupScheduler {
	if interval <= 0 {
		return nil
	}
	scheduler := &BackupScheduler{stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(scheduler.done)
		backup := func() {
			if _, err := database.Backup(options); err != nil && reportError != nil {
				reportError(err)
			}
		}

		backup()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-scheduler.stop:
				return
			case <-ticker.C:
				backup()
			}
		}
	}()
	return scheduler
}

func (scheduler *BackupScheduler) Stop() {
	if scheduler == nil {
		return
	}
	scheduler.stopOnce.Do(func() {
		close(scheduler.stop)
		<-scheduler.done
	})
}
