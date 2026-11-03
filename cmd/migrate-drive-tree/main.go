// Command migrate-drive-tree performs the offline, one-shot conversion from
// personal-drive node history to immutable whole-tree snapshots.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/maintenance/drivetree"
	"hsoj/internal/storage"
	"hsoj/internal/store"
)

const timestampPrecisionNote = "Legacy rows had no request or operation identifiers. Rows with equal database timestamps are grouped; exact cross-file batch boundaries cannot be recovered when timestamps differ or are shared by unrelated writes."

type driveResult struct {
	DriveID                   string    `json:"driveId"`
	OwnerID                   string    `json:"ownerId"`
	Status                    string    `json:"status"`
	RevisionCount             int       `json:"revisionCount,omitempty"`
	CurrentFiles              int       `json:"currentFiles,omitempty"`
	DeletedObjectsToNormalize int       `json:"deletedObjectsToNormalize,omitempty"`
	FirstEvent                time.Time `json:"firstEvent,omitempty"`
	LastEvent                 time.Time `json:"lastEvent,omitempty"`
}

type report struct {
	ReadOnly                  bool          `json:"readOnly"`
	Applied                   bool          `json:"applied"`
	TimestampPrecision        string        `json:"timestampPrecision"`
	Drives                    []driveResult `json:"drives"`
	ConvertedDrives           int           `json:"convertedDrives"`
	SkippedCanonical          int           `json:"skippedCanonical"`
	Snapshots                 int           `json:"snapshots"`
	CurrentFiles              int           `json:"currentFiles"`
	DeletedObjectsToNormalize int           `json:"deletedObjectsToNormalize"`
	DeletedObjectsNormalized  int           `json:"deletedObjectsNormalized"`
	Blockers                  []string      `json:"blockers,omitempty"`
}

type sqlQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type legacyDrive struct {
	Drive      drivetree.Drive
	Nodes      []drivetree.Node
	NodeEvents []drivetree.NodeEvent
	Versions   []drivetree.FileVersion
	Files      map[string]drivetree.File
	Actors     map[string]bool
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "drive tree migration stopped:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("migrate-drive-tree", flag.ContinueOnError)
	apply := flags.Bool("apply", false, "write converted snapshots; default is read-only preflight")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	dsn := strings.TrimSpace(os.Getenv("MAINTENANCE_DATABASE_URL"))
	if dsn == "" {
		return errors.New("set MAINTENANCE_DATABASE_URL; the command has no configuration or CLI credential fallback")
	}
	database, err := store.Open(dsn)
	if err != nil {
		return errors.New("maintenance database is unavailable")
	}
	defer database.DB.Close()

	result := report{ReadOnly: !*apply, TimestampPrecision: timestampPrecisionNote, Drives: []driveResult{}}
	mode := &sql.TxOptions{Isolation: sql.LevelSerializable, ReadOnly: !*apply}
	tx, err := database.DB.BeginTx(ctx, mode)
	if err != nil {
		return fmt.Errorf("begin migration transaction: %w", err)
	}
	defer tx.Rollback()
	if err := requireCanonicalSchema(ctx, tx); err != nil {
		return err
	}
	drives, err := loadDrives(ctx, tx, *apply)
	if err != nil {
		return err
	}
	plans := make([]drivetree.Report, 0, len(drives))
	for _, drive := range drives {
		if drive.TreeFormatVersion == 1 {
			converted, err := verifyCanonicalDrive(ctx, tx, drive)
			if err != nil {
				result.Blockers = append(result.Blockers, fmt.Sprintf("drive %s: %v", drive.ID, err))
				writeReport(result)
				return fmt.Errorf("canonical history verification failed for drive %s: %w", drive.ID, err)
			}
			status := "canonical-history-verified"
			if drive.RevisionNo == 0 {
				status = "new-empty-drive"
			}
			if converted {
				status = "converted-history-verified"
			}
			result.SkippedCanonical++
			result.Drives = append(result.Drives, driveResult{DriveID: drive.ID, OwnerID: drive.OwnerID, Status: status})
			continue
		}
		var operationCount int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM storage.drive_operations WHERE drive_id=$1`, drive.ID).Scan(&operationCount); err != nil {
			return fmt.Errorf("read existing drive history: %w", err)
		}
		if operationCount != 0 {
			return fmt.Errorf("drive %s is format 0 but already has canonical operations; refusing to overwrite its head", drive.ID)
		}
		legacy, err := loadLegacyDrive(ctx, tx, drive, *apply)
		if err != nil {
			result.Blockers = append(result.Blockers, fmt.Sprintf("drive %s: %v", drive.ID, err))
			writeReport(result)
			return fmt.Errorf("legacy preflight failed for drive %s: %w", drive.ID, err)
		}
		built, err := drivetree.Build(legacy.Drive, legacy.Nodes, legacy.NodeEvents, legacy.Versions, legacy.Files, legacy.Actors)
		if err != nil {
			result.Blockers = append(result.Blockers, fmt.Sprintf("drive %s: %v", drive.ID, err))
			writeReport(result)
			return fmt.Errorf("legacy preflight failed for drive %s: %w", drive.ID, err)
		}
		plans = append(plans, built)
		entry := driveResult{DriveID: built.DriveID, OwnerID: built.OwnerID, Status: "ready", RevisionCount: len(built.Snapshots), CurrentFiles: built.CurrentFiles, DeletedObjectsToNormalize: len(built.DeletedFileIDs)}
		if len(built.Snapshots) > 0 {
			entry.FirstEvent, entry.LastEvent = built.Snapshots[0].At, built.Snapshots[len(built.Snapshots)-1].At
		}
		result.Drives = append(result.Drives, entry)
		result.ConvertedDrives++
		result.Snapshots += len(built.Snapshots)
		result.CurrentFiles += built.CurrentFiles
		result.DeletedObjectsToNormalize += len(built.DeletedFileIDs)
	}
	if *apply {
		for _, plan := range plans {
			if err := persistPlan(ctx, tx, plan); err != nil {
				return fmt.Errorf("persist drive %s: %w", plan.DriveID, err)
			}
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit conversion: %w", err)
		}
		result.ReadOnly = false
		result.Applied = true
		result.DeletedObjectsNormalized = result.DeletedObjectsToNormalize
	} else if err := tx.Commit(); err != nil {
		return fmt.Errorf("finish read-only preflight: %w", err)
	}
	writeReport(result)
	return nil
}

type canonicalOperation struct {
	Revision    int64
	ID          string
	RequestHash string
	Reason      string
}

// verifyCanonicalDrive validates the entire operation head. For a converted
// legacy drive, it also reconstructs and compares the immutable conversion
// prefix against the still-retained legacy source evidence.
func verifyCanonicalDrive(ctx context.Context, q sqlQuerier, drive drivetree.Drive) (bool, error) {
	var count, minimum, maximum int64
	if err := q.QueryRowContext(ctx, `SELECT count(*),COALESCE(min(revision_no),0),COALESCE(max(revision_no),0) FROM storage.drive_operations WHERE drive_id=$1`, drive.ID).Scan(&count, &minimum, &maximum); err != nil {
		return false, err
	}
	if count != drive.RevisionNo || drive.RevisionNo == 0 && count != 0 || drive.RevisionNo > 0 && (minimum != 1 || maximum != drive.RevisionNo) {
		return false, errors.New("canonical operation history is not contiguous with the drive head")
	}
	if drive.RevisionNo == 0 {
		return false, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT revision_no,id::text,request_hash,reason FROM storage.drive_operations WHERE drive_id=$1 ORDER BY revision_no`, drive.ID)
	if err != nil {
		return false, err
	}
	operations := make([]canonicalOperation, 0, count)
	for rows.Next() {
		var operation canonicalOperation
		if err := rows.Scan(&operation.Revision, &operation.ID, &operation.RequestHash, &operation.Reason); err != nil {
			rows.Close()
			return false, err
		}
		operations = append(operations, operation)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, err
	}
	rows.Close()
	if len(operations) == 0 || operations[0].Reason != drivetree.ConversionReason {
		return false, nil
	}
	var prefix []canonicalOperation
	for _, operation := range operations {
		if operation.Revision != int64(len(prefix)+1) || operation.Reason != drivetree.ConversionReason {
			break
		}
		prefix = append(prefix, operation)
	}
	legacy, err := loadLegacyDrive(ctx, q, drive, false)
	if err != nil {
		return true, fmt.Errorf("cannot verify retained legacy source evidence: %w", err)
	}
	legacy.Drive.TreeFormatVersion = 0
	legacy.Drive.RevisionNo = 0
	expected, err := drivetree.Build(legacy.Drive, legacy.Nodes, legacy.NodeEvents, legacy.Versions, legacy.Files, legacy.Actors)
	if err != nil {
		return true, fmt.Errorf("legacy source no longer matches conversion: %w", err)
	}
	if len(expected.Snapshots) != len(prefix) {
		return true, errors.New("legacy source history changed after conversion; refusing to skip new or missing events")
	}
	for i, snapshot := range expected.Snapshots {
		operation := prefix[i]
		if operation.Revision != snapshot.Revision || !strings.EqualFold(operation.ID, snapshot.OperationID.String()) || operation.RequestHash != snapshot.RequestHash {
			return true, fmt.Errorf("legacy source differs from converted snapshot %d", snapshot.Revision)
		}
	}
	return true, nil
}

