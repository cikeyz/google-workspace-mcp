package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

// BuildRevalidator captures the read-only state needed to reject a staged
// write when its target changed before commit. It intentionally uses the
// local REST handlers so hosted tool availability cannot weaken the safety
// gate.
func (d *Dispatcher) BuildRevalidator(ctx context.Context, tool string, args map[string]any) (func(context.Context) error, []string, error) {
	return d.buildRevalidator(ctx, tool, args, false)
}

// BuildRehydratedRevalidator rebuilds a revalidator after daemon restart using
// only the stage-time baselines persisted in args. It fails closed when a
// required stage-time baseline is missing rather than capturing current state.
func (d *Dispatcher) BuildRehydratedRevalidator(ctx context.Context, tool string, args map[string]any) (func(context.Context) error, []string, error) {
	return d.buildRevalidator(ctx, tool, args, true)
}

func (d *Dispatcher) buildRevalidator(ctx context.Context, tool string, args map[string]any, rehydrating bool) (func(context.Context) error, []string, error) {
	if d == nil || d.API == nil {
		return nil, nil, nil
	}
	if strings.HasPrefix(tool, "google_drive_") {
		if path := driveSourcePath(args); path != "" && (tool == "google_drive_upload" || tool == "google_drive_replace_content") {
			return d.buildUploadRevalidator(ctx, args, path, rehydrating)
		}
		fileID := stringArg(args, "file_id", "")
		if tool == "google_drive_share" && fileID != "" {
			var target resourceSnapshot
			var permissions resourceSnapshot
			if rehydrating {
				fileHash := strings.TrimSpace(stringArg(args, "__staged_file_snapshot_hash", ""))
				permHash := strings.TrimSpace(stringArg(args, "__staged_permissions_snapshot_hash", ""))
				if fileHash == "" || permHash == "" {
					return nil, nil, errors.New("revalidation baseline missing after restart; stage the write again")
				}
				target = resourceSnapshot{ContentHash: fileHash}
				permissions = resourceSnapshot{ContentHash: permHash}
			} else {
				var err error
				target, err = d.captureSnapshot(ctx, "google_drive_get", map[string]any{"file_id": fileID, "full": false})
				if err != nil {
					return nil, nil, fmt.Errorf("capture Drive target state: %w", err)
				}
				permissions, err = d.captureSnapshot(ctx, "google_drive_permissions", map[string]any{"file_id": fileID})
				if err != nil {
					return nil, nil, fmt.Errorf("capture Drive permissions state: %w", err)
				}
				args["__staged_file_snapshot_hash"] = target.ContentHash
				args["__staged_permissions_snapshot_hash"] = permissions.ContentHash
			}
			return func(revalidateCtx context.Context) error {
				if err := d.verifySnapshotHash(revalidateCtx, "google_drive_get", map[string]any{"file_id": fileID, "full": false}, target); err != nil {
					return err
				}
				return d.verifySnapshotHash(revalidateCtx, "google_drive_permissions", map[string]any{"file_id": fileID}, permissions)
			}, []string{"Drive target and permissions unchanged"}, nil
		}
		if fileID != "" {
			var snapshot resourceSnapshot
			if rehydrating {
				fileHash := strings.TrimSpace(stringArg(args, "__staged_file_snapshot_hash", ""))
				if fileHash == "" {
					return nil, nil, errors.New("revalidation baseline missing after restart; stage the write again")
				}
				snapshot = resourceSnapshot{ContentHash: fileHash}
			} else {
				var err error
				snapshot, err = d.captureSnapshot(ctx, "google_drive_get", map[string]any{"file_id": fileID, "full": false})
				if err != nil {
					return nil, nil, fmt.Errorf("capture Drive state: %w", err)
				}
				args["__staged_file_snapshot_hash"] = snapshot.ContentHash
			}
			return func(revalidateCtx context.Context) error {
				return d.verifySnapshotHash(revalidateCtx, "google_drive_get", map[string]any{"file_id": fileID, "full": false}, snapshot)
			}, []string{"Drive file version, modified time, parents, and MIME type unchanged"}, nil
		}
		if parent := stringArg(args, "parent_folder_id", ""); parent != "" {
			var snapshot resourceSnapshot
			if rehydrating {
				parentHash := strings.TrimSpace(stringArg(args, "__staged_parent_snapshot_hash", ""))
				if parentHash == "" {
					return nil, nil, errors.New("revalidation baseline missing after restart; stage the write again")
				}
				snapshot = resourceSnapshot{ContentHash: parentHash}
			} else {
				var err error
				snapshot, err = d.captureSnapshot(ctx, "google_drive_get", map[string]any{"file_id": parent, "full": false})
				if err != nil {
					return nil, nil, fmt.Errorf("capture Drive parent state: %w", err)
				}
				args["__staged_parent_snapshot_hash"] = snapshot.ContentHash
			}
			return func(revalidateCtx context.Context) error {
				return d.verifySnapshotHash(revalidateCtx, "google_drive_get", map[string]any{"file_id": parent, "full": false}, snapshot)
			}, []string{"Drive destination folder unchanged"}, nil
		}
	}

	getter, getterArgs, fields := revalidationGetter(tool, args)
	if getter == "" {
		return nil, nil, nil
	}
	var snapshot resourceSnapshot
	if rehydrating {
		snapHash := strings.TrimSpace(stringArg(args, "__staged_snapshot_hash", ""))
		if snapHash == "" {
			return nil, nil, errors.New("revalidation baseline missing after restart; stage the write again")
		}
		snapshot = resourceSnapshot{ContentHash: snapHash}
	} else {
		var err error
		snapshot, err = d.captureSnapshot(ctx, getter, getterArgs)
		if err != nil {
			return nil, nil, fmt.Errorf("capture %s state: %w", getter, err)
		}
		args["__staged_snapshot_hash"] = snapshot.ContentHash
	}
	return func(revalidateCtx context.Context) error {
		return d.verifySnapshotHash(revalidateCtx, getter, getterArgs, snapshot)
	}, fields, nil
}

