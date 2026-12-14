package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

func CopyFile(src, dst string) error {
	if err := rejectUnsafePathComponents(src); err != nil {
		return err
	}
	sourceInfo, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if sourceInfo.Mode()&os.ModeSymlink != 0 || isReparsePoint(sourceInfo) || !sourceInfo.Mode().IsRegular() {
		return errors.New("source is not a regular file")
	}
	return copyFileAtomically(dst, sourceInfo.Mode().Perm(), func(out io.Writer) error {
		in, err := os.Open(src)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(out, in)
		closeErr := in.Close()
		return errors.Join(copyErr, closeErr)
	})
}

func copyFileAtomically(destination string, mode os.FileMode, write func(io.Writer) error) (returnErr error) {
	return writeAtomically(destination, mode, true, write)
}

func writeAtomically(destination string, mode os.FileMode, requireRegularDestination bool, write func(io.Writer) error) (returnErr error) {
	directory := filepath.Dir(destination)
	if err := rejectUnsafePathComponents(directory); err != nil {
		return err
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	if requireRegularDestination {
		if info, err := os.Lstat(destination); err == nil {
			if info.Mode()&os.ModeSymlink != 0 || isReparsePoint(info) || !info.Mode().IsRegular() {
				return errors.New("destination is not a regular file")
			}
		} else if !os.IsNotExist(err) {
			return err
		}
	}

	temp, err := os.CreateTemp(directory, "."+filepath.Base(destination)+".tmp-*")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	replaced := false
	defer func() {
		if !replaced {
			if err := os.Remove(tempPath); err != nil && !os.IsNotExist(err) {
				returnErr = errors.Join(returnErr, fmt.Errorf("remove temporary file: %w", err))
			}
		}
	}()

	if err := temp.Chmod(mode); err != nil {
		returnErr = errors.Join(err, temp.Close())
		return returnErr
	}
	if err := write(temp); err != nil {
		returnErr = errors.Join(err, temp.Close())
		return returnErr
	}
	if err := temp.Sync(); err != nil {
		returnErr = errors.Join(err, temp.Close())
		return returnErr
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := replaceFileAtomically(tempPath, destination); err != nil {
		return err
	}
	replaced = true
	return nil
}