func requireCanonicalSchema(ctx context.Context, q sqlQuerier) error {
	checks := []string{
		`SELECT tree_format_version FROM storage.drives LIMIT 0`,
		`SELECT id,drive_id,revision_no,action,actor_id,request_hash FROM storage.drive_operations LIMIT 0`,
		`SELECT operation_id,entry_id,path,file_id FROM storage.drive_operation_entries LIMIT 0`,
	}
	for _, query := range checks {
		rows, err := q.QueryContext(ctx, query)
		if err != nil {
			return errors.New("canonical drive schema is not ready; apply the owner-only db/migrations/file-manager.sql first")
		}
		rows.Close()
	}
	return nil
}

func loadDrives(ctx context.Context, q sqlQuerier, lock bool) ([]drivetree.Drive, error) {
	query := `SELECT id::text,owner_id::text,created_at,revision_no,tree_format_version FROM storage.drives ORDER BY id`
	if lock {
		query += ` FOR UPDATE`
	}
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var drives []drivetree.Drive
	for rows.Next() {
		var drive drivetree.Drive
		if err := rows.Scan(&drive.ID, &drive.OwnerID, &drive.CreatedAt, &drive.RevisionNo, &drive.TreeFormatVersion); err != nil {
			return nil, err
		}
		drives = append(drives, drive)
	}
	return drives, rows.Err()
}

