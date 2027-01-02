package services

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// validateUploadPath resolves and validates the upload boundary once. Stage
// time revalidation and commit-time opening both use this helper so they cannot
// drift apart on roots, symlinks, file types, or size limits.
func (d *Dispatcher) validateUploadPath(path string) (string, os.FileInfo, int64, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", nil, 0, errors.New("local_path is required")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", nil, 0, fmt.Errorf("resolve local_path: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", nil, 0, fmt.Errorf("resolve local_path symlinks: %w", err)
	}
	root := strings.TrimSpace(os.Getenv("GOOGLE_UPLOAD_ROOT"))
	if d != nil && d.RequireUploadRoot && root == "" {
		return "", nil, 0, errors.New("GOOGLE_UPLOAD_ROOT is required for uploads")
	}
	if root != "" {
		absRoot, absErr := filepath.Abs(root)
		if absErr != nil {
			return "", nil, 0, fmt.Errorf("resolve GOOGLE_UPLOAD_ROOT: %w", absErr)
		}
		resolvedRoot, rootErr := filepath.EvalSymlinks(absRoot)
		if rootErr != nil {
			return "", nil, 0, fmt.Errorf("resolve GOOGLE_UPLOAD_ROOT: %w", rootErr)
		}
		relative, relErr := filepath.Rel(resolvedRoot, resolved)
		if relErr != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
			return "", nil, 0, errors.New("local_path must be inside GOOGLE_UPLOAD_ROOT")
		}
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", nil, 0, fmt.Errorf("stat local_path: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", nil, 0, errors.New("local_path must reference a regular file")
	}
	maxBytes := int64(64 << 20)
	if configured := strings.TrimSpace(os.Getenv("GOOGLE_UPLOAD_MAX_BYTES")); configured != "" {
		if parsed, parseErr := strconv.ParseInt(configured, 10, 64); parseErr == nil && parsed > 0 && parsed <= maxDownloadLimit {
			maxBytes = parsed
		}
	}
	if info.Size() > maxBytes {
		return "", nil, 0, fmt.Errorf("local_path exceeds GOOGLE_UPLOAD_MAX_BYTES (%d bytes)", maxBytes)
	}
	return resolved, info, maxBytes, nil
}
