package services

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cikeyz/google-workspace-mcp/internal/state"
)

var unsafeDownloadName = regexp.MustCompile(`[<>:"/\\|?*\x00-\x1f]`)
var reservedDownloadName = regexp.MustCompile(`(?i)^(CON|PRN|AUX|NUL|COM[1-9]|LPT[1-9])(?:\..*)?$`)

const defaultDownloadMaxBytes int64 = 512 << 20
const maxDownloadLimit int64 = 1<<63 - 2

func (d *Dispatcher) driveDownload(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "file_id")
	if err != nil {
		return nil, err
	}
	meta, err := d.get(ctx, "/drive/v3/files/"+id, url.Values{"supportsAllDrives": {"true"}, "fields": {"id,name,mimeType,size,trashed,sha256Checksum,capabilities(canDownload)"}})
	if err != nil {
		return nil, err
	}
	if boolArg(meta, "trashed", false) {
		return nil, errors.New("target file is trashed")
	}
	if capabilities, ok := meta["capabilities"].(map[string]any); ok {
		if value, present := capabilities["canDownload"].(bool); present && !value {
			return nil, errors.New("Drive denies canDownload on this file")
		}
	}
	maxBytes := configuredDownloadMaxBytes()
	if size, ok := downloadSize(meta["size"]); ok && size > maxBytes {
		return nil, fmt.Errorf("Drive file exceeds GOOGLE_DOWNLOAD_MAX_BYTES (%d bytes)", maxBytes)
	}
	fileID := stringArg(meta, "id", stringArg(args, "file_id", ""))
	name := stringArg(meta, "name", fileID)
	mimeType := stringArg(meta, "mimeType", "application/octet-stream")
	query := url.Values{}
	endpoint := "/drive/v3/files/" + id
	exported := false
	if strings.HasPrefix(mimeType, "application/vnd.google-apps") {
		exportMime := stringArg(args, "export_mime", "")
		if exportMime == "" {
			exportMime = defaultExportMime(mimeType)
		}
		if exportMime == "" {
			return nil, fmt.Errorf("cannot export Google-native MIME type %s", mimeType)
		}
		if !supportedDriveExportMime(mimeType, exportMime) {
			return nil, fmt.Errorf("export MIME type %q is not supported for Drive file type %q", exportMime, mimeType)
		}
		endpoint += "/export"
		query.Set("mimeType", exportMime)
		exported = true
	}
	response, err := d.API.DoStream(ctx, http.MethodGet, endpoint, func() url.Values {
		query.Set("alt", "media")
		return query
	}())
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.ContentLength > maxBytes {
		return nil, fmt.Errorf("download exceeds GOOGLE_DOWNLOAD_MAX_BYTES (%d bytes)", maxBytes)
	}
	directory, err := downloadDirectory()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, fmt.Errorf("create download directory: %w", err)
	}
	baseName := safeDownloadName(name, fileID)
	if exported {
		baseName += "." + exportExtension(query.Get("mimeType"))
	}
	temp, err := os.CreateTemp(directory, ".google-workspace-download-*.part")
	if err != nil {
		return nil, fmt.Errorf("create download temporary file: %w", err)
	}
	tempName := temp.Name()
	defer func() {
		_ = os.Remove(tempName)
	}()
	digest := sha256.New()
	size, err := io.Copy(io.MultiWriter(temp, digest), io.LimitReader(response.Body, maxBytes+1))
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, fmt.Errorf("write downloaded file: %w", err)
	}
	if size > maxBytes {
		return nil, fmt.Errorf("download exceeds GOOGLE_DOWNLOAD_MAX_BYTES (%d bytes)", maxBytes)
	}
	sha := hex.EncodeToString(digest.Sum(nil))
	if !exported {
		if remote := stringArg(meta, "sha256Checksum", ""); remote != "" && !strings.EqualFold(remote, sha) {
			return nil, errors.New("downloaded bytes do not match Drive's SHA-256 checksum")
		}
	}
	out, err := publishDownload(tempName, filepath.Join(directory, baseName))
	if err != nil {
		return nil, err
	}
	result := map[string]any{"path": out, "name": name, "mimeType": mimeType, "size": size, "exported": exported}
	if exported {
		result["sha256_verified"] = nil
	} else {
		result["sha256"] = sha
		result["sha256_verified"] = stringArg(meta, "sha256Checksum", "") != ""
	}
	return result, nil
}

