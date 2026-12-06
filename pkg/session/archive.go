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
	Raw            bool      `json:"raw"`
	Warnings       []string  `json:"warnings"`
}

type ExportOptions struct {
	IncludeCheckpoints bool
	Raw                bool
	AppVersion         string
	Now                func() time.Time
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
	hasCheckpts   bool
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
		if item.raw {
			anyRaw = true
		}
	}

	optionalFeatures := []string{}
	if anyCheckpoints {
		optionalFeatures = append(optionalFeatures, "checkpoints")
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

	meta := ArchiveSessionMeta{
		ID:             s.ID,
		Directory:      s.Directory,
		Title:          s.Title,
		Preview:        s.Preview,
		CreatedAt:      s.CreatedAt.UTC(),
		UpdatedAt:      s.UpdatedAt.UTC(),
		SessionVersion: s.Version,
		HasCheckpoints: hasCheckpoints,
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
		hasCheckpts:  hasCheckpoints,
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

		decodedSessions = append(decodedSessions, ArchiveSession{
			Meta:        meta,
			History:     historyData,
			Transcript:  transcriptData,
			Checkpoints: checkpointsData,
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
		case "meta.json", "history.json", "transcript.json", "checkpoints.json":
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
