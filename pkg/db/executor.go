package db

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type RemoteExecutorProfile struct {
	ID          string    `gorm:"primaryKey"`
	Host        string    `gorm:"uniqueIndex:idx_remote_executor_profile;not null"`
	User        string    `gorm:"uniqueIndex:idx_remote_executor_profile;not null"`
	KeyFile     string    `gorm:"uniqueIndex:idx_remote_executor_profile;not null"`
	Nickname    string    `gorm:"not null"`
	LastWorkDir string    `gorm:"not null"`
	UsedAt      time.Time `gorm:"index;not null"`
}

func (p RemoteExecutorProfile) Label() string {
	return FormatExecutorLabel(p.Host, p.User, p.Nickname)
}

type ExecutorSessionCredential struct {
	ID                uint      `gorm:"primaryKey"`
	LocalSessionKey   string    `gorm:"uniqueIndex:idx_exec_sess_cred;not null"`
	ExecutorProfileID string    `gorm:"uniqueIndex:idx_exec_sess_cred;not null"`
	RemoteSessionID   string    `gorm:"not null"`
	AgentID           string    `gorm:"not null"`
	Password          string    `gorm:"not null"`
	WorkDir           string    `gorm:"not null"`
	UpdatedAt         time.Time `gorm:"autoUpdateTime"`
}

func FormatExecutorLabel(host, user, nickname string) string {
	hostPart := host
	if user != "" {
		hostPart = fmt.Sprintf("%s@%s", user, host)
	}
	if nickname != "" {
		return fmt.Sprintf("%s (%s)", nickname, hostPart)
	}
	return hostPart
}

func (db *DB) SaveRemoteExecutorProfile(profile RemoteExecutorProfile) (RemoteExecutorProfile, error) {
	profile.UsedAt = time.Now().UTC()
	if profile.ID == "" {
		profile.ID = uuid.NewString()
		err := db.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "host"}, {Name: "user"}, {Name: "key_file"}},
			DoUpdates: clause.AssignmentColumns([]string{"nickname", "last_work_dir", "used_at"}),
		}).Create(&profile).Error
		if err != nil {
			return RemoteExecutorProfile{}, err
		}
		var saved RemoteExecutorProfile
		err = db.Where("host = ? AND user = ? AND key_file = ?", profile.Host, profile.User, profile.KeyFile).First(&saved).Error
		return saved, err
	}
	values := map[string]any{
		"id": profile.ID, "host": profile.Host, "user": profile.User, "key_file": profile.KeyFile,
		"nickname": profile.Nickname, "last_work_dir": profile.LastWorkDir, "used_at": profile.UsedAt,
	}
	if err := db.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "id"}}, DoUpdates: clause.Assignments(values)}).Create(&profile).Error; err != nil {
		return RemoteExecutorProfile{}, err
	}
	return profile, nil
}

func (db *DB) ListRemoteExecutorProfiles() ([]RemoteExecutorProfile, error) {
	var profiles []RemoteExecutorProfile
	err := db.Order("used_at desc, id desc").Find(&profiles).Error
	return profiles, err
}

func (db *DB) GetRemoteExecutorProfile(id string) (RemoteExecutorProfile, error) {
	var profile RemoteExecutorProfile
	err := db.First(&profile, "id = ?", id).Error
	return profile, err
}

func (db *DB) DeleteRemoteExecutorProfile(id string) error {
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("executor_profile_id = ?", id).Delete(&ExecutorSessionCredential{}).Error; err != nil {
			return err
		}
		return tx.Delete(&RemoteExecutorProfile{}, "id = ?", id).Error
	})
}

func (db *DB) SaveExecutorSessionCredential(cred ExecutorSessionCredential) error {
	cred.UpdatedAt = time.Now().UTC()
	return db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "local_session_key"}, {Name: "executor_profile_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"remote_session_id", "agent_id", "password", "work_dir", "updated_at"}),
	}).Create(&cred).Error
}

func (db *DB) GetExecutorSessionCredential(localSessionKey, profileID string) (*ExecutorSessionCredential, error) {
	var credential ExecutorSessionCredential
	err := db.Where("local_session_key = ? AND executor_profile_id = ?", localSessionKey, profileID).First(&credential).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &credential, nil
}

func (db *DB) DeleteExecutorSessionCredential(localSessionKey, profileID string) error {
	return db.Where("local_session_key = ? AND executor_profile_id = ?", localSessionKey, profileID).Delete(&ExecutorSessionCredential{}).Error
}