func (d *Dispatcher) driveRevisionDownload(ctx context.Context, args map[string]any) (any, error) {
	fileID, err := requiredID(args, "file_id")
	if err != nil {
		return nil, err
	}
	revisionID, err := requiredID(args, "revision_id")
	if err != nil {
		return nil, err
	}
	fileMeta, err := d.get(ctx, "/drive/v3/files/"+url.PathEscape(fileID), url.Values{"supportsAllDrives": {"true"}, "fields": {"id,name,mimeType,size,trashed,capabilities(canDownload,canReadRevisions)"}})
	if err != nil {
		return nil, err
	}
	if boolArg(fileMeta, "trashed", false) {
		return nil, errors.New("target file is trashed")
	}
	if capability, ok := fileMeta["capabilities"].(map[string]any); ok {
		if value, present := capability["canDownload"].(bool); present && !value {
			return nil, errors.New("Drive denies canDownload on this file")
		}
		if value, present := capability["canReadRevisions"].(bool); present && !value {
			return nil, errors.New("Drive denies canReadRevisions on this file")
		}
	}
	maxBytes := configuredDownloadMaxBytes()
	mimeType := stringArg(fileMeta, "mimeType", "")
	if mimeType == "" || strings.HasPrefix(mimeType, "application/vnd.google-apps") {
		return nil, errors.New("historical revision downloads require a binary Drive file")
	}
	revision, err := d.get(ctx, "/drive/v3/files/"+url.PathEscape(fileID)+"/revisions/"+url.PathEscape(revisionID), url.Values{"supportsAllDrives": {"true"}, "fields": {"id,mimeType,modifiedTime,size,keepForever,md5Checksum,originalFilename"}})
	if err != nil {
		return nil, err
	}
	if !boolArg(revision, "keepForever", false) {
		return nil, errors.New("historical binary revision must be marked Keep Forever first")
	}
	if size, ok := downloadSize(revision["size"]); ok && size > maxBytes {
		return nil, fmt.Errorf("Drive revision exceeds GOOGLE_DOWNLOAD_MAX_BYTES (%d bytes)", maxBytes)
	}
	response, err := d.API.DoStream(ctx, http.MethodGet, "/drive/v3/files/"+url.PathEscape(fileID)+"/revisions/"+url.PathEscape(revisionID), url.Values{"supportsAllDrives": {"true"}, "alt": {"media"}})
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.ContentLength > maxBytes {
		return nil, fmt.Errorf("revision download exceeds GOOGLE_DOWNLOAD_MAX_BYTES (%d bytes)", maxBytes)
	}
	directory, err := downloadDirectory()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, fmt.Errorf("create download directory: %w", err)
	}
	name := stringArg(revision, "originalFilename", stringArg(fileMeta, "name", fileID))
	baseName := safeDownloadName(name, fileID+"-rev-"+revisionID)
	temp, err := os.CreateTemp(directory, ".google-workspace-download-*.part")
	if err != nil {
		return nil, err
	}
	tempName := temp.Name()
	defer func() { _ = os.Remove(tempName) }()
	// Drive exposes MD5 for binary revisions, so hash while publishing.
	md5Hash := md5.New()
	size, err := io.Copy(io.MultiWriter(temp, md5Hash), io.LimitReader(response.Body, maxBytes+1))
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, fmt.Errorf("write revision download: %w", err)
	}
	if size > maxBytes {
		return nil, fmt.Errorf("revision download exceeds GOOGLE_DOWNLOAD_MAX_BYTES (%d bytes)", maxBytes)
	}
	if remote := stringArg(revision, "md5Checksum", ""); remote != "" && !strings.EqualFold(remote, hex.EncodeToString(md5Hash.Sum(nil))) {
		return nil, errors.New("downloaded revision does not match the revision MD5 checksum")
	}
	out, err := publishDownload(tempName, filepath.Join(directory, baseName))
	if err != nil {
		return nil, err
	}
	return map[string]any{"file_id": fileID, "revision_id": revisionID, "path": out, "name": name, "mimeType": stringArg(revision, "mimeType", mimeType), "size": size, "keepForever": true, "md5_verified": stringArg(revision, "md5Checksum", "") != ""}, nil
}

