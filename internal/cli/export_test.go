package cli

import (
	"context"
	"time"
)

func SetVersionTimeout(timeout time.Duration) (restore func()) {
	previous := versionTimeout
	versionTimeout = timeout
	return func() { versionTimeout = previous }
}

func WithRunTokenContext(ctx context.Context) context.Context { return useRunToken(ctx) }

func SetInstanceAppliedHook(hook func(int64, int64)) (restore func()) {
	previous := instanceApplied
	instanceApplied = hook
	return func() { instanceApplied = previous }
}

func SetBeforeStoredReconcileHook(hook func(context.Context)) (restore func()) {
	previous := beforeStoredReconcile
	beforeStoredReconcile = hook
	return func() { beforeStoredReconcile = previous }
}
