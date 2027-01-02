package services

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	UploadURIPrefix          = "upload://"
	defaultUploadMaxBytes    = int64(64 << 20)
	defaultUploadSpoolBytes  = int64(1 << 30)
	defaultUnboundUploadTTL  = 15 * time.Minute
	maxUploadSpoolQuotaLimit = int64(16 << 30)
)

var validUploadBlobID = regexp.MustCompile(`^[a-f0-9]{24,64}$`)

// UploadBlobMeta describes an immutable staged upload blob stored privately on
// the daemon host.
type UploadBlobMeta struct {
	ID          string    `json:"id"`
	Owner       string    `json:"owner"`
	Name        string    `json:"name"`
	Size        int64     `json:"size"`
	SHA256      string    `json:"sha256"`
	CreatedAt   time.Time `json:"created_at"`
	ExpiresAt   time.Time `json:"expires_at"`
	OperationID string    `json:"operation_id,omitempty"`
}

// UploadStore owns immutable private upload blobs for remote clients.
type UploadStore struct {
	dir        string
	maxFile    int64
	maxSpool   int64
	unboundTTL time.Duration
	now        func() time.Time
	mu         sync.Mutex
}

// NewUploadStore creates a private upload blob store under dir.
func NewUploadStore(dir string) *UploadStore {
	return &UploadStore{
		dir:        filepath.Clean(dir),
		maxFile:    configuredUploadMaxBytes(),
		maxSpool:   configuredUploadSpoolBytes(),
		unboundTTL: defaultUnboundUploadTTL,
		now:        time.Now,
	}
}

func configuredUploadMaxBytes() int64 {
	if configured := strings.TrimSpace(os.Getenv("GOOGLE_UPLOAD_MAX_BYTES")); configured != "" {
		if parsed, err := strconv.ParseInt(configured, 10, 64); err == nil && parsed > 0 {
			return parsed
		}
	}
	return defaultUploadMaxBytes
}

func configuredUploadSpoolBytes() int64 {
	if configured := strings.TrimSpace(os.Getenv("GOOGLE_UPLOAD_SPOOL_MAX_BYTES")); configured != "" {
		if parsed, err := strconv.ParseInt(configured, 10, 64); err == nil && parsed > 0 && parsed <= maxUploadSpoolQuotaLimit {
			return parsed
		}
	}
	return defaultUploadSpoolBytes
}

// IsUploadURI reports whether source identifies a staged daemon upload blob.
func IsUploadURI(source string) bool {
	return strings.HasPrefix(strings.TrimSpace(source), UploadURIPrefix)
}

// ParseUploadID extracts and validates the hex blob identifier from upload://<id>.
func ParseUploadID(source string) (string, error) {
	trimmed := strings.TrimSpace(source)
	if !strings.HasPrefix(trimmed, UploadURIPrefix) {
		return "", errors.New("source is not an upload:// URI")
	}
	id := strings.TrimPrefix(trimmed, UploadURIPrefix)
	if !validUploadBlobID.MatchString(id) {
		return "", errors.New("invalid upload blob identifier")
	}
	return id, nil
}

// FormatUploadURI builds the canonical upload://<id> reference.
func FormatUploadURI(id string) string {
	return UploadURIPrefix + id
}

func (s *UploadStore) MaxFileBytes() int64 {
	if s != nil && s.maxFile > 0 {
		return s.maxFile
	}
	return configuredUploadMaxBytes()
}

func (s *UploadStore) nowTime() time.Time {
	if s != nil && s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *UploadStore) blobPath(id string) string {
	return filepath.Join(s.dir, id+".blob")
}

func (s *UploadStore) metaPath(id string) string {
	return filepath.Join(s.dir, id+".meta.json")
}