func (d *Dispatcher) gmailAttachmentDownload(ctx context.Context, args map[string]any) (any, error) {
	messageID, err := requiredID(args, "message_id")
	if err != nil {
		return nil, err
	}
	attachmentID, err := requiredID(args, "attachment_id")
	if err != nil {
		return nil, err
	}
	attachment, err := d.getAt(ctx, "https://gmail.googleapis.com", "/gmail/v1/users/me/messages/"+url.PathEscape(messageID)+"/attachments/"+url.PathEscape(attachmentID), nil)
	if err != nil {
		return nil, err
	}
	encoded := stringArg(attachment, "data", "")
	data, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		data, err = base64.URLEncoding.DecodeString(encoded)
	}
	if err != nil {
		return nil, fmt.Errorf("decode Gmail attachment: %w", err)
	}
	maxBytes := configuredDownloadMaxBytes()
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("attachment exceeds GOOGLE_DOWNLOAD_MAX_BYTES (%d bytes)", maxBytes)
	}
	directory, err := downloadDirectory()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, fmt.Errorf("create download directory: %w", err)
	}
	name := safeLeafName(stringArg(args, "filename", attachmentID))
	out, err := publishBytes(data, filepath.Join(directory, name))
	if err != nil {
		return nil, err
	}
	return map[string]any{"path": out, "name": filepath.Base(out), "mimeType": stringArg(attachment, "mimeType", ""), "size": len(data)}, nil
}

func (d *Dispatcher) calendarSuggestTime(ctx context.Context, args map[string]any) (any, error) {
	startText, endText := stringArg(args, "time_min", ""), stringArg(args, "time_max", "")
	if startText == "" || endText == "" {
		return nil, errors.New("time_min and time_max are required")
	}
	duration := intArg(args, "duration_minutes", 0)
	if duration < 15 {
		return nil, errors.New("duration_minutes must be >= 15")
	}
	start, err := parseRFC3339(startText)
	if err != nil {
		return nil, fmt.Errorf("time_min: %w", err)
	}
	end, err := parseRFC3339(endText)
	if err != nil {
		return nil, fmt.Errorf("time_max: %w", err)
	}
	if !end.After(start) {
		return nil, errors.New("time_max must be after time_min")
	}
	freebusy, err := d.calendarFreeBusy(ctx, args)
	if err != nil {
		return nil, err
	}
	busy := make([]timeRange, 0)
	freebusyMap, ok := freebusy.(map[string]any)
	if !ok {
		return nil, errors.New("calendar freebusy response is not an object")
	}
	if calendars, ok := freebusyMap["calendars"].(map[string]any); ok {
		for _, value := range calendars {
			calendar, _ := value.(map[string]any)
			items, _ := calendar["busy"].([]any)
			for _, item := range items {
				rangeValue, _ := item.(map[string]any)
				busyStart, e1 := parseRFC3339(stringArg(rangeValue, "start", ""))
				busyEnd, e2 := parseRFC3339(stringArg(rangeValue, "end", ""))
				if e1 == nil && e2 == nil && busyEnd.After(busyStart) {
					if busyStart.Before(start) {
						busyStart = start
					}
					if busyEnd.After(end) {
						busyEnd = end
					}
					if busyEnd.After(busyStart) {
						busy = append(busy, timeRange{start: busyStart, end: busyEnd})
					}
				}
			}
		}
	}
	sort.Slice(busy, func(i, j int) bool { return busy[i].start.Before(busy[j].start) })
	merged := make([]timeRange, 0, len(busy))
	for _, item := range busy {
		if len(merged) == 0 || item.start.After(merged[len(merged)-1].end) {
			merged = append(merged, item)
		} else if item.end.After(merged[len(merged)-1].end) {
			merged[len(merged)-1].end = item.end
		}
	}
	need := time.Duration(duration) * time.Minute
	slots := make([]map[string]any, 0, 20)
	cursor := start
	for _, item := range merged {
		if item.start.Sub(cursor) >= need {
			slots = append(slots, map[string]any{"start": cursor.Format(time.RFC3339Nano), "end": cursor.Add(need).Format(time.RFC3339Nano)})
			if len(slots) >= 20 {
				break
			}
		}
		if item.end.After(cursor) {
			cursor = item.end
		}
	}
	if len(slots) < 20 && end.Sub(cursor) >= need {
		slots = append(slots, map[string]any{"start": cursor.Format(time.RFC3339Nano), "end": cursor.Add(need).Format(time.RFC3339Nano)})
	}
	return map[string]any{"slots": slots, "slot_count": len(slots), "window": map[string]any{"start": startText, "end": endText}, "duration_minutes": duration}, nil
}

