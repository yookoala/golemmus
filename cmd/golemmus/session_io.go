package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/wire"
)

// isTerminalWriter reports whether w is connected to an interactive terminal.
// Overridden in tests to exercise the binary-to-TTY guard.
var isTerminalWriter = defaultIsTerminalWriter

func defaultIsTerminalWriter(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) != 0
}

func newSessionExportCommand() *cobra.Command {
	var hubAddr string
	var offline bool
	var outputPath string
	var latest bool
	var directory string
	var all bool
	var noCheckpoints bool
	var raw bool

	cmd := &cobra.Command{
		Use:   "export [session-id...]",
		Short: "Export conversation sessions to a .tar.gz archive",
		RunE: func(cmd *cobra.Command, args []string) error {
			if hubAddr != "" && offline {
				return errors.New("--hub and --offline are mutually exclusive")
			}
			if err := validateExportSelection(args, latest, directory, all); err != nil {
				return err
			}

			toStdout := false
			switch outputPath {
			case "-":
				toStdout = true
			case "":
				if isTerminalWriter(cmd.OutOrStdout()) {
					return errors.New("refusing to write binary archive to terminal; specify -o <file.tar.gz> (or -o - to force stdout)")
				}
				toStdout = true
			}

			targetDir := directory
			if latest && targetDir == "" {
				cwd, err := os.Getwd()
				if err != nil {
					return fmt.Errorf("resolve working directory: %w", err)
				}
				targetDir = cwd
			}

			var res wire.SessionsExportResult
			var err error
			if offline {
				res, err = runOfflineSessionExport(args, latest, targetDir, all, !noCheckpoints, raw)
			} else {
				res, err = runHubSessionExport(cmd.Context(), hubAddr, wire.SessionsExportParams{
					SessionIDs:         args,
					Latest:             latest,
					Directory:          targetDir,
					All:                all,
					IncludeCheckpoints: !noCheckpoints,
					Raw:                raw,
				})
			}
			if err != nil {
				return err
			}

			statusOut := cmd.OutOrStdout()
			if toStdout {
				if _, err := cmd.OutOrStdout().Write(res.Archive); err != nil {
					return fmt.Errorf("write archive to stdout: %w", err)
				}
				statusOut = cmd.ErrOrStderr()
			} else {
				if err := writeFileAtomically(outputPath, res.Archive, 0o600); err != nil {
					return err
				}
			}

			for _, w := range res.Warnings {
				fmt.Fprintf(statusOut, "warning: %s\n", w)
			}
			if toStdout {
				fmt.Fprintf(statusOut, "Exported %d session(s).\n", res.Count)
			} else {
				fmt.Fprintf(statusOut, "Exported %d session(s) to %s.\n", res.Count, outputPath)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&hubAddr, "hub", "", "Connect to an existing hub daemon (unix socket path or host:port)")
	cmd.Flags().BoolVar(&offline, "offline", false, "Bypass hub and read directly from local SQLite database")
	cmd.Flags().StringVarP(&outputPath, "output", "o", "", "Output .tar.gz path ('-' for stdout)")
	cmd.Flags().BoolVar(&latest, "latest", false, "Export the most recently updated session in the target directory")
	cmd.Flags().StringVar(&directory, "directory", "", "Export sessions belonging to this directory")
	cmd.Flags().BoolVar(&all, "all", false, "Export all sessions across every directory")
	cmd.Flags().BoolVar(&noCheckpoints, "no-checkpoints", false, "Omit checkpoints.json from the archive")
	cmd.Flags().BoolVar(&raw, "raw", false, "Export sessions even if history/transcript/checkpoints fail validation")
	return cmd
}

func newSessionImportCommand() *cobra.Command {
	var hubAddr string
	var offline bool
	var directory string
	var onConflict string
	var dryRun bool

	cmd := &cobra.Command{
		Use:   "import <archive.tar.gz | ->",
		Short: "Import conversation sessions from a .tar.gz or .tar archive",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if hubAddr != "" && offline {
				return errors.New("--hub and --offline are mutually exclusive")
			}
			policy, err := parseImportConflictPolicy(onConflict)
			if err != nil {
				return err
			}

			archiveBytes, err := readArchiveInput(args[0], cmd.InOrStdin())
			if err != nil {
				return err
			}

			var res wire.SessionsImportResult
			if offline {
				res, err = runOfflineSessionImport(archiveBytes, directory, policy, dryRun)
			} else {
				res, err = runHubSessionImport(cmd.Context(), hubAddr, wire.SessionsImportParams{
					Archive:        archiveBytes,
					Directory:      directory,
					ConflictPolicy: string(policy),
					DryRun:         dryRun,
				})
			}
			if err != nil {
				return err
			}

			for _, rec := range res.Sessions {
				label := rec.Title
				if label == "" {
					label = rec.Preview
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\t%s\n", rec.Outcome, rec.FinalID, rec.Directory, label)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&hubAddr, "hub", "", "Connect to an existing hub daemon (unix socket path or host:port)")
	cmd.Flags().BoolVar(&offline, "offline", false, "Bypass hub and write directly to local SQLite database")
	cmd.Flags().StringVar(&directory, "directory", "", "Remap imported sessions to this existing directory")
	cmd.Flags().StringVar(&onConflict, "on-conflict", string(db.ImportConflictNewID), "Conflict policy: new-id, skip, or overwrite")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Validate and preview import outcomes without modifying the database")
	return cmd
}

func validateExportSelection(ids []string, latest bool, directory string, all bool) error {
	hasIDs := len(ids) > 0
	hasDir := directory != ""
	modes := 0
	if hasIDs {
		modes++
	}
	if latest {
		modes++
	}
	if all {
		modes++
	}
	if hasDir && !latest {
		modes++
	}
	if modes == 0 {
		return errors.New("specify session ID(s), --latest, --directory, or --all")
	}
	if modes > 1 || (hasIDs && hasDir) || (all && hasDir) {
		return errors.New("session IDs, --latest, --directory, and --all are mutually exclusive (only --latest may combine with --directory)")
	}
	return nil
}

func parseImportConflictPolicy(raw string) (db.ImportConflictPolicy, error) {
	policy := db.ImportConflictPolicy(strings.TrimSpace(raw))
	if policy == "" {
		return db.ImportConflictNewID, nil
	}
	switch policy {
	case db.ImportConflictNewID, db.ImportConflictSkip, db.ImportConflictOverwrite:
		return policy, nil
	default:
		return "", fmt.Errorf("invalid --on-conflict %q (expected new-id, skip, or overwrite)", raw)
	}
}

func openSessionIOHub(ctx context.Context, hubAddr string) (*hubTransport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("resolve working directory: %w", err)
	}
	logger := slog.Default()
	if hubAddr != "" {
		return connectHubTransport(ctx, logger, hubAddr, cwd)
	}
	return startPrivateHub(ctx, logger, cwd, "", "")
}

func runHubSessionExport(ctx context.Context, hubAddr string, params wire.SessionsExportParams) (wire.SessionsExportResult, error) {
	transport, err := openSessionIOHub(ctx, hubAddr)
	if err != nil {
		return wire.SessionsExportResult{}, err
	}
	defer transport.Close()
	return transport.client.SessionsExport(params)
}

func runHubSessionImport(ctx context.Context, hubAddr string, params wire.SessionsImportParams) (wire.SessionsImportResult, error) {
	transport, err := openSessionIOHub(ctx, hubAddr)
	if err != nil {
		return wire.SessionsImportResult{}, err
	}
	defer transport.Close()
	return transport.client.SessionsImport(params)
}

func runOfflineSessionExport(ids []string, latest bool, directory string, all bool, includeCheckpoints, raw bool) (wire.SessionsExportResult, error) {
	database, err := setupDb(slog.Default())
	if err != nil {
		return wire.SessionsExportResult{}, err
	}
	defer closeSQLDB(database)

	rows, err := selectOfflineExportRows(database, ids, latest, directory, all)
	if err != nil {
		return wire.SessionsExportResult{}, err
	}

	var buf bytes.Buffer
	res, err := session.WriteArchive(&buf, rows, session.ExportOptions{
		IncludeCheckpoints: includeCheckpoints,
		Raw:                raw,
	})
	if err != nil {
		return wire.SessionsExportResult{}, err
	}
	return wire.SessionsExportResult{
		Archive:  buf.Bytes(),
		Count:    res.Count,
		Warnings: res.Warnings,
	}, nil
}

func selectOfflineExportRows(database *db.DB, ids []string, latest bool, directory string, all bool) ([]db.ConversationSession, error) {
	switch {
	case len(ids) > 0:
		seen := make(map[string]struct{}, len(ids))
		rows := make([]db.ConversationSession, 0, len(ids))
		for _, id := range ids {
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			row, err := database.GetConversationSession(id, "")
			if err != nil {
				return nil, fmt.Errorf("session %s: %w", id, err)
			}
			rows = append(rows, row)
		}
		return rows, nil
	case latest:
		listed, err := database.ListConversationSessions(directory)
		if err != nil {
			return nil, err
		}
		if len(listed) == 0 {
			return nil, fmt.Errorf("no sessions found in %q", directory)
		}
		return listed[:1], nil
	case directory != "":
		listed, err := database.ListConversationSessions(directory)
		if err != nil {
			return nil, err
		}
		if len(listed) == 0 {
			return nil, fmt.Errorf("no sessions found in %q", directory)
		}
		return listed, nil
	default: // all
		listed, err := database.ListConversationSessions("")
		if err != nil {
			return nil, err
		}
		if len(listed) == 0 {
			return nil, errors.New("no sessions found")
		}
		return listed, nil
	}
}

func runOfflineSessionImport(archiveBytes []byte, directory string, policy db.ImportConflictPolicy, dryRun bool) (wire.SessionsImportResult, error) {
	decoded, err := session.ReadArchive(bytes.NewReader(archiveBytes))
	if err != nil {
		return wire.SessionsImportResult{}, err
	}
	prepared := make([]db.ConversationSession, 0, len(decoded.Sessions))
	for _, item := range decoded.Sessions {
		row, err := session.PrepareImportRow(item, directory)
		if err != nil {
			return wire.SessionsImportResult{}, err
		}
		prepared = append(prepared, row)
	}

	database, err := setupDb(slog.Default())
	if err != nil {
		return wire.SessionsImportResult{}, err
	}
	defer closeSQLDB(database)

	if dryRun {
		now := time.Now()
		records := make([]wire.ImportedSessionRecord, 0, len(prepared))
		for _, row := range prepared {
			existing, err := database.GetConversationSession(row.ID, "")
			if errors.Is(err, db.ErrSessionNotFound) {
				records = append(records, wire.ImportedSessionRecord{
					OriginalID: row.ID,
					FinalID:    row.ID,
					Directory:  row.Directory,
					Title:      row.Title,
					Preview:    row.Preview,
					Outcome:    string(db.ImportOutcomeCreated),
				})
				continue
			}
			if err != nil {
				return wire.SessionsImportResult{}, err
			}
			switch policy {
			case db.ImportConflictSkip:
				records = append(records, wire.ImportedSessionRecord{
					OriginalID: row.ID,
					FinalID:    existing.ID,
					Directory:  existing.Directory,
					Title:      existing.Title,
					Preview:    existing.Preview,
					Outcome:    string(db.ImportOutcomeSkipped),
				})
			case db.ImportConflictNewID:
				records = append(records, wire.ImportedSessionRecord{
					OriginalID: row.ID,
					FinalID:    "<new-id>",
					Directory:  row.Directory,
					Title:      row.Title,
					Preview:    row.Preview,
					Outcome:    string(db.ImportOutcomeCreatedNew),
				})
			case db.ImportConflictOverwrite:
				if existing.LeaseToken != "" && existing.LeaseExpiresAt != nil && existing.LeaseExpiresAt.After(now) {
					return wire.SessionsImportResult{}, fmt.Errorf("session %s: %w", row.ID, db.ErrSessionLeased)
				}
				records = append(records, wire.ImportedSessionRecord{
					OriginalID: row.ID,
					FinalID:    row.ID,
					Directory:  row.Directory,
					Title:      row.Title,
					Preview:    row.Preview,
					Outcome:    string(db.ImportOutcomeOverwritten),
				})
			}
		}
		return wire.SessionsImportResult{Sessions: records, DryRun: true}, nil
	}

	records := make([]wire.ImportedSessionRecord, 0, len(prepared))
	for _, row := range prepared {
		stored, outcome, err := database.ImportConversationSession(row, policy)
		if err != nil {
			return wire.SessionsImportResult{}, err
		}
		records = append(records, wire.ImportedSessionRecord{
			OriginalID: row.ID,
			FinalID:    stored.ID,
			Directory:  stored.Directory,
			Title:      stored.Title,
			Preview:    stored.Preview,
			Outcome:    string(outcome),
		})
	}
	return wire.SessionsImportResult{Sessions: records}, nil
}

func readArchiveInput(source string, stdin io.Reader) ([]byte, error) {
	if source == "-" {
		data, err := io.ReadAll(stdin)
		if err != nil {
			return nil, fmt.Errorf("read archive from stdin: %w", err)
		}
		return data, nil
	}
	data, err := os.ReadFile(source)
	if err != nil {
		return nil, fmt.Errorf("read archive %q: %w", source, err)
	}
	return data, nil
}

func writeFileAtomically(target string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".golemmus-export-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp output file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp output file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp output file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp output file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp output file: %w", err)
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return fmt.Errorf("rename output file %q: %w", target, err)
	}
	cleanup = false
	return nil
}

func closeSQLDB(database *db.DB) {
	if database == nil || database.DB == nil {
		return
	}
	if sqlDB, err := database.DB.DB(); err == nil && sqlDB != nil {
		_ = sqlDB.Close()
	}
}