// Ingest streams an incoming binary payload into an immutable private blob
// under the spool directory, enforcing per-file limits, spool quota, and
// optional client SHA-256 verification.
func (s *UploadStore) Ingest(ctx context.Context, owner, name, expectedSHA256 string, contentLength int64, body io.Reader) (UploadBlobMeta, error) {
	if s == nil || strings.TrimSpace(s.dir) == "" {
		return UploadBlobMeta{}, errors.New("upload store is not configured")
	}
	if body == nil {
		return UploadBlobMeta{}, errors.New("upload body is required")
	}
	maxBytes := s.MaxFileBytes()
	if contentLength > maxBytes {
		return UploadBlobMeta{}, fmt.Errorf("upload exceeds GOOGLE_UPLOAD_MAX_BYTES (%d bytes)", maxBytes)
	}
	expectedSHA256 = strings.ToLower(strings.TrimSpace(expectedSHA256))
	if expectedSHA256 != "" {
		if len(expectedSHA256) != 64 {
			return UploadBlobMeta{}, errors.New("invalid expected SHA-256 header")
		}
		if _, err := hex.DecodeString(expectedSHA256); err != nil {
			return UploadBlobMeta{}, errors.New("invalid expected SHA-256 header")
		}
	}

	s.mu.Lock()
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		s.mu.Unlock()
		return UploadBlobMeta{}, fmt.Errorf("create upload spool directory: %w", err)
	}
	s.purgeExpiredUnboundLocked()
	usedBytes := s.spoolUsageLocked("")
	if contentLength > 0 && usedBytes+contentLength > s.maxSpool {
		s.mu.Unlock()
		return UploadBlobMeta{}, fmt.Errorf("upload spool quota exceeded (%d bytes max)", s.maxSpool)
	}
	s.mu.Unlock()

	tmp, err := os.CreateTemp(s.dir, ".upload-*.part")
	if err != nil {
		return UploadBlobMeta{}, fmt.Errorf("create upload temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return UploadBlobMeta{}, fmt.Errorf("secure upload temp file: %w", err)
	}

	digest := sha256.New()
	reader := &contextReader{ctx: ctx, r: io.LimitReader(body, maxBytes+1)}
	written, copyErr := io.Copy(io.MultiWriter(tmp, digest), reader)
	if closeErr := tmp.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		return UploadBlobMeta{}, fmt.Errorf("stream upload blob: %w", copyErr)
	}
	if written > maxBytes {
		return UploadBlobMeta{}, fmt.Errorf("upload exceeds GOOGLE_UPLOAD_MAX_BYTES (%d bytes)", maxBytes)
	}
	if contentLength >= 0 && written != contentLength {
		return UploadBlobMeta{}, fmt.Errorf("upload size mismatch: declared %d bytes, received %d bytes", contentLength, written)
	}
	actualSHA := hex.EncodeToString(digest.Sum(nil))
	if expectedSHA256 != "" && actualSHA != expectedSHA256 {
		return UploadBlobMeta{}, errors.New("uploaded bytes do not match declared SHA-256")
	}

	id, err := newUploadBlobID()
	if err != nil {
		return UploadBlobMeta{}, fmt.Errorf("allocate upload ID: %w", err)
	}
	now := s.nowTime().UTC()
	safeName := safeLeafName(filepath.Base(strings.ReplaceAll(strings.TrimSpace(name), "\\", "/")))
	meta := UploadBlobMeta{
		ID:        id,
		Owner:     strings.TrimSpace(owner),
		Name:      safeName,
		Size:      written,
		SHA256:    actualSHA,
		CreatedAt: now,
		ExpiresAt: now.Add(s.unboundTTL),
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeExpiredUnboundLocked()
	if s.spoolUsageLocked(filepath.Base(tmpPath))+written > s.maxSpool {
		return UploadBlobMeta{}, fmt.Errorf("upload spool quota exceeded (%d bytes max)", s.maxSpool)
	}
	blobDest := s.blobPath(id)
	if err := os.Rename(tmpPath, blobDest); err != nil {
		return UploadBlobMeta{}, fmt.Errorf("publish upload blob: %w", err)
	}
	cleanupTmp = false
	if err := s.writeMetaLocked(meta); err != nil {
		_ = os.Remove(blobDest)
		return UploadBlobMeta{}, fmt.Errorf("persist upload metadata: %w", err)
	}
	return meta, nil
}