type timeRange struct{ start, end time.Time }

func requiredID(args map[string]any, name string) (string, error) {
	value := strings.TrimSpace(stringArg(args, name, ""))
	if value == "" {
		return "", fmt.Errorf("%s is required", name)
	}
	return value, nil
}

func parseRFC3339(value string) (time.Time, error) { return time.Parse(time.RFC3339Nano, value) }

func defaultExportMime(mime string) string {
	switch mime {
	case "application/vnd.google-apps.document", "application/vnd.google-apps.presentation":
		return "application/pdf"
	case "application/vnd.google-apps.spreadsheet":
		return "text/csv"
	case "application/vnd.google-apps.drawing":
		return "image/png"
	default:
		return ""
	}
}

func supportedDriveExportMime(source, target string) bool {
	supported := map[string]map[string]struct{}{
		"application/vnd.google-apps.document": {
			"application/vnd.openxmlformats-officedocument.wordprocessingml.document": {},
			"application/vnd.oasis.opendocument.text":                                 {},
			"application/rtf":      {},
			"application/pdf":      {},
			"text/plain":           {},
			"text/html":            {},
			"application/zip":      {},
			"application/epub+zip": {},
			"text/markdown":        {},
		},
		"application/vnd.google-apps.spreadsheet": {
			"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet": {},
			"application/vnd.oasis.opendocument.spreadsheet":                    {},
			"application/pdf":           {},
			"application/zip":           {},
			"text/csv":                  {},
			"text/tab-separated-values": {},
		},
		"application/vnd.google-apps.presentation": {
			"application/vnd.openxmlformats-officedocument.presentationml.presentation": {},
			"application/vnd.oasis.opendocument.presentation":                           {},
			"application/pdf": {},
			"text/plain":      {},
		},
		"application/vnd.google-apps.drawing": {
			"application/pdf": {},
			"image/jpeg":      {},
			"image/png":       {},
			"image/svg+xml":   {},
		},
		"application/vnd.google-apps.script": {
			"application/vnd.google-apps.script+json": {},
		},
	}
	_, ok := supported[source][target]
	return ok
}

func exportExtension(mime string) string {
	switch mime {
	case "application/pdf":
		return "pdf"
	case "text/plain":
		return "txt"
	case "text/csv":
		return "csv"
	case "image/png":
		return "png"
	case "application/vnd.openxmlformats-officedocument.wordprocessingml.document":
		return "docx"
	case "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":
		return "xlsx"
	case "application/vnd.oasis.opendocument.spreadsheet":
		return "ods"
	case "application/vnd.openxmlformats-officedocument.presentationml.presentation":
		return "pptx"
	case "application/vnd.oasis.opendocument.presentation":
		return "odp"
	case "application/vnd.ms-word":
		return "doc"
	case "application/vnd.ms-excel":
		return "xls"
	case "application/vnd.ms-powerpoint":
		return "ppt"
	case "application/vnd.oasis.opendocument.text":
		return "odt"
	case "application/rtf":
		return "rtf"
	case "application/epub+zip":
		return "epub"
	case "text/html":
		return "html"
	case "text/markdown":
		return "md"
	case "text/tab-separated-values":
		return "tsv"
	case "application/zip":
		return "zip"
	case "image/svg+xml":
		return "svg"
	case "image/jpeg":
		return "jpg"
	default:
		return "bin"
	}
}

func downloadDirectory() (string, error) {
	if value := strings.TrimSpace(os.Getenv("GOOGLE_DOWNLOAD_DIR")); value != "" {
		return filepath.Clean(value), nil
	}
	return state.Resolve(os.Args[0]).Downloads, nil
}

