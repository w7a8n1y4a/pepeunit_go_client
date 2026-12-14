package pepeunit

import (
	"bytes"
	"os"
	"path/filepath"
)

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	return writeFromReaderAtomic(path, bytes.NewReader(data), mode, int64(len(data)))
}

func copyFileAtomic(source, destination string, mode os.FileMode, limit int64) error {
	file, err := os.Open(source)
	if err != nil {
		return err
	}
	defer file.Close()
	return writeFromReaderAtomic(destination, file, mode, limit)
}

func syncDirectory(path string) {
	if dir, err := os.Open(filepath.Dir(path)); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
}
