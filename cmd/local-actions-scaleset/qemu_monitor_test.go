package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"
)

func TestQEMUResumesOnlyAfterNetworkVerification(t *testing.T) {
	for _, valid := range []bool{true, false} {
		t.Run(fmt.Sprint(valid), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			deadline, _ := ctx.Deadline()
			host, vm := net.Pipe()
			defer vm.Close()
			_ = host.SetDeadline(deadline)
			_ = vm.SetDeadline(deadline)
			rejected := errors.New("network verification failed")
			checked := make(chan struct{}, 1)
			result := make(chan error, 1)
			go func() {
				defer host.Close()
				result <- authorizeQEMU(ctx, host, func(context.Context) error {
					checked <- struct{}{}
					if !valid {
						return rejected
					}
					return nil
				})
			}()

			if _, err := fmt.Fprintln(vm, `{"QMP":{}}`); err != nil {
				t.Fatal(err)
			}
			decoder := json.NewDecoder(vm)
			command := struct {
				Execute string `json:"execute"`
			}{}
			if err := decoder.Decode(&command); err != nil || command.Execute != "qmp_capabilities" {
				t.Fatalf("expected QMP initialization, got %+v, %v", command, err)
			}
			if _, err := fmt.Fprintln(vm, `{"return":{}}`); err != nil {
				t.Fatal(err)
			}
			err := decoder.Decode(&command)
			if !valid {
				if !errors.Is(err, io.EOF) || !errors.Is(<-result, rejected) {
					t.Fatalf("guest resumed or network failure was lost: %+v, %v", command, err)
				}
				return
			}
			if err != nil || command.Execute != "cont" {
				t.Fatalf("expected cont after verification, got %+v, %v", command, err)
			}
			select {
			case <-checked:
			default:
				t.Fatal("guest resumed before network verification")
			}
			if _, err := fmt.Fprintln(vm, `{"event":"RESUME"}`+"\n"+`{"return":{}}`); err != nil {
				t.Fatal(err)
			}
			if err := <-result; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestQEMUWatchReportsLostNetworkPolicy(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	lost := errors.New("network policy was removed")
	checks := 0
	err := watchQEMUNetwork(ctx, time.Millisecond, func(context.Context) error {
		checks++
		if checks == 2 {
			return lost
		}
		return nil
	})
	if !errors.Is(err, lost) || checks != 2 {
		t.Fatalf("expected a network policy error after two checks, got %v after %d checks", err, checks)
	}
}
