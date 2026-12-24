//go:build !linux

package main

import (
	"context"
	"errors"
	"os"
)

func (cfg config) checkQEMUPlatform() error {
	return errors.New("the QEMU backend requires a Linux host with KVM")
}

func (cfg config) runQEMU(context.Context, string, *os.File) error {
	return cfg.checkQEMUPlatform()
}
