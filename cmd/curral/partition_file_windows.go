package main

import (
	"errors"
	"os"
	"syscall"
)

// Inspect the object we opened, without traversing a final reparse point.
func openPartitionJobs(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	var info syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(syscall.Handle(file.Fd()), &info); err != nil {
		file.Close()
		return nil, err
	}
	if info.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		file.Close()
		return nil, errors.New("partition jobs must not be a reparse point")
	}
	return file, nil
}