// Inspect validates that an upload blob exists, belongs to owner, has not
// expired, and matches its stored metadata and size.
func (s *UploadStore) Inspect(id, owner string) (UploadBlobMeta, error) {
	if s == nil || !validUploadBlobID.MatchString(id) {
		return UploadBlobMeta{}, errors.New("invalid upload blob identifier")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	meta, err := s.readMetaLocked(id)
	if err != nil {
		return UploadBlobMeta{}, err
	}
	if !uploadSameOwner(meta.Owner, owner) {
		return UploadBlobMeta{}, errors.New("upload blob belongs to a different owner")
	}
	if meta.OperationID == "" && !s.nowTime().Before(meta.ExpiresAt) {
		s.deleteLocked(id)
		return UploadBlobMeta{}, errors.New("upload blob has expired; upload the file again")
	}
	info, err := os.Stat(s.blobPath(id))
	if err != nil {
		return UploadBlobMeta{}, fmt.Errorf("upload blob missing: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() != meta.Size {
		return UploadBlobMeta{}, errors.New("upload blob size does not match staged metadata")
	}
	return meta, nil
}

// Bind associates an uploaded blob with a staged operation ID so unbound-TTL
// cleanup retains it for the lifetime of the staged operation.
func (s *UploadStore) Bind(id, owner, operationID string) error {
	if s == nil || !validUploadBlobID.MatchString(id) {
		return errors.New("invalid upload blob identifier")
	}
	operationID = strings.TrimSpace(operationID)
	if operationID == "" {
		return errors.New("operation ID is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	meta, err := s.readMetaLocked(id)
	if err != nil {
		return err
	}
	if !uploadSameOwner(meta.Owner, owner) {
		return errors.New("upload blob belongs to a different owner")
	}
	if meta.OperationID != "" && meta.OperationID != operationID {
		return errors.New("upload blob is already bound to another staged operation")
	}
	meta.OperationID = operationID
	return s.writeMetaLocked(meta)
}

// Open verifies ownership, size, and SHA-256 of the immutable blob and returns
// an open uploadSource positioned at byte 0.
func (s *UploadStore) Open(id, owner, expectedSHA256 string, expectedSize int64) (uploadSource, UploadBlobMeta, error) {
	meta, err := s.Inspect(id, owner)
	if err != nil {
		return uploadSource{}, UploadBlobMeta{}, err
	}
	if expectedSize >= 0 && meta.Size != expectedSize {
		return uploadSource{}, UploadBlobMeta{}, errors.New("upload blob size changed since staging")
	}
	if expectedSHA256 != "" && !strings.EqualFold(meta.SHA256, strings.TrimSpace(expectedSHA256)) {
		return uploadSource{}, UploadBlobMeta{}, errors.New("upload blob SHA-256 does not match staged digest")
	}
	file, err := os.Open(s.blobPath(id))
	if err != nil {
		return uploadSource{}, UploadBlobMeta{}, fmt.Errorf("open upload blob: %w", err)
	}
	digest := sha256.New()
	written, err := io.Copy(digest, io.LimitReader(file, meta.Size+1))
	if err != nil {
		_ = file.Close()
		return uploadSource{}, UploadBlobMeta{}, fmt.Errorf("hash upload blob: %w", err)
	}
	if written != meta.Size {
		_ = file.Close()
		return uploadSource{}, UploadBlobMeta{}, errors.New("upload blob size does not match metadata")
	}
	var sum [32]byte
	copy(sum[:], digest.Sum(nil))
	actualHex := hex.EncodeToString(sum[:])
	if !strings.EqualFold(actualHex, meta.SHA256) {
		_ = file.Close()
		return uploadSource{}, UploadBlobMeta{}, errors.New("upload blob failed SHA-256 integrity check")
	}
	if expectedSHA256 != "" && !strings.EqualFold(actualHex, strings.TrimSpace(expectedSHA256)) {
		_ = file.Close()
		return uploadSource{}, UploadBlobMeta{}, errors.New("upload blob does not match staged SHA-256")
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		_ = file.Close()
		return uploadSource{}, UploadBlobMeta{}, fmt.Errorf("rewind upload blob: %w", err)
	}
	return uploadSource{file: file, size: written, digest: sum}, meta, nil
}

// Delete removes a blob and its metadata from disk.
func (s *UploadStore) Delete(id string) {
	if s == nil || !validUploadBlobID.MatchString(id) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteLocked(id)
}

// DeleteForOperation removes a blob only when it is bound to operationID,
// preventing a rejected duplicate stage from deleting another operation's blob.
func (s *UploadStore) DeleteForOperation(id, operationID string) {
	if s == nil || !validUploadBlobID.MatchString(id) {
		return
	}
	operationID = strings.TrimSpace(operationID)
	if operationID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	meta, err := s.readMetaLocked(id)
	if err != nil {
		return
	}
	if strings.TrimSpace(meta.OperationID) != operationID {
		return
	}
	s.deleteLocked(id)
}

// Reconcile cleans up leftover partial files, expired unbound blobs, and bound
// blobs whose staged operation no longer exists in activeOpIDs.
func (s *UploadStore) Reconcile(activeOpIDs map[string]struct{}) {
	if s == nil || strings.TrimSpace(s.dir) == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	now := s.nowTime()
	known := make(map[string]struct{})
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasSuffix(name, ".part") || strings.HasSuffix(name, ".tmp") {
			if info, statErr := entry.Info(); statErr == nil && now.Sub(info.ModTime()) > time.Hour {
				_ = os.Remove(filepath.Join(s.dir, name))
			}
			continue
		}
		if !strings.HasSuffix(name, ".meta.json") {
			continue
		}
		id := strings.TrimSuffix(name, ".meta.json")
		if !validUploadBlobID.MatchString(id) {
			continue
		}
		meta, readErr := s.readMetaLocked(id)
		if readErr != nil {
			// Preserve unreadable entries through the orphan sweep so transient
			// I/O or sharing errors never destroy a bound upload blob.
			known[id] = struct{}{}
			continue
		}
		if meta.OperationID == "" {
			if !now.Before(meta.ExpiresAt) {
				s.deleteLocked(id)
				continue
			}
		} else if activeOpIDs != nil {
			if _, alive := activeOpIDs[meta.OperationID]; !alive {
				s.deleteLocked(id)
				continue
			}
		}
		known[id] = struct{}{}
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".blob") {
			continue
		}
		id := strings.TrimSuffix(name, ".blob")
		if _, ok := known[id]; !ok {
			_ = os.Remove(filepath.Join(s.dir, name))
		}
	}
}

func (s *UploadStore) deleteLocked(id string) {
	_ = os.Remove(s.blobPath(id))
	_ = os.Remove(s.metaPath(id))
}

func (s *UploadStore) purgeExpiredUnboundLocked() {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	now := s.nowTime()
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".meta.json") {
			continue
		}
		id := strings.TrimSuffix(name, ".meta.json")
		if !validUploadBlobID.MatchString(id) {
			continue
		}
		meta, err := s.readMetaLocked(id)
		if err != nil {
			s.deleteLocked(id)
			continue
		}
		if meta.OperationID == "" && !now.Before(meta.ExpiresAt) {
			s.deleteLocked(id)
		}
	}
}

