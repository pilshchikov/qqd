package qqd

import (
	"errors"
	"os"
	"syscall"
)

func setContainerFileLabel(path string) error {
	if _, err := os.Stat("/sys/fs/selinux/enforce"); err != nil {
		return nil
	}
	err := syscall.Setxattr(path, "security.selinux", []byte(containerFileLabel+"\x00"), 0)
	if errors.Is(err, syscall.ENOTSUP) {
		return nil
	}
	return err
}