func revalidationGetter(tool string, args map[string]any) (string, map[string]any, []string) {
	switch {
	case (tool == "google_sheets_update" || tool == "google_sheets_append") && stringArg(args, "spreadsheet_id", "") != "":
		return "google_sheets_read", map[string]any{"spreadsheet_id": args["spreadsheet_id"], "range_": stringArg(args, "range_", stringArg(args, "range", ""))}, []string{"Spreadsheet range values unchanged"}
	case tool == "google_sheets_insert_dimension" && stringArg(args, "spreadsheet_id", "") != "":
		return "google_sheets_metadata", map[string]any{"spreadsheet_id": args["spreadsheet_id"]}, []string{"Spreadsheet metadata unchanged"}
	case tool == "google_slides_update" && stringArg(args, "presentation_id", "") != "":
		return "google_slides_get", map[string]any{"presentation_id": args["presentation_id"]}, []string{"Presentation unchanged"}
	case tool == "google_drive_share" && stringArg(args, "file_id", "") != "":
		return "google_drive_permissions", map[string]any{"file_id": args["file_id"]}, []string{"Drive permissions unchanged"}
	case strings.HasPrefix(tool, "google_calendar_") && stringArg(args, "event_id", "") != "":
		return "google_calendar_get", map[string]any{"calendar_id": stringArg(args, "calendar_id", "primary"), "event_id": args["event_id"]}, []string{"Calendar event etag and update time unchanged"}
	case strings.HasPrefix(tool, "google_tasks_") && stringArg(args, "task_id", "") != "":
		return "google_tasks_get", map[string]any{"tasklist_id": args["tasklist_id"], "task_id": args["task_id"]}, []string{"Task etag and update time unchanged"}
	case strings.HasPrefix(tool, "google_gmail_") && stringArg(args, "message_id", "") != "":
		return "google_gmail_get", map[string]any{"message_id": args["message_id"]}, []string{"Gmail message history and labels unchanged"}
	case strings.HasPrefix(tool, "google_docs_") && stringArg(args, "document_id", "") != "":
		return "google_docs_read", map[string]any{"document_id": args["document_id"]}, []string{"Google Docs revision unchanged"}
	default:
		return "", nil, nil
	}
}