func (s *UploadStore) spoolUsageLocked(excludeName string) int64 {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return 0
	}
	var total int64
	for _, entry := range entries {
		name := entry.Name()
		if excludeName != "" && name == excludeName {
			continue
		}
		if !strings.HasSuffix(name, ".blob") && !strings.HasSuffix(name, ".part") {
			continue
		}
		if info, err := entry.Info(); err == nil && info.Mode().IsRegular() {
			total += info.Size()
		}
	}
	return total
}

func (s *UploadStore) readMetaLocked(id string) (UploadBlobMeta, error) {
	raw, err := os.ReadFile(s.metaPath(id))
	if err != nil {
		return UploadBlobMeta{}, fmt.Errorf("read upload metadata: %w", err)
	}
	var meta UploadBlobMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return UploadBlobMeta{}, fmt.Errorf("decode upload metadata: %w", err)
	}
	if meta.ID != id {
		return UploadBlobMeta{}, errors.New("upload metadata identifier mismatch")
	}
	return meta, nil
}

func (s *UploadStore) writeMetaLocked(meta UploadBlobMeta) error {
	raw, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.dir, ".upload-meta-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, s.metaPath(meta.ID))
}

func newUploadBlobID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func uploadSameOwner(blobOwner, callerOwner string) bool {
	return strings.TrimSpace(blobOwner) == strings.TrimSpace(callerOwner)
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (cr *contextReader) Read(p []byte) (int, error) {
	if cr.ctx != nil {
		if err := cr.ctx.Err(); err != nil {
			return 0, err
		}
	}
	return cr.r.Read(p)
}
