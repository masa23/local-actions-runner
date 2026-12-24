package main

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
)

type jobIdentity struct {
	requestID int64
	jobID     string
}

func identityOf(job scaleset.JobMessageBase) jobIdentity {
	return jobIdentity{requestID: job.RunnerRequestID, jobID: job.JobID}
}

func (id jobIdentity) matches(other jobIdentity) bool {
	return (id.requestID > 0 && id.requestID == other.requestID) ||
		(id.jobID != "" && id.jobID == other.jobID)
}

func (id jobIdentity) withAliases(other jobIdentity) jobIdentity {
	if id.requestID <= 0 {
		id.requestID = other.requestID
	}
	if id.jobID == "" {
		id.jobID = other.jobID
	}
	return id
}

// messageAcks holds the request identities that still need processing before a
// specific GitHub message can be acknowledged. Only the listener goroutine uses it.
type messageAcks map[int][]jobIdentity

func (a messageAcks) hold(messageID int, id jobIdentity) {
	for _, requests := range a {
		for index, request := range requests {
			if request.matches(id) {
				requests[index] = request.withAliases(id)
			}
		}
	}
	if !slices.ContainsFunc(a[messageID], id.matches) {
		a[messageID] = append(a[messageID], id)
	}
}

func (a messageAcks) resolve(id jobIdentity) {
	for _, requests := range a {
		for _, request := range requests {
			if request.matches(id) {
				id = id.withAliases(request)
			}
		}
	}
	for messageID, requests := range a {
		a[messageID] = slices.DeleteFunc(requests, id.matches)
	}
}

type messageClient struct {
	listener.Client
	pending        messageAcks
	repeated       bool
	afterFirstPoll func(context.Context) error
}

func (c *messageClient) GetMessage(ctx context.Context, lastMessageID, maxCapacity int) (*scaleset.RunnerScaleSetMessage, error) {
	for id, requests := range c.pending {
		if len(requests) == 0 {
			if err := c.DeleteMessage(ctx, id); err != nil {
				return nil, fmt.Errorf("acknowledge processed message %d: %w", id, err)
			}
		}
	}
	if c.repeated {
		// A retained message can be returned again. Prevent a tight poll loop
		// while its request waits for the host-wide slot.
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
	msg, err := c.Client.GetMessage(ctx, lastMessageID, maxCapacity)
	if err != nil {
		return nil, err
	}
	if c.afterFirstPoll != nil {
		// Hold the first response until the candidate generation can accept
		// jobs. A successful empty poll also verifies the message queue.
		if err := c.afterFirstPoll(ctx); err != nil {
			return nil, err
		}
		c.afterFirstPoll = nil
	}
	c.repeated = msg != nil && msg.MessageID == lastMessageID && len(c.pending[msg.MessageID]) > 0
	return msg, nil
}

func (c *messageClient) DeleteMessage(ctx context.Context, messageID int) error {
	if len(c.pending[messageID]) > 0 {
		// Let the SDK continue polling while keeping the message queued for
		// redelivery if this session ends before all its requests are handled.
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := c.Client.DeleteMessage(ctx, messageID); err != nil {
		return err
	}
	delete(c.pending, messageID)
	return nil
}