type resourceSnapshot struct {
	ID          string
	Version     string
	Modified    string
	Updated     string
	ETag        string
	HistoryID   string
	RevisionID  string
	MIMEType    string
	Parents     []string
	LabelIDs    []string
	ContentHash string
}

func (d *Dispatcher) captureSnapshot(ctx context.Context, getter string, args map[string]any) (resourceSnapshot, error) {
	value, err := d.callLocal(ctx, getter, args)
	if err != nil {
		return resourceSnapshot{}, err
	}
	object, ok := value.(map[string]any)
	if !ok {
		return resourceSnapshot{}, errors.New("read returned a non-object resource")
	}
	return snapshotFrom(getter, object), nil
}

func (d *Dispatcher) verifySnapshot(ctx context.Context, getter string, args map[string]any, expected resourceSnapshot) error {
	actual, err := d.captureSnapshot(ctx, getter, args)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(expected, actual) {
		return errors.New("target changed since staging; inspect it and stage the write again")
	}
	return nil
}

func snapshotFrom(getter string, object map[string]any) resourceSnapshot {
	data, _ := json.Marshal(snapshotDigestInput(getter, object))
	digest := sha256.Sum256(data)
	return resourceSnapshot{
		ID:          stringArg(object, "id", stringArg(object, "resourceName", "")),
		Version:     stringValue(object["version"]),
		Modified:    stringArg(object, "modifiedTime", ""),
		Updated:     stringArg(object, "updated", ""),
		ETag:        stringArg(object, "etag", ""),
		HistoryID:   stringArg(object, "historyId", ""),
		RevisionID:  stringArg(object, "revisionId", ""),
		MIMEType:    stringArg(object, "mimeType", ""),
		Parents:     stringSlice(object["parents"]),
		LabelIDs:    stringSlice(object["labelIds"]),
		ContentHash: hex.EncodeToString(digest[:]),
	}
}

func snapshotDigestInput(getter string, object map[string]any) any {
	switch getter {
	case "google_drive_get":
		return map[string]any{
			"id":           object["id"],
			"version":      object["version"],
			"modifiedTime": object["modifiedTime"],
			"mimeType":     object["mimeType"],
			"parents":      stringSlice(object["parents"]),
			"trashed":      object["trashed"],
		}
	case "google_drive_permissions":
		permissions := make([]map[string]any, 0)
		if raw, ok := object["permissions"].([]any); ok {
			for _, item := range raw {
				if permission, ok := item.(map[string]any); ok {
					permissions = append(permissions, permission)
				}
			}
		}
		sort.SliceStable(permissions, func(i, j int) bool {
			return stringValue(permissions[i]["id"]) < stringValue(permissions[j]["id"])
		})
		return map[string]any{"permissions": permissions}
	default:
		return object
	}
}

func stringValue(value any) string {
	if value == nil {
		return ""
	}
	return fmt.Sprint(value)
}

func stringSlice(value any) []string {
	var result []string
	switch values := value.(type) {
	case []any:
		for _, item := range values {
			result = append(result, stringValue(item))
		}
	case []string:
		result = append(result, values...)
	}
	sort.Strings(result)
	return result
}

type localFileSnapshot struct {
	Size    int64
	ModTime int64
	SHA256  string
}

func snapshotFileHandle(file *os.File, stat os.FileInfo, maxBytes int64) (localFileSnapshot, error) {
	if !stat.Mode().IsRegular() {
		return localFileSnapshot{}, errors.New("local_path must reference a regular file")
	}
	digest := sha256.New()
	var written int64
	var err error
	if maxBytes > 0 {
		written, err = io.Copy(digest, io.LimitReader(file, maxBytes+1))
	} else {
		written, err = io.Copy(digest, file)
	}
	if err != nil {
		return localFileSnapshot{}, err
	}
	if maxBytes > 0 && written > maxBytes {
		return localFileSnapshot{}, fmt.Errorf("local_path exceeds GOOGLE_UPLOAD_MAX_BYTES (%d bytes)", maxBytes)
	}
	if written != stat.Size() {
		return localFileSnapshot{}, errors.New("local file changed while reading for staging")
	}
	return localFileSnapshot{Size: written, ModTime: stat.ModTime().UnixNano(), SHA256: hex.EncodeToString(digest.Sum(nil))}, nil
}

