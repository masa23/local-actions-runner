package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"testing"
	"time"
)

func TestQEMUGuestJITChannel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	host, guest := net.Pipe()
	defer guest.Close()
	done := make(chan error, 1)
	go func() { done <- runQEMUGuest(ctx, host, deadline, time.Second, "test-jit-value") }()
	guest.SetDeadline(deadline)
	if _, err := fmt.Fprintln(guest, "READY"); err != nil {
		t.Fatal(err)
	}
	got, err := bufio.NewReader(guest).ReadString('\n')
	if err != nil || got != "test-jit-value\n" {
		t.Fatalf("unexpected JIT data: %q, %v", got, err)
	}
	if _, err := fmt.Fprintln(guest, "EXIT 0"); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestQEMUGuestJobTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	host, guest := net.Pipe()
	defer guest.Close()
	_ = guest.SetDeadline(deadline)
	done := make(chan error, 1)
	go func() { done <- runQEMUGuest(ctx, host, deadline, 30*time.Millisecond, "test-jit-value") }()
	if _, err := fmt.Fprintln(guest, "READY"); err != nil {
		t.Fatal(err)
	}
	if _, err := bufio.NewReader(guest).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("expected the job timeout, got %v", err)
		}
	case <-ctx.Done():
		t.Fatal("guest failed to report exit and the job timeout did not fire")
	}
}
