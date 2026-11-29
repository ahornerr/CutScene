package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"
)

func TestPreviewStartupTimeoutWaitsForRunnerBeforeReleasing(t *testing.T) {
	limiter := newFFmpegLimiter(1)
	release, err := limiter.acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	canceled := make(chan struct{})
	allowReturn := make(chan struct{})
	done := make(chan struct{})
	var unblock sync.Once
	defer func() { unblock.Do(func() { close(allowReturn) }); <-done }()
	go func() {
		defer close(done)
		runPreviewStreamWithStartupTimeout(ctx, bufio.NewWriter(io.Discard), release, cancel, func() {},
			"source", "", "", "", -1, CodecLibx264, 30*time.Millisecond,
			func(ctx context.Context, _, _, _, _ string, _ int, _ Codec, output io.Writer) error {
				_, _ = output.Write(nil) // An empty write is not output.
				<-ctx.Done()
				close(canceled)
				<-allowReturn
				return ctx.Err()
			})
	}()
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("silent runner was not canceled")
	}
	acquireCtx, stop := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer stop()
	if next, err := limiter.acquire(acquireCtx); err == nil {
		next()
		t.Fatal("capacity released while runner was still active")
	} else if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("acquiring held capacity: %v", err)
	}
	// Release the runner and wait for runPreviewStream's deferred cleanup.
	unblock.Do(func() { close(allowReturn) })
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runner did not finish")
	}
	acquireCtx2, stop2 := context.WithTimeout(context.Background(), time.Second)
	defer stop2()
	next, err := limiter.acquire(acquireCtx2)
	if err != nil {
		t.Fatalf("capacity not returned after runner finished: %v", err)
	}
	next()
}

func TestPreviewFirstOutputDisarmsStartupTimeout(t *testing.T) {
	const budget = 30 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	var output bytes.Buffer
	runPreviewStreamWithStartupTimeout(ctx, bufio.NewWriter(&output), func() {}, cancel, func() {},
		"source", "", "", "", -1, CodecLibx264, budget,
		func(ctx context.Context, _, _, _, _ string, _ int, _ Codec, writer io.Writer) error {
			if _, err := writer.Write([]byte("first")); err != nil {
				return err
			}
			select {
			case <-ctx.Done():
				t.Error("startup timeout canceled a preview after output")
				return ctx.Err()
			case <-time.After(5 * budget):
			}
			_, err := writer.Write([]byte("second"))
			return err
		})
	if got := output.String(); got != "firstsecond" {
		t.Fatalf("preview output = %q", got)
	}
}
