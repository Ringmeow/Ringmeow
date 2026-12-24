package main

import (
	"archive/tar"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
)

var errArchive = errors.New("invalid offline update archive")

// Only stage the four expected files. The privileged updater independently
// authenticates both packages and checks versions before installation.
func queueLocalUpdate(r *http.Request, root string) error {
	files := r.MultipartForm.File["archive"]
	if len(r.MultipartForm.File) != 1 || len(files) != 1 || files[0].Size < 1024 || files[0].Size > 205<<20 || files[0].Size%512 != 0 {
		return errArchive
	}
	src, err := files[0].Open()
	if err != nil {
		return err
	}
	defer src.Close()
	dir, err := os.MkdirTemp(root, ".upload-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	pending := map[string]int64{"candidate.deb": 100 << 20, "candidate.deb.sigstore.json": 2 << 20, "previous.deb": 100 << 20, "previous.deb.sigstore.json": 2 << 20}
	archive := tar.NewReader(src)
	for len(pending) > 0 {
		h, err := archive.Next()
		if err != nil || h.Typeflag != tar.TypeReg || h.Format != tar.FormatUSTAR || h.Size <= 0 || h.Size > pending[h.Name] {
			return errArchive
		}
		delete(pending, h.Name)
		dst, err := os.OpenFile(filepath.Join(dir, h.Name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600) // #nosec G304 G305 -- h.Name is one of the four fixed names above
		if err != nil {
			return err
		}
		_, err = io.CopyN(dst, archive, h.Size)
		if closeErr := dst.Close(); err != nil || closeErr != nil {
			return errArchive
		}
	}
	// Require the standard two terminating blocks, allowing zero padding only.
	pos, err := src.Seek(0, io.SeekCurrent)
	if err != nil || files[0].Size-pos < 1024 || files[0].Size-pos > 1<<20 {
		return errArchive
	}
	tail, err := io.ReadAll(io.LimitReader(src, 1<<20))
	if err != nil || int64(len(tail)) != files[0].Size-pos {
		return errArchive
	}
	for _, b := range tail {
		if b != 0 {
			return errArchive
		}
	}
	return os.Rename(dir, filepath.Join(root, "local-update"))
}