func (snapshot localFileSnapshot) verifyHandle(file *os.File, stat os.FileInfo, maxBytes int64) error {
	actual, err := snapshotFileHandle(file, stat, maxBytes)
	if err != nil {
		return err
	}
	if snapshot != actual {
		return errors.New("local file changed since staging; stage the write again")
	}
	return nil
}

func (d *Dispatcher) buildUploadRevalidator(ctx context.Context, args map[string]any, path string, rehydrating bool) (func(context.Context) error, []string, error) {
	persistedSHA := strings.TrimSpace(stringArg(args, "__staged_sha256", ""))
	persistedSize, hasPersistedSize := int64Arg(args, "__staged_size")
	// Persist nanosecond modtime as a decimal string so JSON float64 decoding
	// never loses precision above 2^53 on daemon restart.
	persistedModTime, hasPersistedModTime := int64Arg(args, "__staged_modtime")
	persistedFileHash := strings.TrimSpace(stringArg(args, "__staged_file_snapshot_hash", ""))
	persistedParentHash := strings.TrimSpace(stringArg(args, "__staged_parent_snapshot_hash", ""))
	if rehydrating && (persistedSHA == "" || !hasPersistedSize) {
		return nil, nil, errors.New("revalidation baseline missing after restart; stage the write again")
	}
	isRehydrating := rehydrating || (persistedSHA != "" && hasPersistedSize)

	var (
		localSnap localFileSnapshot
		uploadID  string
		owner     string
		checks    []string
	)
	if IsUploadURI(path) {
		if d.Uploads == nil {
			return nil, nil, errors.New("upload blob store is not configured")
		}
		var err error
		uploadID, err = ParseUploadID(path)
		if err != nil {
			return nil, nil, err
		}
		owner = strings.TrimSpace(stringArg(args, "__upload_owner", ""))
		meta, err := d.Uploads.Inspect(uploadID, owner)
		if err != nil {
			return nil, nil, err
		}
		if isRehydrating {
			if meta.Size != persistedSize || !strings.EqualFold(meta.SHA256, persistedSHA) {
				return nil, nil, errors.New("staged upload blob changed since staging; stage the write again")
			}
		} else {
			args["__staged_sha256"] = meta.SHA256
			args["__staged_size"] = meta.Size
			persistedSHA = meta.SHA256
			persistedSize = meta.Size
		}
		checks = []string{"staged upload blob owner, size, and SHA-256 unchanged"}
	} else {
		file, info, maxBytes, _, err := d.openValidatedUploadFile(path)
		if err != nil {
			return nil, nil, err
		}
		if isRehydrating {
			localSnap = localFileSnapshot{
				Size:    persistedSize,
				ModTime: persistedModTime,
				SHA256:  persistedSHA,
			}
			if !hasPersistedModTime {
				// If an older state file only persisted size and SHA-256, verify
				// content integrity without requiring modtime equality.
				actual, snapErr := snapshotFileHandle(file, info, maxBytes)
				_ = file.Close()
				if snapErr != nil {
					return nil, nil, snapErr
				}
				if actual.Size != persistedSize || !strings.EqualFold(actual.SHA256, persistedSHA) {
					return nil, nil, errors.New("local file changed since staging; stage the write again")
				}
				localSnap.ModTime = actual.ModTime
			} else {
				_ = file.Close()
			}
		} else {
			var snapErr error
			localSnap, snapErr = snapshotFileHandle(file, info, maxBytes)
			_ = file.Close()
			if snapErr != nil {
				return nil, nil, snapErr
			}
			args["__staged_sha256"] = localSnap.SHA256
			args["__staged_size"] = localSnap.Size
			args["__staged_modtime"] = strconv.FormatInt(localSnap.ModTime, 10)
		}
		checks = []string{"local file size, modified time, and SHA-256 unchanged"}
	}

	fileID := stringArg(args, "file_id", "")
	parentID := stringArg(args, "parent_folder_id", "")
	var fileSnapshot *resourceSnapshot
	var parentSnapshot *resourceSnapshot
	if fileID != "" {
		if persistedFileHash != "" {
			fileSnapshot = &resourceSnapshot{ContentHash: persistedFileHash}
		} else if rehydrating {
			return nil, nil, errors.New("Drive target revalidation baseline missing after restart; stage the write again")
		} else {
			captured, captureErr := d.captureSnapshot(ctx, "google_drive_get", map[string]any{"file_id": fileID, "full": false})
			if captureErr != nil {
				return nil, nil, fmt.Errorf("capture Drive target state: %w", captureErr)
			}
			fileSnapshot = &captured
			args["__staged_file_snapshot_hash"] = captured.ContentHash
		}
		checks = append(checks, "Drive target version, modified time, parents, and MIME type unchanged")
	}
	if parentID != "" {
		if persistedParentHash != "" {
			parentSnapshot = &resourceSnapshot{ContentHash: persistedParentHash}
		} else if rehydrating {
			return nil, nil, errors.New("Drive destination revalidation baseline missing after restart; stage the write again")
		} else {
			captured, captureErr := d.captureSnapshot(ctx, "google_drive_get", map[string]any{"file_id": parentID, "full": false})
			if captureErr != nil {
				return nil, nil, fmt.Errorf("capture Drive destination state: %w", captureErr)
			}
			parentSnapshot = &captured
			args["__staged_parent_snapshot_hash"] = captured.ContentHash
		}
		checks = append(checks, "Drive destination folder unchanged")
	}

	return func(revalidateCtx context.Context) error {
		if uploadID != "" {
			meta, err := d.Uploads.Inspect(uploadID, owner)
			if err != nil {
				return err
			}
			if meta.Size != persistedSize || !strings.EqualFold(meta.SHA256, persistedSHA) {
				return errors.New("staged upload blob changed since staging; stage the write again")
			}
		} else {
			file, info, maxBytes, _, err := d.openValidatedUploadFile(path)
			if err != nil {
				return err
			}
			verifyErr := localSnap.verifyHandle(file, info, maxBytes)
			_ = file.Close()
			if verifyErr != nil {
				return verifyErr
			}
		}
		if fileSnapshot != nil {
			if err := d.verifySnapshotHash(revalidateCtx, "google_drive_get", map[string]any{"file_id": fileID, "full": false}, *fileSnapshot); err != nil {
				return err
			}
		}
		if parentSnapshot != nil {
			if err := d.verifySnapshotHash(revalidateCtx, "google_drive_get", map[string]any{"file_id": parentID, "full": false}, *parentSnapshot); err != nil {
				return err
			}
		}
		return nil
	}, checks, nil
}

func (d *Dispatcher) verifySnapshotHash(ctx context.Context, getter string, args map[string]any, expected resourceSnapshot) error {
	actual, err := d.captureSnapshot(ctx, getter, args)
	if err != nil {
		return err
	}
	if expected.ID != "" {
		if !reflect.DeepEqual(expected, actual) {
			return errors.New("target changed since staging; inspect it and stage the write again")
		}
		return nil
	}
	if actual.ContentHash != expected.ContentHash {
		return errors.New("target changed since staging; inspect it and stage the write again")
	}
	return nil
}

func int64Arg(args map[string]any, key string) (int64, bool) {
	if args == nil {
		return 0, false
	}
	raw, exists := args[key]
	if !exists || raw == nil {
		return 0, false
	}
	switch v := raw.(type) {
	case int:
		return int64(v), true
	case int64:
		return v, true
	case float64:
		return int64(v), true
	case json.Number:
		parsed, err := v.Int64()
		if err == nil {
			return parsed, true
		}
	case string:
		parsed, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err == nil {
			return parsed, true
		}
	}
	return 0, false
}
