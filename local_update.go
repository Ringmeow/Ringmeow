package main

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
)

// Stage exactly four opaque files. Only the independent system updater can
// verify and install them. Client filenames are never used on disk.
func queueLocalUpdate(r *http.Request, root string) error {
	dir, err := os.MkdirTemp(root, ".upload-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	for _, name := range []string{"candidate.deb", "candidate.deb.sigstore.json", "previous.deb", "previous.deb.sigstore.json"} {
		files := r.MultipartForm.File[name]
		limit := int64(100 << 20)
		if filepath.Ext(name) == ".json" {
			limit = 2 << 20
		}
		if len(files) != 1 || files[0].Size <= 0 || files[0].Size > limit {
			return errors.New("invalid file")
		}
		src, err := files[0].Open()
		if err != nil {
			return err
		}
		defer src.Close()
		dst, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		n, err := io.Copy(dst, io.LimitReader(src, limit+1))
		if closeErr := dst.Close(); err != nil || closeErr != nil || n != files[0].Size {
			return errors.New("incomplete file")
		}
	}
	return os.Rename(dir, filepath.Join(root, "local-update"))
}
