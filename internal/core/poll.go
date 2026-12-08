package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	pollQuiet  = time.Second
	pollWait   = 10 * time.Second
	nextPoll   = 10 * time.Second
	pollEvents = 100
	pollBytes  = 1 << 20
)

type polled struct {
	mcp.ResultBase
	ResultType string            `json:"resultType"`
	Events     []json.RawMessage `json:"events"`
	Cursor     position          `json:"cursor"`
	Truncated  bool              `json:"truncated"`
	HasMore    bool              `json:"hasMore"`
	NextPollMs int64             `json:"nextPollMs"`
}

// poll answers events/poll, the extension's [poll delivery], for an event type that replays. A poll opens the API's
// event stream as push does, resuming after its cursor's last event ID, reads until the API has been quiet for
// pollQuiet, for at most pollWait in all, and closes it, so om still keeps nothing between requests. A null cursor
// starts from now: om reads the stream all the same, to learn the API's position, and returns none of its events. A
// cursor without an event ID, from an API that has sent none yet, starts from now too, truncated, as it does for push.
// An event the payload schema refuses is passed over, which push reports with notifications/events/error: a poll's
// result has no place for it.
//
// An event type that cannot replay, such as a GraphQL subscription, cannot be polled: its cursor is always null, so
// every poll would start from now, and the events between polls would be lost with nothing to say so.
//
// [poll delivery]: https://github.com/modelcontextprotocol/modelcontextprotocol/pull/3415
func (s streams) poll(ctx context.Context, _ *mcp.ServerSession, params *streamParams) (*polled, error) {
	if params == nil {
		params = &streamParams{}
	}
	subscription, refusal := s.subscribe(jsonrpc.ID{}, *params)
	switch {
	case refusal != nil:
		return nil, refusal
	case !subscription.event.Replays():
		return nil, unsupported("poll")
	}
	limit := int64(pollEvents)
	if params.MaxEvents != nil {
		limit = max(*params.MaxEvents, 1)
	}
	return subscription.poll(ctx, s.upstream, params.Cursor != nil, limit)
}

// poll reads the subscription's events, returning them if deliver is set, and stops before the event past limit or
// past pollBytes of events, though never before the first, and says the API has more.
func (s *subscription) poll(ctx context.Context, upstream Upstream, deliver bool, limit int64) (*polled, error) {
	ctx, cancel := context.WithTimeout(ctx, pollWait)
	defer cancel()
	stream, err := upstream.Subscribe(ctx, s.request, s.at.cursor)
	if err != nil {
		return nil, unopened(err)
	}
	quiet := time.AfterFunc(pollQuiet, cancel)
	defer quiet.Stop()
	result := &polled{ResultType: "complete", Events: []json.RawMessage{}, Truncated: s.truncated, NextPollMs: nextPoll.Milliseconds()}
	size := 0
	for next, err := range stream {
		if err != nil {
			if errors.Is(err, Oversized) && len(result.Events) == 0 {
				return nil, eventsError(codeResourceExhausted, string(Oversized), map[string]string{"limit": "eventSize"})
			}
			break
		}
		quiet.Reset(pollQuiet)
		at := s.at
		occurrence, err := s.occurrence(next)
		if errors.Is(err, io.EOF) {
			break
		}
		if occurrence == nil || !deliver {
			continue
		}
		encoded, err := json.Marshal(occurrence)
		if err != nil {
			return nil, err
		}
		if int64(len(result.Events)) == limit || len(result.Events) > 0 && size+len(encoded) > pollBytes {
			s.at, result.HasMore = at, true
			break
		}
		size += len(encoded)
		result.Events = append(result.Events, encoded)
	}
	s.advance(time.Now(), "")
	result.Cursor = s.at
	return result, nil
}
