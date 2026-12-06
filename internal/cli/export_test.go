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

func SetDispatchStatusRefresh(interval time.Duration) (restore func()) {
	previous := dispatchStatusRefresh
	dispatchStatusRefresh = interval
	return func() { dispatchStatusRefresh = previous }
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

func SetServerStopGrace(grace time.Duration) (restore func()) {
	previous := serverStopGrace
	serverStopGrace = grace
	return func() { serverStopGrace = previous }
}

func SetClaimContendedHook(hook func(string)) (restore func()) {
	previous := claimContended
	claimContended = hook
	return func() { claimContended = previous }
}
