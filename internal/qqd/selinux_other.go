//go:build !linux

package qqd

func setContainerFileLabel(string) error { return nil }
