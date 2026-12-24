package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

func runQEMUGuest(ctx context.Context, conn net.Conn, deadline time.Time, jobTimeout time.Duration, jit string) error {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if err := conn.SetDeadline(deadline); err != nil {
		return fmt.Errorf("set guest readiness deadline: %w", err)
	}
	reader := bufio.NewScanner(conn)
	if !reader.Scan() || reader.Text() != "READY" {
		return fmt.Errorf("guest did not signal readiness on the QEMU JIT channel: %w", protocolError(reader.Err()))
	}
	if strings.ContainsAny(jit, "\r\n") {
		return errors.New("invalid multiline JIT configuration")
	}
	if _, err := io.WriteString(conn, jit+"\n"); err != nil {
		return fmt.Errorf("send JIT configuration to the guest: %w", err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(jobTimeout)); err != nil {
		return fmt.Errorf("set guest job deadline: %w", err)
	}
	if !reader.Scan() {
		if err := reader.Err(); errors.Is(err, os.ErrDeadlineExceeded) {
			return fmt.Errorf("guest runner exceeded job timeout %s: %w", jobTimeout, err)
		}
		return fmt.Errorf("guest did not report its exit status: %w", protocolError(reader.Err()))
	}
	exit, ok := strings.CutPrefix(reader.Text(), "EXIT ")
	code, err := strconv.Atoi(exit)
	if !ok || err != nil || code < 0 || code > 255 {
		return errors.New("invalid guest runner exit status")
	}
	if code != 0 {
		return fmt.Errorf("guest runner exited with status %d", code)
	}
	return nil
}

func protocolError(err error) error {
	if err == nil {
		return io.ErrUnexpectedEOF
	}
	return err
}
