package services

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func isUNCOrDevicePath(path string) bool {
	if len(path) < 2 {
		return false
	}
	return (path[0] == '\\' || path[0] == '/') && (path[1] == '\\' || path[1] == '/')
}

// openValidatedUploadFile validates path against GOOGLE_UPLOAD_ROOT and opens
// it using os.OpenRoot when a root boundary is active so symlink or directory
// junction swaps cannot escape the root between validation and open.
func (d *Dispatcher) openValidatedUploadFile(path string) (*os.File, os.FileInfo, int64, string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, nil, 0, "", errors.New("local_path is required")
	}
	if isUNCOrDevicePath(path) {
		return nil, nil, 0, "", errors.New("UNC and device paths are not allowed for local_path")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, nil, 0, "", fmt.Errorf("resolve local_path: %w", err)
	}
	if isUNCOrDevicePath(absolute) {
		return nil, nil, 0, "", errors.New("UNC and device paths are not allowed for local_path")
	}
	maxBytes := int64(64 << 20)
	if configured := strings.TrimSpace(os.Getenv("GOOGLE_UPLOAD_MAX_BYTES")); configured != "" {
		if parsed, parseErr := strconv.ParseInt(configured, 10, 64); parseErr == nil && parsed > 0 && parsed <= maxDownloadLimit {
			maxBytes = parsed
		}
	}
	root := strings.TrimSpace(os.Getenv("GOOGLE_UPLOAD_ROOT"))
	if d != nil && d.RequireUploadRoot && root == "" {
		return nil, nil, 0, "", errors.New("GOOGLE_UPLOAD_ROOT is required for uploads")
	}
	if root != "" {
		absRoot, absErr := filepath.Abs(root)
		if absErr != nil {
			return nil, nil, 0, "", fmt.Errorf("resolve GOOGLE_UPLOAD_ROOT: %w", absErr)
		}
		resolvedRoot, rootErr := filepath.EvalSymlinks(absRoot)
		if rootErr != nil {
			return nil, nil, 0, "", fmt.Errorf("resolve GOOGLE_UPLOAD_ROOT: %w", rootErr)
		}
		// Reject paths lexically outside both absRoot and resolvedRoot BEFORE
		// calling EvalSymlinks on target so untrusted paths cannot touch the
		// filesystem or network outside the upload root.
		if !lexicalWithinRoot(absRoot, absolute) && !lexicalWithinRoot(resolvedRoot, absolute) {
			return nil, nil, 0, "", errors.New("local_path must be inside GOOGLE_UPLOAD_ROOT")
		}
		resolved, evalErr := filepath.EvalSymlinks(absolute)
		if evalErr != nil {
			return nil, nil, 0, "", fmt.Errorf("resolve local_path symlinks: %w", evalErr)
		}
		relative, relErr := filepath.Rel(resolvedRoot, resolved)
		if relErr != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
			return nil, nil, 0, "", errors.New("local_path must be inside GOOGLE_UPLOAD_ROOT")
		}
		rootDir, err := os.OpenRoot(resolvedRoot)
		if err != nil {
			return nil, nil, 0, "", fmt.Errorf("open GOOGLE_UPLOAD_ROOT: %w", err)
		}
		file, openErr := rootDir.Open(relative)
		_ = rootDir.Close()
		if openErr != nil {
			return nil, nil, 0, "", fmt.Errorf("open local_path: %w", openErr)
		}
		info, statErr := file.Stat()
		if statErr != nil {
			_ = file.Close()
			return nil, nil, 0, "", fmt.Errorf("stat local_path: %w", statErr)
		}
		if !info.Mode().IsRegular() {
			_ = file.Close()
			return nil, nil, 0, "", errors.New("local_path must reference a regular file")
		}
		if info.Size() > maxBytes {
			_ = file.Close()
			return nil, nil, 0, "", fmt.Errorf("local_path exceeds GOOGLE_UPLOAD_MAX_BYTES (%d bytes)", maxBytes)
		}
		return file, info, maxBytes, resolved, nil
	}

	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return nil, nil, 0, "", fmt.Errorf("resolve local_path symlinks: %w", err)
	}
	file, err := os.Open(resolved)
	if err != nil {
		return nil, nil, 0, "", fmt.Errorf("open local_path: %w", err)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, nil, 0, "", fmt.Errorf("stat local_path: %w", err)
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, nil, 0, "", errors.New("local_path must reference a regular file")
	}
	if info.Size() > maxBytes {
		_ = file.Close()
		return nil, nil, 0, "", fmt.Errorf("local_path exceeds GOOGLE_UPLOAD_MAX_BYTES (%d bytes)", maxBytes)
	}
	return file, info, maxBytes, resolved, nil
}

func lexicalWithinRoot(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// validateUploadPath resolves and validates the upload boundary once. Stage
// time revalidation and commit-time opening both use this helper so they cannot
// drift apart on roots, symlinks, file types, or size limits.
func (d *Dispatcher) validateUploadPath(path string) (string, os.FileInfo, int64, error) {
	file, info, maxBytes, resolved, err := d.openValidatedUploadFile(path)
	if err != nil {
		return "", nil, 0, err
	}
	_ = file.Close()
	return resolved, info, maxBytes, nil
}
