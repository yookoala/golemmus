package session

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/transcript"
)

const (
	ArchiveFormatVersion = 1

	maxArchiveEntryBytes = 64 << 20  // 64 MiB per tar entry
	maxArchiveTotalBytes = 256 << 20 // 256 MiB total decompressed archive payload
)

type ArchiveManifest struct {
	FormatVersion    int                      `json:"format_version"`
	ExportedAt       time.Time                `json:"exported_at"`
	AppVersion       string                   `json:"app_version,omitempty"`
	OptionalFeatures []string                 `json:"optional_features"`
	RequiredFeatures []string                 `json:"required_features"`
	Sessions         []ArchiveManifestSession `json:"sessions"`
}

type ArchiveManifestSession struct {
	ID        string    `json:"id"`
	Path      string    `json:"path"`
	Directory string    `json:"directory"`
	Title     string    `json:"title,omitempty"`
	Preview   string    `json:"preview"`
	UpdatedAt time.Time `json:"updated_at"`
}

type ArchiveSessionMeta struct {
	ID             string    `json:"id"`
	Directory      string    `json:"directory"`
	Title          string    `json:"title,omitempty"`
	Preview        string    `json:"preview"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	SessionVersion int       `json:"session_version"`
	HasCheckpoints bool      `json:"has_checkpoints"`
	HasSubagents   bool      `json:"has_subagents,omitempty"`
	Raw            bool      `json:"raw"`
	Warnings       []string  `json:"warnings"`
}

type ArchiveSubagent struct {
	SubagentID     string          `json:"subagent_id"`
	ParentID       string          `json:"parent_id,omitempty"`
	Name           string          `json:"name,omitempty"`
	ProviderName   string          `json:"provider_name,omitempty"`
	ModelID        string          `json:"model_id,omitempty"`
	Status         string          `json:"status"`
	ExecutorID     string          `json:"executor_id,omitempty"`
	Background     bool            `json:"background,omitempty"`
	ElapsedSeconds float64         `json:"elapsed_seconds,omitempty"`
	Setup          json.RawMessage `json:"setup,omitempty"`
	Transcript     json.RawMessage `json:"transcript"`
	CreatedAt      time.Time       `json:"created_at"`
	UpdatedAt      time.Time       `json:"updated_at"`
}

type ExportOptions struct {
	IncludeCheckpoints bool
	Raw                bool
	AppVersion         string
	Now                func() time.Time
	SubagentsBySession map[string][]db.SubagentSession
}

type ExportResult struct {
	Count    int
	Warnings []string
}

type ArchiveSession struct {
	Meta        ArchiveSessionMeta
	History     []byte
	Transcript  []byte
	Checkpoints []byte
	Subagents   []ArchiveSubagent
}

type DecodedArchive struct {
	Manifest ArchiveManifest
	Sessions []ArchiveSession
}

type preparedArchiveSession struct {
	manifestEntry ArchiveManifestSession
	metaBytes     []byte
	historyBytes  []byte
	transcript    []byte
	checkpoints   []byte
	subagents     []byte
	hasCheckpts   bool
	hasSubagents  bool
	raw           bool
}

// WriteArchive encodes one or more conversation sessions into a gzip-compressed
// POSIX/PAX tar archive. manifest.json is always written first.
func WriteArchive(w io.Writer, sessions []db.ConversationSession, opts ExportOptions) (ExportResult, error) {
	if len(sessions) == 0 {
		return ExportResult{}, errors.New("at least one session is required to export")
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()

	seenIDs := make(map[string]struct{}, len(sessions))
	prepared := make([]preparedArchiveSession, 0, len(sessions))
	var warnings []string
	anyCheckpoints := false
	anySubagents := false
	anyRaw := false

	for _, s := range sessions {
		if err := validateArchiveSessionID(s.ID); err != nil {
			return ExportResult{}, err
		}
		if _, dup := seenIDs[s.ID]; dup {
			return ExportResult{}, fmt.Errorf("duplicate session id %q in export set", s.ID)
		}
		seenIDs[s.ID] = struct{}{}

		item, itemWarnings, err := prepareArchiveSession(s, opts, now)
		if err != nil {
			return ExportResult{}, fmt.Errorf("export session %s: %w", s.ID, err)
		}
		prepared = append(prepared, item)
		warnings = append(warnings, itemWarnings...)
		if item.hasCheckpts {
			anyCheckpoints = true
		}
		if item.hasSubagents {
			anySubagents = true
		}
		if item.raw {
			anyRaw = true
		}
	}

	optionalFeatures := []string{}
	if anyCheckpoints {
		optionalFeatures = append(optionalFeatures, "checkpoints")
	}
	if anySubagents {
		optionalFeatures = append(optionalFeatures, "subagents")
	}
	if anyRaw {
		optionalFeatures = append(optionalFeatures, "raw")
	}

	manifestSessions := make([]ArchiveManifestSession, len(prepared))
	for i, item := range prepared {
		manifestSessions[i] = item.manifestEntry
	}
	manifest := ArchiveManifest{
		FormatVersion:    ArchiveFormatVersion,
		ExportedAt:       now,
		AppVersion:       opts.AppVersion,
		OptionalFeatures: optionalFeatures,
		RequiredFeatures: []string{},
		Sessions:         manifestSessions,
	}
	manifestBytes, err := marshalPrettyJSON(manifest)
	if err != nil {
		return ExportResult{}, fmt.Errorf("encode archive manifest: %w", err)
	}

	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)

	if err := writeTarFile(tw, "manifest.json", manifestBytes, now); err != nil {
		_ = tw.Close()
		_ = gz.Close()
		return ExportResult{}, err
	}

	for _, item := range prepared {
		base := item.manifestEntry.Path
		modTime := item.manifestEntry.UpdatedAt
		if modTime.IsZero() {
			modTime = now
		}
		if err := writeTarFile(tw, base+"/meta.json", item.metaBytes, modTime); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return ExportResult{}, err
		}
		if err := writeTarFile(tw, base+"/history.json", item.historyBytes, modTime); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return ExportResult{}, err
		}
		if err := writeTarFile(tw, base+"/transcript.json", item.transcript, modTime); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return ExportResult{}, err
		}
		if item.hasCheckpts {
			if err := writeTarFile(tw, base+"/checkpoints.json", item.checkpoints, modTime); err != nil {
				_ = tw.Close()
				_ = gz.Close()
				return ExportResult{}, err
			}
		}
		if item.hasSubagents {
			if err := writeTarFile(tw, base+"/subagents.json", item.subagents, modTime); err != nil {
				_ = tw.Close()
				_ = gz.Close()
				return ExportResult{}, err
			}
		}
	}

	if err := tw.Close(); err != nil {
		_ = gz.Close()
		return ExportResult{}, fmt.Errorf("close tar archive: %w", err)
	}
	if err := gz.Close(); err != nil {
		return ExportResult{}, fmt.Errorf("close gzip stream: %w", err)
	}

	return ExportResult{
		Count:    len(prepared),
		Warnings: warnings,
	}, nil
}

func prepareArchiveSession(s db.ConversationSession, opts ExportOptions, now time.Time) (preparedArchiveSession, []string, error) {
	sessionWarnings := []string{}
	resultWarnings := []string{}
	isRaw := false

	if s.LeaseToken != "" && s.LeaseExpiresAt != nil && s.LeaseExpiresAt.After(now) {
		msg := fmt.Sprintf("session %s has an active lease; exported snapshot may be in-flight", s.ID)
		sessionWarnings = append(sessionWarnings, msg)
		resultWarnings = append(resultWarnings, msg)
	}

	if s.Version != db.ConversationSessionVersion {
		err := fmt.Errorf("unsupported session version %d", s.Version)
		if !opts.Raw {
			return preparedArchiveSession{}, nil, err
		}
		isRaw = true
		sessionWarnings = append(sessionWarnings, err.Error())
		resultWarnings = append(resultWarnings, fmt.Sprintf("session %s: %v", s.ID, err))
	}

	historyOut, historyErr := formatOrRawJSON(s.History, func(b []byte) error {
		_, _, err := DecodeHistory(b)
		return err
	}, opts.Raw)
	if historyErr != nil {
		if !opts.Raw {
			return preparedArchiveSession{}, nil, fmt.Errorf("invalid history: %w", historyErr)
		}
		isRaw = true
		msg := fmt.Sprintf("invalid history: %v", historyErr)
		sessionWarnings = append(sessionWarnings, msg)
		resultWarnings = append(resultWarnings, fmt.Sprintf("session %s: %s", s.ID, msg))
	}

	transcriptOut, transcriptErr := formatOrRawJSON(s.Transcript, func(b []byte) error {
		var snap transcript.Snapshot
		if err := json.Unmarshal(b, &snap); err != nil {
			return err
		}
		return snap.Validate()
	}, opts.Raw)
	if transcriptErr != nil {
		if !opts.Raw {
			return preparedArchiveSession{}, nil, fmt.Errorf("invalid transcript: %w", transcriptErr)
		}
		isRaw = true
		msg := fmt.Sprintf("invalid transcript: %v", transcriptErr)
		sessionWarnings = append(sessionWarnings, msg)
		resultWarnings = append(resultWarnings, fmt.Sprintf("session %s: %s", s.ID, msg))
	}

	var checkpointsOut []byte
	hasCheckpoints := opts.IncludeCheckpoints && len(bytes.TrimSpace(s.Checkpoints)) > 0
	if hasCheckpoints {
		var cpErr error
		checkpointsOut, cpErr = formatOrRawJSON(s.Checkpoints, func(b []byte) error {
			_, err := DecodeTimeline(b)
			return err
		}, opts.Raw)
		if cpErr != nil {
			if !opts.Raw {
				return preparedArchiveSession{}, nil, fmt.Errorf("invalid checkpoints: %w", cpErr)
			}
			isRaw = true
			msg := fmt.Sprintf("invalid checkpoints: %v", cpErr)
			sessionWarnings = append(sessionWarnings, msg)
			resultWarnings = append(resultWarnings, fmt.Sprintf("session %s: %s", s.ID, msg))
		}
	}

	var subagentsOut []byte
	subRows := opts.SubagentsBySession[s.ID]
	hasSubagents := len(subRows) > 0
	if hasSubagents {
		archSubs := make([]ArchiveSubagent, 0, len(subRows))
		for _, sub := range subRows {
			subID := strings.TrimSpace(sub.SubagentID)
			if subID == "" {
				err := errors.New("subagent row missing subagent_id")
				if !opts.Raw {
					return preparedArchiveSession{}, nil, err
				}
				isRaw = true
				sessionWarnings = append(sessionWarnings, err.Error())
				resultWarnings = append(resultWarnings, fmt.Sprintf("session %s: %v", s.ID, err))
				continue
			}
			var subTranscript json.RawMessage
			if len(bytes.TrimSpace(sub.Transcript)) > 0 {
				var snap transcript.Snapshot
				var subErr error
				if err := json.Unmarshal(sub.Transcript, &snap); err != nil {
					subErr = err
				} else {
					subErr = snap.Validate()
				}
				if subErr != nil {
					if !opts.Raw {
						return preparedArchiveSession{}, nil, fmt.Errorf("invalid subagent %s transcript: %w", subID, subErr)
					}
					isRaw = true
					msg := fmt.Sprintf("invalid subagent %s transcript: %v", subID, subErr)
					sessionWarnings = append(sessionWarnings, msg)
					resultWarnings = append(resultWarnings, fmt.Sprintf("session %s: %s", s.ID, msg))
				}
				if compacted, cErr := compactJSON(sub.Transcript); cErr == nil {
					subTranscript = compacted
				} else {
					emptySnap, _ := json.Marshal(transcript.New().Snapshot())
					subTranscript = emptySnap
				}
			} else {
				emptySnap, _ := json.Marshal(transcript.New().Snapshot())
				subTranscript = emptySnap
			}
			var subSetup json.RawMessage
			if len(bytes.TrimSpace(sub.Setup)) > 0 {
				if compacted, cErr := compactJSON(sub.Setup); cErr == nil {
					subSetup = compacted
				}
			}
			archSubs = append(archSubs, ArchiveSubagent{
				SubagentID:     subID,
				ParentID:       sub.ParentID,
				Name:           sub.Name,
				ProviderName:   sub.ProviderName,
				ModelID:        sub.ModelID,
				Status:         sub.Status,
				ExecutorID:     sub.ExecutorID,
				Background:     sub.Background,
				ElapsedSeconds: sub.ElapsedSeconds,
				Setup:          subSetup,
				Transcript:     subTranscript,
				CreatedAt:      sub.CreatedAt.UTC(),
				UpdatedAt:      sub.UpdatedAt.UTC(),
			})
		}
		if len(archSubs) > 0 {
			var encErr error
			subagentsOut, encErr = marshalPrettyJSON(archSubs)
			if encErr != nil {
				return preparedArchiveSession{}, nil, fmt.Errorf("encode subagents.json: %w", encErr)
			}
		} else {
			hasSubagents = false
		}
	}

	meta := ArchiveSessionMeta{
		ID:             s.ID,
		Directory:      s.Directory,
		Title:          s.Title,
		Preview:        s.Preview,
		CreatedAt:      s.CreatedAt.UTC(),
		UpdatedAt:      s.UpdatedAt.UTC(),
		SessionVersion: s.Version,
		HasCheckpoints: hasCheckpoints,
		HasSubagents:   hasSubagents,
		Raw:            isRaw,
		Warnings:       sessionWarnings,
	}
	metaBytes, err := marshalPrettyJSON(meta)
	if err != nil {
		return preparedArchiveSession{}, nil, fmt.Errorf("encode meta.json: %w", err)
	}

	return preparedArchiveSession{
		manifestEntry: ArchiveManifestSession{
			ID:        s.ID,
			Path:      "sessions/" + s.ID,
			Directory: s.Directory,
			Title:     s.Title,
			Preview:   s.Preview,
			UpdatedAt: s.UpdatedAt.UTC(),
		},
		metaBytes:    metaBytes,
		historyBytes: historyOut,
		transcript:   transcriptOut,
		checkpoints:  checkpointsOut,
		subagents:    subagentsOut,
		hasCheckpts:  hasCheckpoints,
		hasSubagents: hasSubagents,
		raw:          isRaw,
	}, resultWarnings, nil
}

// ReadArchive decodes a .tar.gz or uncompressed .tar session archive strictly
// in memory without extracting anything to disk.
func ReadArchive(r io.Reader) (*DecodedArchive, error) {
	br := bufio.NewReader(r)
	magic, err := br.Peek(2)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("peek archive stream: %w", err)
	}

	var tarStream io.Reader = br
	if len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, err := gzip.NewReader(br)
		if err != nil {
			return nil, fmt.Errorf("open gzip stream: %w", err)
		}
		defer gz.Close()
		tarStream = gz
	}

	tr := tar.NewReader(tarStream)
	files := make(map[string][]byte)
	var totalBytes int64

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read tar header: %w", err)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if hdr.Name == "." || hdr.Name == "./" {
				continue
			}
			if _, err := validateTarPath(hdr.Name); err != nil {
				return nil, err
			}
			continue
		case tar.TypeReg, tar.TypeRegA:
		default:
			return nil, fmt.Errorf("archive entry %q has unsupported file type %q", hdr.Name, hdr.Typeflag)
		}

		cleanName, err := validateTarPath(hdr.Name)
		if err != nil {
			return nil, err
		}

		if hdr.Size < 0 || hdr.Size > maxArchiveEntryBytes {
			return nil, fmt.Errorf("archive entry %q exceeds size limit (%d bytes)", cleanName, maxArchiveEntryBytes)
		}

		limited := io.LimitReader(tr, maxArchiveEntryBytes+1)
		data, err := io.ReadAll(limited)
		if err != nil {
			return nil, fmt.Errorf("read archive entry %q: %w", cleanName, err)
		}
		if int64(len(data)) > maxArchiveEntryBytes {
			return nil, fmt.Errorf("archive entry %q exceeds size limit (%d bytes)", cleanName, maxArchiveEntryBytes)
		}
		totalBytes += int64(len(data))
		if totalBytes > maxArchiveTotalBytes {
			return nil, fmt.Errorf("archive exceeds total decompressed size limit (%d bytes)", maxArchiveTotalBytes)
		}

		if isRecognizedArchivePath(cleanName) {
			if _, exists := files[cleanName]; exists {
				return nil, fmt.Errorf("duplicate archive entry %q", cleanName)
			}
			files[cleanName] = data
		}
	}

	manifestData, ok := files["manifest.json"]
	if !ok {
		return nil, errors.New("archive is missing manifest.json")
	}
	var manifest ArchiveManifest
	if err := json.Unmarshal(manifestData, &manifest); err != nil {
		return nil, fmt.Errorf("decode manifest.json: %w", err)
	}
	if manifest.FormatVersion != ArchiveFormatVersion {
		return nil, fmt.Errorf("unsupported archive format_version %d (supported: %d)", manifest.FormatVersion, ArchiveFormatVersion)
	}
	for _, feat := range manifest.RequiredFeatures {
		return nil, fmt.Errorf("archive requires unsupported feature %q", feat)
	}
	if len(manifest.Sessions) == 0 {
		return nil, errors.New("archive manifest contains no sessions")
	}

	decodedSessions := make([]ArchiveSession, 0, len(manifest.Sessions))
	seen := make(map[string]struct{}, len(manifest.Sessions))
	for _, entry := range manifest.Sessions {
		if err := validateArchiveSessionID(entry.ID); err != nil {
			return nil, fmt.Errorf("manifest session entry: %w", err)
		}
		if _, dup := seen[entry.ID]; dup {
			return nil, fmt.Errorf("manifest contains duplicate session id %q", entry.ID)
		}
		seen[entry.ID] = struct{}{}

		basePath := entry.Path
		if basePath == "" {
			basePath = "sessions/" + entry.ID
		}
		cleanBase, err := validateTarPath(basePath)
		if err != nil {
			return nil, fmt.Errorf("manifest session %s path: %w", entry.ID, err)
		}

		metaData, ok := files[cleanBase+"/meta.json"]
		if !ok {
			return nil, fmt.Errorf("archive is missing %s/meta.json", cleanBase)
		}
		var meta ArchiveSessionMeta
		if err := json.Unmarshal(metaData, &meta); err != nil {
			return nil, fmt.Errorf("decode %s/meta.json: %w", cleanBase, err)
		}
		if meta.ID != entry.ID {
			return nil, fmt.Errorf("session meta id %q does not match manifest id %q", meta.ID, entry.ID)
		}

		historyData, ok := files[cleanBase+"/history.json"]
		if !ok {
			return nil, fmt.Errorf("archive is missing %s/history.json", cleanBase)
		}
		transcriptData, ok := files[cleanBase+"/transcript.json"]
		if !ok {
			return nil, fmt.Errorf("archive is missing %s/transcript.json", cleanBase)
		}
		checkpointsData, hasCPFile := files[cleanBase+"/checkpoints.json"]
		if meta.HasCheckpoints && !hasCPFile {
			return nil, fmt.Errorf("archive is missing %s/checkpoints.json", cleanBase)
		}
		subagentsData, hasSubFile := files[cleanBase+"/subagents.json"]
		if meta.HasSubagents && !hasSubFile {
			return nil, fmt.Errorf("archive is missing %s/subagents.json", cleanBase)
		}
		var decodedSubagents []ArchiveSubagent
		if hasSubFile {
			if err := json.Unmarshal(subagentsData, &decodedSubagents); err != nil {
				return nil, fmt.Errorf("decode %s/subagents.json: %w", cleanBase, err)
			}
			seenSub := make(map[string]struct{}, len(decodedSubagents))
			for _, sub := range decodedSubagents {
				if strings.TrimSpace(sub.SubagentID) == "" {
					return nil, fmt.Errorf("%s/subagents.json contains entry with empty subagent_id", cleanBase)
				}
				if _, dup := seenSub[sub.SubagentID]; dup {
					return nil, fmt.Errorf("%s/subagents.json contains duplicate subagent_id %q", cleanBase, sub.SubagentID)
				}
				seenSub[sub.SubagentID] = struct{}{}
				var snap transcript.Snapshot
				if err := json.Unmarshal(sub.Transcript, &snap); err != nil {
					return nil, fmt.Errorf("%s/subagents.json subagent %q transcript: %w", cleanBase, sub.SubagentID, err)
				}
				if err := snap.Validate(); err != nil {
					return nil, fmt.Errorf("%s/subagents.json subagent %q transcript: %w", cleanBase, sub.SubagentID, err)
				}
			}
		}

		decodedSessions = append(decodedSessions, ArchiveSession{
			Meta:        meta,
			History:     historyData,
			Transcript:  transcriptData,
			Checkpoints: checkpointsData,
			Subagents:   decodedSubagents,
		})
	}

	return &DecodedArchive{
		Manifest: manifest,
		Sessions: decodedSessions,
	}, nil
}

// PrepareImportRow validates a decoded ArchiveSession, normalizes interrupted
// transcripts, resolves the target directory, and builds a db.ConversationSession
// ready for ImportConversationSession.
func PrepareImportRow(item ArchiveSession, targetDir string) (db.ConversationSession, error) {
	if item.Meta.SessionVersion != db.ConversationSessionVersion {
		return db.ConversationSession{}, fmt.Errorf("session %s has unsupported session_version %d", item.Meta.ID, item.Meta.SessionVersion)
	}
	if _, _, err := DecodeHistory(item.History); err != nil {
		return db.ConversationSession{}, fmt.Errorf("session %s history: %w", item.Meta.ID, err)
	}
	compactHistory, err := compactJSON(item.History)
	if err != nil {
		return db.ConversationSession{}, fmt.Errorf("session %s history compact: %w", item.Meta.ID, err)
	}

	var snap transcript.Snapshot
	if err := json.Unmarshal(item.Transcript, &snap); err != nil {
		return db.ConversationSession{}, fmt.Errorf("session %s transcript: %w", item.Meta.ID, err)
	}
	if err := snap.Validate(); err != nil {
		return db.ConversationSession{}, fmt.Errorf("session %s transcript: %w", item.Meta.ID, err)
	}
	normalized, err := transcript.NormalizeInterrupted(snap)
	if err != nil {
		return db.ConversationSession{}, fmt.Errorf("session %s normalize transcript: %w", item.Meta.ID, err)
	}
	encodedTranscript, err := json.Marshal(normalized)
	if err != nil {
		return db.ConversationSession{}, fmt.Errorf("session %s encode transcript: %w", item.Meta.ID, err)
	}

	var compactCheckpoints []byte
	if len(bytes.TrimSpace(item.Checkpoints)) > 0 {
		if _, err := DecodeTimeline(item.Checkpoints); err != nil {
			return db.ConversationSession{}, fmt.Errorf("session %s checkpoints: %w", item.Meta.ID, err)
		}
		compactCheckpoints, err = compactJSON(item.Checkpoints)
		if err != nil {
			return db.ConversationSession{}, fmt.Errorf("session %s checkpoints compact: %w", item.Meta.ID, err)
		}
	}

	dir := strings.TrimSpace(targetDir)
	remapped := dir != ""
	if !remapped {
		dir = strings.TrimSpace(item.Meta.Directory)
	}
	if dir == "" {
		return db.ConversationSession{}, fmt.Errorf("session %s has no target directory (pass --directory to set one)", item.Meta.ID)
	}
	canonicalDir, err := db.CanonicalDirectory(dir)
	if err != nil {
		if !remapped {
			return db.ConversationSession{}, fmt.Errorf("session %s directory %q is unavailable: %w (pass --directory to remap)", item.Meta.ID, dir, err)
		}
		return db.ConversationSession{}, fmt.Errorf("target directory %q is unavailable: %w", dir, err)
	}

	preview := item.Meta.Preview
	if preview == "" {
		preview = previewFromTranscript(normalized)
	}

	return db.ConversationSession{
		ID:             item.Meta.ID,
		Directory:      canonicalDir,
		CreatedAt:      item.Meta.CreatedAt,
		UpdatedAt:      item.Meta.UpdatedAt,
		Version:        db.ConversationSessionVersion,
		History:        compactHistory,
		Transcript:     encodedTranscript,
		Checkpoints:    compactCheckpoints,
		Preview:        preview,
		Title:          item.Meta.Title,
		LeaseToken:     "",
		LeaseExpiresAt: nil,
	}, nil
}

// PrepareImportSubagentRows validates and normalizes decoded ArchiveSubagent
// entries for a session, binding them to finalSessionID for persistence.
func PrepareImportSubagentRows(item ArchiveSession, finalSessionID string) ([]db.SubagentSession, error) {
	if len(item.Subagents) == 0 {
		return nil, nil
	}
	rows := make([]db.SubagentSession, 0, len(item.Subagents))
	for _, sub := range item.Subagents {
		subID := strings.TrimSpace(sub.SubagentID)
		if subID == "" {
			return nil, fmt.Errorf("session %s subagent missing subagent_id", item.Meta.ID)
		}
		var snap transcript.Snapshot
		if err := json.Unmarshal(sub.Transcript, &snap); err != nil {
			return nil, fmt.Errorf("session %s subagent %s transcript: %w", item.Meta.ID, subID, err)
		}
		if err := snap.Validate(); err != nil {
			return nil, fmt.Errorf("session %s subagent %s transcript: %w", item.Meta.ID, subID, err)
		}
		normalized, err := transcript.NormalizeInterrupted(snap)
		if err != nil {
			return nil, fmt.Errorf("session %s subagent %s normalize transcript: %w", item.Meta.ID, subID, err)
		}
		encodedTranscript, err := json.Marshal(normalized)
		if err != nil {
			return nil, fmt.Errorf("session %s subagent %s encode transcript: %w", item.Meta.ID, subID, err)
		}
		var compactSetup []byte
		if len(bytes.TrimSpace(sub.Setup)) > 0 {
			compactSetup, err = compactJSON(sub.Setup)
			if err != nil {
				return nil, fmt.Errorf("session %s subagent %s setup compact: %w", item.Meta.ID, subID, err)
			}
		}
		status := strings.TrimSpace(sub.Status)
		if status == "" || status == "running" || status == "waiting_for_subagent" {
			status = "incomplete"
		}
		rows = append(rows, db.SubagentSession{
			SessionID:      finalSessionID,
			SubagentID:     subID,
			ParentID:       sub.ParentID,
			Name:           sub.Name,
			ProviderName:   sub.ProviderName,
			ModelID:        sub.ModelID,
			Status:         status,
			ExecutorID:     sub.ExecutorID,
			Background:     sub.Background,
			ElapsedSeconds: sub.ElapsedSeconds,
			Setup:          compactSetup,
			Transcript:     encodedTranscript,
			CreatedAt:      sub.CreatedAt,
			UpdatedAt:      sub.UpdatedAt,
		})
	}
	return rows, nil
}

func previewFromTranscript(snap transcript.Snapshot) string {
	for _, item := range snap.Items {
		if item.Kind == transcript.KindUserMessage {
			if len(item.Text) > 80 {
				return item.Text[:80]
			}
			return item.Text
		}
	}
	return "New conversation"
}

func validateArchiveSessionID(id string) error {
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, `/\`) {
		return fmt.Errorf("invalid session id %q", id)
	}
	return nil
}

func validateTarPath(name string) (string, error) {
	if name == "" {
		return "", errors.New("archive contains entry with empty path")
	}
	if strings.HasPrefix(name, "/") || strings.HasPrefix(name, `\`) || strings.Contains(name, `\`) {
		return "", fmt.Errorf("archive entry %q has unsafe path", name)
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == ".." {
			return "", fmt.Errorf("archive entry %q contains path traversal", name)
		}
	}
	clean := path.Clean(name)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", fmt.Errorf("archive entry %q has invalid path", name)
	}
	return clean, nil
}

func isRecognizedArchivePath(clean string) bool {
	if clean == "manifest.json" {
		return true
	}
	parts := strings.Split(clean, "/")
	if len(parts) == 3 && parts[0] == "sessions" && parts[1] != "" {
		switch parts[2] {
		case "meta.json", "history.json", "transcript.json", "checkpoints.json", "subagents.json":
			return true
		}
	}
	return false
}

func writeTarFile(tw *tar.Writer, name string, data []byte, modTime time.Time) error {
	hdr := &tar.Header{
		Typeflag: tar.TypeReg,
		Name:     name,
		Size:     int64(len(data)),
		Mode:     0o644,
		ModTime:  modTime,
		Format:   tar.FormatPAX,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return fmt.Errorf("write tar header %q: %w", name, err)
	}
	if _, err := tw.Write(data); err != nil {
		return fmt.Errorf("write tar body %q: %w", name, err)
	}
	return nil
}

func marshalPrettyJSON(v any) ([]byte, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

func formatOrRawJSON(raw []byte, validate func([]byte) error, allowRaw bool) ([]byte, error) {
	err := validate(raw)
	if err != nil {
		if allowRaw {
			return append([]byte(nil), raw...), err
		}
		return nil, err
	}
	var buf bytes.Buffer
	if indentErr := json.Indent(&buf, raw, "", "  "); indentErr != nil {
		if allowRaw {
			return append([]byte(nil), raw...), indentErr
		}
		return nil, indentErr
	}
	buf.WriteByte('\n')
	return buf.Bytes(), nil
}

func compactJSON(raw []byte) ([]byte, error) {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
