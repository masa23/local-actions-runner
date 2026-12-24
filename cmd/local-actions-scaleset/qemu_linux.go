package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"time"
)

const (
	qemuNetworkHelper = "/usr/local/sbin/local-actions-qemu-network"
	qemuTap           = "gha-qemu0"
)

func qemuMachine(arch string) (binary, machine string, err error) {
	switch arch {
	case "amd64":
		return "qemu-system-x86_64", "q35", nil
	case "arm64":
		return "qemu-system-aarch64", "virt", nil
	default:
		return "", "", fmt.Errorf("unsupported QEMU host architecture %s", arch)
	}
}

func (cfg config) checkQEMUPlatform() error {
	if os.Geteuid() == 0 {
		return errors.New("run the QEMU listener as a dedicated non-root user with access to /dev/kvm")
	}
	binary, _, err := qemuMachine(runtime.GOARCH)
	if err != nil {
		return err
	}
	if runtime.GOARCH == "arm64" && cfg.QEMU.Firmware == "" {
		return errors.New("qemu.firmware is required on arm64")
	}
	for _, name := range []string{binary, "qemu-img", "sudo"} {
		if _, err := exec.LookPath(name); err != nil {
			return err
		}
	}
	kvm, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open KVM: %w", err)
	}
	kvm.Close()

	for _, path := range []string{cfg.QEMU.BaseImage, cfg.QEMU.Firmware} {
		if path == "" {
			continue
		}
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%s must be a regular file", path)
		}
	}
	return checkQEMUNetwork(context.Background())
}

func (cfg config) qemuArgs(machine, overlay, socket, monitor string) []string {
	args := []string{
		"-machine", machine + ",accel=kvm", "-cpu", "host",
		"-smp", strconv.Itoa(cfg.Resources.VCPUs),
		"-m", strconv.Itoa(cfg.Resources.MemoryMiB),
		"-nodefaults", "-no-user-config", "-no-reboot", "-display", "none", "-monitor", "none",
		"-S", "-qmp", "unix:" + monitor + ",server=on,wait=off",
		"-serial", "stdio",
		"-drive", "if=virtio,format=qcow2,file=" + overlay,
		"-netdev", "tap,id=runner-net,ifname=" + qemuTap + ",script=no,downscript=no",
		"-device", "virtio-net-pci,netdev=runner-net,mac=52:54:00:47:48:41",
		"-chardev", "socket,id=runner-jit,path=" + socket,
		"-device", "virtio-serial-pci",
		"-device", "virtserialport,chardev=runner-jit,name=org.localactions.jit",
		"-add-fd", "fd=3,set=1",
	}
	if cfg.QEMU.Firmware != "" {
		args = append(args, "-bios", cfg.QEMU.Firmware)
	}
	return args
}

func qemuCommand(ctx context.Context, binary string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	return cmd
}

func checkQEMUNetwork(ctx context.Context) error {
	checkCtx, cancelCheck := context.WithTimeout(ctx, 5*time.Second)
	defer cancelCheck()
	check := qemuCommand(checkCtx, "sudo", "-n", "--", qemuNetworkHelper, "check")
	check.Stdout, check.Stderr = os.Stdout, os.Stderr
	if err := check.Run(); err != nil {
		return fmt.Errorf("QEMU network verification failed: %w", err)
	}
	return nil
}

func (cfg config) runQEMU(ctx context.Context, jit string, slot *os.File) (runErr error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	binary, machine, err := qemuMachine(runtime.GOARCH)
	if err != nil {
		return err
	}

	jobDir, err := os.MkdirTemp(cfg.WorkDir, "qemu-")
	if err != nil {
		return err
	}
	defer func() {
		if err := os.RemoveAll(jobDir); err != nil {
			log.Printf("remove QEMU job directory %s: %v", jobDir, err)
			runErr = errors.Join(runErr, fmt.Errorf("remove QEMU job directory %s: %w", jobDir, err))
		}
	}()

	overlay := filepath.Join(jobDir, "job.qcow2")
	create := qemuCommand(ctx, "qemu-img", "create", "-q", "-f", "qcow2",
		"-F", "qcow2", "-b", cfg.QEMU.BaseImage, overlay)
	create.Stderr = os.Stderr
	if err := create.Run(); err != nil {
		return fmt.Errorf("create QEMU disk overlay: %w", err)
	}

	socket := filepath.Join(jobDir, "jit.sock")
	provision, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return fmt.Errorf("listen on QEMU JIT socket: %w", err)
	}
	defer provision.Close()

	monitor := filepath.Join(jobDir, "qmp.sock")
	if err := checkQEMUNetwork(ctx); err != nil {
		return err
	}
	// The provisioner owns QEMU shutdown and waits before removing its overlay.
	cmd := qemuCommand(context.Background(), binary, cfg.qemuArgs(machine, overlay, socket, monitor)...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	// QEMU's fd set retains the shared slot while this VM exists.
	cmd.ExtraFiles = []*os.File{slot}
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Linux sends Pdeathsig when the creating thread exits. Keep that thread
	// alive until QEMU has been reaped.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start QEMU: %w", err)
	}
	vmDone := make(chan struct{})
	var vmErr error
	go func() {
		vmErr = cmd.Wait()
		close(vmDone)
	}()
	defer func() {
		select {
		case <-vmDone:
		default:
			if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				log.Printf("terminate QEMU: %v", err)
			}
			<-vmDone
		}
	}()

	startCtx, cancelStart := context.WithTimeout(ctx, 15*time.Second)
	err = resumeQEMU(startCtx, monitor)
	cancelStart()
	if err != nil {
		return err
	}
	guardCtx, cancelGuard := context.WithCancel(ctx)
	defer cancelGuard()
	networkFailure := make(chan error, 1)
	go func() { networkFailure <- watchQEMUNetwork(guardCtx, 5*time.Second, checkQEMUNetwork) }()

	deadline := time.Now().Add(4 * time.Minute)
	if err := provision.SetDeadline(deadline); err != nil {
		return fmt.Errorf("set QEMU JIT socket deadline: %w", err)
	}
	result := make(chan error, 1)
	go func() {
		conn, err := provision.AcceptUnix()
		if err != nil {
			result <- fmt.Errorf("wait for QEMU JIT channel: %w", err)
			return
		}
		result <- runQEMUGuest(ctx, conn, deadline, cfg.QEMU.JobTimeout, jit)
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-vmDone:
		return fmt.Errorf("QEMU stopped before the guest reported completion: %v", vmErr)
	case err := <-networkFailure:
		return err
	case err := <-result:
		return err
	}
}

func resumeQEMU(ctx context.Context, monitor string) error {
	dialer := net.Dialer{}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		conn, err := dialer.DialContext(ctx, "unix", monitor)
		if err == nil {
			defer conn.Close()
			deadline, _ := ctx.Deadline()
			if err := conn.SetDeadline(deadline); err != nil {
				return err
			}
			return authorizeQEMU(ctx, conn, checkQEMUNetwork)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("connect to paused QEMU monitor: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}