func loadLegacyDrive(ctx context.Context, q sqlQuerier, drive drivetree.Drive, lockFiles bool) (legacyDrive, error) {
	loaded := legacyDrive{Drive: drive, Files: map[string]drivetree.File{}, Actors: map[string]bool{}}
	actorRows, err := q.QueryContext(ctx, `SELECT id::text FROM auth.users`)
	if err != nil {
		return loaded, err
	}
	for actorRows.Next() {
		var id string
		if err := actorRows.Scan(&id); err != nil {
			actorRows.Close()
			return loaded, err
		}
		loaded.Actors[strings.ToLower(id)] = true
	}
	err = actorRows.Err()
	actorRows.Close()
	if err != nil {
		return loaded, err
	}

	nodeRows, err := q.QueryContext(ctx, `SELECT id::text,drive_id::text,file_id::text,name,deleted_at,updated_at FROM storage.drive_nodes WHERE drive_id=$1 ORDER BY id`, drive.ID)
	if err != nil {
		return loaded, err
	}
	for nodeRows.Next() {
		var node drivetree.Node
		var deleted sql.NullTime
		if err := nodeRows.Scan(&node.ID, &node.DriveID, &node.FileID, &node.Name, &deleted, &node.UpdatedAt); err != nil {
			nodeRows.Close()
			return loaded, err
		}
		if deleted.Valid {
			value := deleted.Time
			node.DeletedAt = &value
		}
		loaded.Nodes = append(loaded.Nodes, node)
	}
	err = nodeRows.Err()
	nodeRows.Close()
	if err != nil {
		return loaded, err
	}

	type nodeHistoryData struct {
		ID        string     `json:"id"`
		DriveID   string     `json:"drive_id"`
		FileID    string     `json:"file_id"`
		Name      string     `json:"name"`
		DeletedAt *time.Time `json:"deleted_at"`
		UpdatedAt time.Time  `json:"updated_at"`
	}
	historyRows, err := q.QueryContext(ctx, `SELECT revision,node_id::text,occurred_at,data FROM storage.node_history WHERE node_id IN (SELECT id FROM storage.drive_nodes WHERE drive_id=$1) ORDER BY revision`, drive.ID)
	if err != nil {
		return loaded, err
	}
	nodeIDs := map[string]bool{}
	fileIDs := map[string]bool{}
	for historyRows.Next() {
		var event drivetree.NodeEvent
		var nodeID string
		var triggerAt time.Time
		var raw []byte
		if err := historyRows.Scan(&event.Revision, &nodeID, &triggerAt, &raw); err != nil {
			historyRows.Close()
			return loaded, err
		}
		var data nodeHistoryData
		if err := json.Unmarshal(raw, &data); err != nil {
			historyRows.Close()
			return loaded, fmt.Errorf("invalid node_history JSON for %s", nodeID)
		}
		if !strings.EqualFold(nodeID, data.ID) {
			historyRows.Close()
			return loaded, fmt.Errorf("node_history identity mismatch for %s", nodeID)
		}
		event.Node = drivetree.Node{ID: data.ID, DriveID: data.DriveID, FileID: data.FileID, Name: data.Name, DeletedAt: data.DeletedAt, UpdatedAt: data.UpdatedAt}
		event.OccurredAt = data.UpdatedAt
		if event.OccurredAt.IsZero() {
			event.OccurredAt = triggerAt
		}
		loaded.NodeEvents = append(loaded.NodeEvents, event)
		nodeIDs[data.ID] = true
		fileIDs[data.FileID] = true
	}
	err = historyRows.Err()
	historyRows.Close()
	if err != nil {
		return loaded, err
	}
	for _, node := range loaded.Nodes {
		nodeIDs[node.ID] = true
		fileIDs[node.FileID] = true
	}

	versionsRows, err := queryVersions(ctx, q, nodeIDs)
	if err != nil {
		return loaded, err
	}
	registryIDs := map[string]bool{}
	for _, version := range versionsRows {
		loaded.Versions = append(loaded.Versions, version)
		registryIDs[version.RegistryFileID] = true
	}
	allIDs := map[string]bool{}
	for id := range fileIDs {
		allIDs[id] = true
	}
	for id := range registryIDs {
		allIDs[id] = true
	}
	if err := loadFiles(ctx, q, allIDs, loaded.Files, lockFiles); err != nil {
		return loaded, err
	}
	return loaded, nil
}

func queryVersions(ctx context.Context, q sqlQuerier, logicalIDs map[string]bool) ([]drivetree.FileVersion, error) {
	ids := sortedKeys(logicalIDs)
	if len(ids) == 0 {
		return nil, nil
	}
	query, args := inQuery(`SELECT id::text,file_id::text,registry_file_id::text,version_no,object_key,COALESCE(checksum,''),size_bytes,COALESCE(created_by::text,''),created_at FROM storage.file_versions WHERE file_id IN (`, ids)
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var versions []drivetree.FileVersion
	for rows.Next() {
		var version drivetree.FileVersion
		if err := rows.Scan(&version.ID, &version.FileID, &version.RegistryFileID, &version.VersionNo, &version.ObjectKey, &version.Checksum, &version.Size, &version.CreatedBy, &version.CreatedAt); err != nil {
			return nil, err
		}
		versions = append(versions, version)
	}
	return versions, rows.Err()
}

