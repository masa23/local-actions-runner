package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

type qmpMessage struct {
	Greeting json.RawMessage `json:"QMP"`
	Return   json.RawMessage `json:"return"`
	Error    json.RawMessage `json:"error"`
	Event    string          `json:"event"`
}

func watchQEMUNetwork(ctx context.Context, interval time.Duration, check func(context.Context) error) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := check(ctx); err != nil {
				return err
			}
		}
	}
}

// authorizeQEMU leaves guest CPUs paused until the network check succeeds.
func authorizeQEMU(ctx context.Context, conn io.ReadWriter, check func(context.Context) error) error {
	decoder := json.NewDecoder(conn)
	var greeting qmpMessage
	if err := decoder.Decode(&greeting); err != nil {
		return fmt.Errorf("read QEMU monitor greeting: %w", err)
	}
	if greeting.Greeting == nil {
		return errors.New("invalid QEMU monitor greeting")
	}
	encoder := json.NewEncoder(conn)
	send := func(command string) error {
		if err := encoder.Encode(struct {
			Execute string `json:"execute"`
		}{command}); err != nil {
			return fmt.Errorf("send QEMU monitor command %s: %w", command, err)
		}
		for {
			var reply qmpMessage
			if err := decoder.Decode(&reply); err != nil {
				return fmt.Errorf("read QEMU monitor command %s: %w", command, err)
			}
			if reply.Event != "" {
				continue
			}
			if reply.Return != nil && reply.Error == nil {
				return nil
			}
			return fmt.Errorf("QEMU monitor command %s did not succeed", command)
		}
	}
	if err := send("qmp_capabilities"); err != nil {
		return err
	}
	if err := check(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return send("cont")
}
