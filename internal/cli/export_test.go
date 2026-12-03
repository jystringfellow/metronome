package cli

func SetInstanceAppliedHook(hook func(int64, int64)) (restore func()) {
	previous := instanceApplied
	instanceApplied = hook
	return func() { instanceApplied = previous }
}
