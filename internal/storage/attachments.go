package storage

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// AttachmentStore provides file storage for attachments.
// Supports in-memory (default) and filesystem modes.
type AttachmentStore struct {
	mu    sync.RWMutex
	mode  string            // "memory" or "filesystem"
	dir   string            // filesystem base directory
	files map[string][]byte // in-memory: path → content
}

// NewAttachmentStore creates an attachment store.
// mode: "memory" (default) or "filesystem"
// dir: base directory for filesystem mode (ignored for memory)
func NewAttachmentStore(mode, dir string) *AttachmentStore {
	if mode == "" {
		mode = "memory"
	}
	return &AttachmentStore{
		mode:  mode,
		dir:   dir,
		files: make(map[string][]byte),
	}
}

// resolvePath maps a storage key to a file under the base directory. A key
// that is absolute or that leads outside the base directory is refused, so a
// sender-supplied name can never read or write files elsewhere.
func (s *AttachmentStore) resolvePath(path string) (string, error) {
	base, err := filepath.Abs(s.dir)
	if err != nil {
		return "", err
	}
	if path == "" || filepath.IsAbs(path) || filepath.VolumeName(path) != "" {
		return "", fmt.Errorf("invalid attachment path: %q", path)
	}
	full := filepath.Join(base, path)
	rel, err := filepath.Rel(base, full)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("attachment path outside storage: %q", path)
	}
	return full, nil
}

// Store saves attachment content. path format: "{eventUUID}/{attachmentUUID}"
// (older events keep "{eventUUID}/{filename}").
func (s *AttachmentStore) Store(path string, content []byte) error {
	if s.mode == "filesystem" {
		fullPath, err := s.resolvePath(path)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(fullPath), 0755); err != nil {
			return err
		}
		return os.WriteFile(fullPath, content, 0644)
	}

	// In-memory.
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files[path] = content
	return nil
}

// Get retrieves attachment content.
func (s *AttachmentStore) Get(path string) ([]byte, error) {
	if s.mode == "filesystem" {
		fullPath, err := s.resolvePath(path)
		if err != nil {
			return nil, err
		}
		return os.ReadFile(fullPath)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	data, ok := s.files[path]
	if !ok {
		return nil, fmt.Errorf("attachment not found: %s", path)
	}
	return data, nil
}

// GetReader returns a reader for the attachment.
func (s *AttachmentStore) GetReader(path string) (io.ReadCloser, error) {
	if s.mode == "filesystem" {
		fullPath, err := s.resolvePath(path)
		if err != nil {
			return nil, err
		}
		return os.Open(fullPath)
	}

	data, err := s.Get(path)
	if err != nil {
		return nil, err
	}
	return io.NopCloser(io.NewSectionReader(
		&bytesReaderAt{data}, 0, int64(len(data)),
	)), nil
}

// DeleteByEvent removes all files for an event.
// An empty UUID or one that is not a single path element is ignored, so a
// bad value can never remove the base directory or a path outside it.
func (s *AttachmentStore) DeleteByEvent(eventUUID string) {
	if eventUUID == "" || eventUUID == "." || eventUUID == ".." || strings.ContainsAny(eventUUID, `/\`) {
		return
	}
	prefix := eventUUID + "/"

	if s.mode == "filesystem" {
		os.RemoveAll(filepath.Join(s.dir, eventUUID))
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for path := range s.files {
		if len(path) > len(prefix) && path[:len(prefix)] == prefix {
			delete(s.files, path)
		}
	}
}

type bytesReaderAt struct {
	data []byte
}

func (b *bytesReaderAt) ReadAt(p []byte, off int64) (n int, err error) {
	if off >= int64(len(b.data)) {
		return 0, io.EOF
	}
	n = copy(p, b.data[off:])
	if n < len(p) {
		err = io.EOF
	}
	return
}