func loadFiles(ctx context.Context, q sqlQuerier, ids map[string]bool, out map[string]drivetree.File, lock bool) error {
	keys := sortedKeys(ids)
	if len(keys) == 0 {
		return nil
	}
	query, args := inQuery(`SELECT id::text,COALESCE(owner_id::text,''),category,object_key,content_type,size_bytes,COALESCE(checksum_sha256,''),COALESCE(created_by::text,''),created_at,deleted_at IS NOT NULL FROM storage.files WHERE id IN (`, keys)
	if lock {
		query += ` FOR UPDATE`
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var file drivetree.File
		if err := rows.Scan(&file.ID, &file.OwnerID, &file.Category, &file.ObjectKey, &file.ContentType, &file.Size, &file.Checksum, &file.CreatedBy, &file.CreatedAt, &file.Deleted); err != nil {
			return err
		}
		out[strings.ToLower(file.ID)] = file
	}
	return rows.Err()
}

func inQuery(prefix string, ids []string) (string, []any) {
	args := make([]any, len(ids))
	placeholders := make([]string, len(ids))
	for i, id := range ids {
		args[i] = id
		placeholders[i] = fmt.Sprintf("$%d", i+1)
	}
	return prefix + strings.Join(placeholders, ",") + `)`, args
}

func sortedKeys(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func persistPlan(ctx context.Context, tx *sql.Tx, plan drivetree.Report) error {
	for _, id := range plan.DeletedFileIDs {
		result, err := tx.ExecContext(ctx, `UPDATE storage.files SET deleted_at=NULL WHERE id=$1 AND owner_id=$2 AND category='userdata' AND deleted_at IS NOT NULL`, id, plan.OwnerID)
		if err != nil {
			return fmt.Errorf("normalize legacy deleted object %s: %w", id, err)
		}
		changed, err := result.RowsAffected()
		if err != nil || changed != 1 {
			return fmt.Errorf("legacy deleted object %s changed during conversion", id)
		}
	}
	for _, snapshot := range plan.Snapshots {
		changes, err := json.Marshal(snapshot.Changes)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO storage.drive_operations(id,drive_id,revision_no,action,actor_id,reason,request_hash,change_count,file_count,changes,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, snapshot.OperationID, plan.DriveID, snapshot.Revision, snapshot.Action, snapshot.ActorID, drivetree.ConversionReason, snapshot.RequestHash, len(snapshot.Changes), snapshot.FileCount, changes, snapshot.At); err != nil {
			return err
		}
		if err := insertEntries(ctx, tx, snapshot.OperationID, snapshot.Entries); err != nil {
			return err
		}
	}
	finalRevision := int64(len(plan.Snapshots))
	result, err := tx.ExecContext(ctx, `UPDATE storage.drives SET revision_no=$2,tree_format_version=1 WHERE id=$1 AND tree_format_version=0 AND revision_no=0`, plan.DriveID, finalRevision)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed != 1 {
		return fmt.Errorf("drive head changed during conversion")
	}
	return nil
}

func insertEntries(ctx context.Context, tx *sql.Tx, operation uuid.UUID, entries []storage.TreeEntry) error {
	for start := 0; start < len(entries); start += 100 {
		end := start + 100
		if end > len(entries) {
			end = len(entries)
		}
		values := make([]string, 0, end-start)
		args := make([]any, 0, (end-start)*11)
		for i, entry := range entries[start:end] {
			base := i*11 + 1
			values = append(values, fmt.Sprintf("($%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d)", base, base+1, base+2, base+3, base+4, base+5, base+6, base+7, base+8, base+9, base+10))
			var fileID any
			if entry.Kind == storage.TreeFile {
				fileID = entry.FileID
			}
			args = append(args, operation, entry.ID, entry.Path, entry.Name, string(entry.Kind), fileID, entry.Size, entry.CreatedAt, entry.ContentType, entry.Checksum, entry.Implicit)
		}
		query := `INSERT INTO storage.drive_operation_entries(operation_id,entry_id,path,name,kind,file_id,size_bytes,created_at,content_type,checksum,implicit) VALUES ` + strings.Join(values, ",")
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return err
		}
	}
	return nil
}

func writeReport(value report) {
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	_ = encoder.Encode(value)
}
