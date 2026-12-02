package db

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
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

type LightSandboxSourceType string

const (
	SandboxSourceImage         LightSandboxSourceType = "image"
	SandboxSourceContainerfile LightSandboxSourceType = "containerfile"
)

type LightSandboxProfile struct {
	ID                string                 `gorm:"primaryKey"`
	Name              string                 `gorm:"not null"`
	SourceType        LightSandboxSourceType `gorm:"not null"`
	ImageRef          string                 `gorm:"not null"`
	ContainerfilePath string                 `gorm:"not null"`
	UsedAt            time.Time              `gorm:"index;not null"`
}

func (p LightSandboxProfile) Label() string {
	return fmt.Sprintf("%s (Light Sandbox)", p.Name)
}

func (p LightSandboxProfile) SourceSummary() string {
	if p.SourceType == SandboxSourceContainerfile {
		return p.ContainerfilePath
	}
	return p.ImageRef
}

type SandboxMount struct {
	Path     string `json:"path"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

type LightSandboxSessionState struct {
	LocalSessionKey string    `gorm:"primaryKey"`
	ProfileID       string    `gorm:"index;not null"`
	WorkDir         string    `gorm:"not null"`
	MountsJSON      string    `gorm:"not null"`
	UpdatedAt       time.Time `gorm:"autoUpdateTime"`
}

func (s LightSandboxSessionState) Mounts() []SandboxMount {
	if s.MountsJSON == "" {
		return nil
	}
	var mounts []SandboxMount
	if err := json.Unmarshal([]byte(s.MountsJSON), &mounts); err != nil {
		return nil
	}
	return mounts
}

func (db *DB) SaveLightSandboxProfile(profile LightSandboxProfile) (LightSandboxProfile, error) {
	profile.Name = strings.TrimSpace(profile.Name)
	if profile.Name == "" {
		return LightSandboxProfile{}, errors.New("sandbox profile name is required")
	}
	switch profile.SourceType {
	case SandboxSourceImage:
		profile.ImageRef = strings.TrimSpace(profile.ImageRef)
		if profile.ImageRef == "" {
			return LightSandboxProfile{}, errors.New("sandbox image reference is required")
		}
		profile.ContainerfilePath = ""
	case SandboxSourceContainerfile:
		profile.ContainerfilePath = strings.TrimSpace(profile.ContainerfilePath)
		if profile.ContainerfilePath == "" {
			return LightSandboxProfile{}, errors.New("sandbox Containerfile path is required")
		}
		profile.ImageRef = ""
	default:
		return LightSandboxProfile{}, fmt.Errorf("unsupported sandbox source type %q", profile.SourceType)
	}
	profile.UsedAt = time.Now().UTC()
	if profile.ID == "" {
		profile.ID = uuid.NewString()
		if err := db.Create(&profile).Error; err != nil {
			return LightSandboxProfile{}, err
		}
		return profile, nil
	}
	values := map[string]any{
		"id":                 profile.ID,
		"name":               profile.Name,
		"source_type":        profile.SourceType,
		"image_ref":          profile.ImageRef,
		"containerfile_path": profile.ContainerfilePath,
		"used_at":            profile.UsedAt,
	}
	if err := db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "id"}},
		DoUpdates: clause.Assignments(values),
	}).Create(&profile).Error; err != nil {
		return LightSandboxProfile{}, err
	}
	return profile, nil
}

func (db *DB) ListLightSandboxProfiles() ([]LightSandboxProfile, error) {
	var profiles []LightSandboxProfile
	err := db.Order("used_at desc, id desc").Find(&profiles).Error
	return profiles, err
}

func (db *DB) GetLightSandboxProfile(id string) (LightSandboxProfile, error) {
	var profile LightSandboxProfile
	err := db.First(&profile, "id = ?", id).Error
	return profile, err
}

func (db *DB) DeleteLightSandboxProfile(id string) error {
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("profile_id = ?", id).Delete(&LightSandboxSessionState{}).Error; err != nil {
			return err
		}
		return tx.Delete(&LightSandboxProfile{}, "id = ?", id).Error
	})
}

func (db *DB) SaveLightSandboxSessionState(localSessionKey, profileID, workDir string, mounts []SandboxMount) error {
	if mounts == nil {
		mounts = []SandboxMount{}
	}
	encoded, err := json.Marshal(mounts)
	if err != nil {
		return fmt.Errorf("encode sandbox mounts: %w", err)
	}
	state := LightSandboxSessionState{
		LocalSessionKey: localSessionKey,
		ProfileID:       profileID,
		WorkDir:         workDir,
		MountsJSON:      string(encoded),
		UpdatedAt:       time.Now().UTC(),
	}
	return db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "local_session_key"}},
		DoUpdates: clause.AssignmentColumns([]string{"profile_id", "work_dir", "mounts_json", "updated_at"}),
	}).Create(&state).Error
}

func (db *DB) GetLightSandboxSessionState(localSessionKey string) (*LightSandboxSessionState, error) {
	var state LightSandboxSessionState
	err := db.Where("local_session_key = ?", localSessionKey).First(&state).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &state, nil
}

func (db *DB) DeleteLightSandboxSessionState(localSessionKey string) error {
	return db.Where("local_session_key = ?", localSessionKey).Delete(&LightSandboxSessionState{}).Error
}

func sameDirectoryPath(path, target string) bool {
	if path == "" || target == "" {
		return false
	}
	cleanTarget := filepath.Clean(target)
	if path == target || filepath.Clean(path) == cleanTarget {
		return true
	}
	if canonical, err := CanonicalDirectory(path); err == nil && canonical == cleanTarget {
		return true
	}
	return false
}

// RewriteSandboxMounts replaces any mount matching from with to, deduplicating
// entries that resolve to to while preserving ReadOnly semantics (read-write
// takes precedence over read-only if both are present).
func RewriteSandboxMounts(mounts []SandboxMount, from, to string) ([]SandboxMount, bool) {
	if len(mounts) == 0 || from == "" || to == "" {
		return mounts, false
	}
	cleanFrom := filepath.Clean(from)
	cleanTo := filepath.Clean(to)
	if cleanFrom == cleanTo {
		return mounts, false
	}
	rewritten := make([]SandboxMount, 0, len(mounts))
	changed := false
	toIdx := -1
	for _, m := range mounts {
		path := m.Path
		isFrom := sameDirectoryPath(path, cleanFrom)
		isTo := !isFrom && sameDirectoryPath(path, cleanTo)
		if isFrom {
			path = to
			changed = true
			isTo = true
		}
		if isTo {
			if toIdx >= 0 {
				rewritten[toIdx].ReadOnly = rewritten[toIdx].ReadOnly && m.ReadOnly
				changed = true
				continue
			}
			toIdx = len(rewritten)
			rewritten = append(rewritten, SandboxMount{Path: path, ReadOnly: m.ReadOnly})
			continue
		}
		rewritten = append(rewritten, m)
	}
	return rewritten, changed
}
