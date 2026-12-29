//go:build !linux

package main

import (
	"context"
	"errors"
)

func (cfg config) checkQEMUPlatform() error {
	return errors.New("the QEMU backend requires a Linux host with KVM")
}

func qemuPhysicalCoreCount() (int, error) {
	return 0, (config{}).checkQEMUPlatform()
}

func (cfg config) runQEMU(context.Context, string, runnerSlot) error {
	return cfg.checkQEMUPlatform()
}