func configuredDownloadMaxBytes() int64 {
	if value := strings.TrimSpace(os.Getenv("GOOGLE_DOWNLOAD_MAX_BYTES")); value != "" {
		if parsed, err := strconv.ParseInt(value, 10, 64); err == nil && parsed > 0 && parsed <= maxDownloadLimit {
			return parsed
		}
	}
	return defaultDownloadMaxBytes
}

func downloadSize(value any) (int64, bool) {
	switch typed := value.(type) {
	case int:
		if typed >= 0 {
			return int64(typed), true
		}
	case int64:
		if typed >= 0 {
			return typed, true
		}
	case float64:
		if typed >= 0 && typed <= float64(^uint64(0)>>1) {
			return int64(typed), true
		}
	case string:
		parsed, err := strconv.ParseInt(strings.TrimSpace(typed), 10, 64)
		if err == nil && parsed >= 0 {
			return parsed, true
		}
	}
	return 0, false
}

func safeLeafName(name string) string {
	name = strings.TrimSpace(unsafeDownloadName.ReplaceAllString(name, "_"))
	name = strings.Trim(name, " .")
	if name == "" || reservedDownloadName.MatchString(name) {
		name = "download"
	}
	return name
}

func safeDownloadName(name, id string) string {
	cleanID := regexp.MustCompile(`[^a-zA-Z0-9_-]`).ReplaceAllString(id, "_")
	if len(cleanID) > 64 {
		cleanID = cleanID[:64]
	}
	if cleanID == "" {
		cleanID = "drive-file"
	}
	leaf := safeLeafName(name)
	budget := 196 - len(cleanID) - 1
	if len([]byte(leaf)) > budget {
		stem, extension := leaf, ""
		if index := strings.LastIndexByte(leaf, '.'); index > 0 && index < len(leaf)-1 && len([]byte(leaf[index+1:])) <= 16 {
			stem, extension = leaf[:index], leaf[index:]
		}
		leaf = trimUTF8Bytes(stem, budget-len([]byte(extension))) + extension
	}
	return cleanID + "-" + leaf
}

func trimUTF8Bytes(value string, max int) string {
	if max <= 0 {
		return ""
	}
	if len([]byte(value)) <= max {
		return value
	}
	runes := []rune(value)
	for len(runes) > 0 && len([]byte(string(runes))) > max {
		runes = runes[:len(runes)-1]
	}
	return string(runes)
}

func randomSuffix() string {
	var raw [6]byte
	if _, err := rand.Read(raw[:]); err == nil {
		return hex.EncodeToString(raw[:])
	}
	return fmt.Sprintf("%d", time.Now().UnixNano())
}

func publishBytes(data []byte, desired string) (string, error) {
	directory := filepath.Dir(desired)
	temp, err := os.CreateTemp(directory, ".google-workspace-download-*.part")
	if err != nil {
		return "", err
	}
	tempName := temp.Name()
	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		_ = os.Remove(tempName)
		return "", err
	}
	if err := temp.Close(); err != nil {
		_ = os.Remove(tempName)
		return "", err
	}
	return publishDownload(tempName, desired)
}

func publishDownload(tempName, desired string) (string, error) {
	for attempt := 0; attempt < 10; attempt++ {
		candidate := desired
		if attempt > 0 {
			candidate = filepath.Join(filepath.Dir(desired), strings.TrimSuffix(filepath.Base(desired), filepath.Ext(desired))+"-"+randomSuffix()+filepath.Ext(desired))
		}
		if err := os.Link(tempName, candidate); err == nil {
			if err := os.Remove(tempName); err != nil {
				return candidate, fmt.Errorf("download published at %s but temporary cleanup failed: %w", candidate, err)
			}
			return candidate, nil
		} else if !errors.Is(err, os.ErrExist) {
			// Hard links can be unavailable on a filesystem. Rename after an
			// existence check as a compatibility fallback, retaining no-replace
			// behavior for the normal Windows/NTFS path.
			if _, statErr := os.Stat(candidate); statErr == nil {
				continue
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return "", statErr
			}
			if renameErr := os.Rename(tempName, candidate); renameErr == nil {
				return candidate, nil
			} else if !errors.Is(renameErr, os.ErrExist) {
				return "", renameErr
			}
		}
	}
	return "", errors.New("could not allocate a unique download filename")
}
