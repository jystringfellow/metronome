package store

func StandbyAttempts() uint64 { return standbyAttempts.Load() }
