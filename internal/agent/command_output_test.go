package agent

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestCommandOutputLimit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	// The producer never exits itself: the output limit must terminate it.
	out, err := runContextEnv(ctx, nil, "/bin/sh", "-c", "yes output-limit >&2")
	if !errors.Is(err, errCommandOutputLimit) {
		t.Fatalf("error = %v", err)
	}
	if len(out) != commandOutputLimit {
		t.Fatalf("captured %d bytes", len(out))
	}
	if ctx.Err() != nil {
		t.Fatal("command survived until its deadline")
	}
	out, err = runContextEnv(context.Background(), nil, "/bin/sh", "-c", "printf normal")
	if err != nil || out != "normal" {
		t.Fatalf("normal output = %q, %v", out, err)
	}
}
